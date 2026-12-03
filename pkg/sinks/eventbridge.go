package sinks

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/client"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/eventbridge"
	"github.com/blaxel-ai/kubernetes-event-exporter/pkg/kube"
	"github.com/rs/zerolog/log"
)

type EventBridgeConfig struct {
	DetailType   string                 `yaml:"detailType"`
	Detail       map[string]interface{} `yaml:"detail"`
	Source       string                 `yaml:"source"`
	EventBusName string                 `yaml:"eventBusName"`
	Region       string                 `yaml:"region"`
	// Senders is how many batches are sent at once. Defaults to
	// defaultEventBridgeSenders.
	Senders int `yaml:"senders"`
}

const (
	// eventBridgeMaxBatch is the most entries one PutEvents call takes.
	eventBridgeMaxBatch = 10
	// eventBridgeMaxBatchBytes keeps a batch under the 256 KiB a PutEvents
	// call takes, with room for the request's own fields.
	eventBridgeMaxBatchBytes = 200 * 1024
	// eventBridgeLinger is how long a sender waits to fill a batch once it
	// holds an entry: a lone event goes out within this.
	eventBridgeLinger = 20 * time.Millisecond
	// eventBridgeQueueSize is how many entries wait for a sender. A full
	// queue blocks Send, which blocks the receiver loop: backpressure rather
	// than memory growth.
	eventBridgeQueueSize = 4096
	// defaultEventBridgeSenders is how many batches are in flight at once.
	defaultEventBridgeSenders = 4
)

// putEventsAPI is the part of the client the sink uses. Swapped in tests.
type putEventsAPI interface {
	PutEventsWithContext(aws.Context, *eventbridge.PutEventsInput, ...request.Option) (*eventbridge.PutEventsOutput, error)
}

type EventBridgeSink struct {
	cfg     *EventBridgeConfig
	svc     putEventsAPI
	entries chan *eventbridge.PutEventsRequestEntry
	wg      sync.WaitGroup
	once    sync.Once
}

func NewEventBridgeSink(cfg *EventBridgeConfig) (Sink, error) {
	sess, err := session.NewSession(&aws.Config{
		Region: aws.String(cfg.Region),
		Retryer: client.DefaultRetryer{
			NumMaxRetries:    client.DefaultRetryerMaxNumRetries,
			MinRetryDelay:    client.DefaultRetryerMinRetryDelay,
			MinThrottleDelay: client.DefaultRetryerMinThrottleDelay,
			MaxRetryDelay:    client.DefaultRetryerMaxRetryDelay,
			MaxThrottleDelay: client.DefaultRetryerMaxThrottleDelay,
		},
	},
	)
	if err != nil {
		return nil, err
	}

	return newEventBridgeSink(cfg, eventbridge.New(sess)), nil
}

func newEventBridgeSink(cfg *EventBridgeConfig, svc putEventsAPI) *EventBridgeSink {
	senders := cfg.Senders
	if senders <= 0 {
		senders = defaultEventBridgeSenders
	}
	s := &EventBridgeSink{
		cfg:     cfg,
		svc:     svc,
		entries: make(chan *eventbridge.PutEventsRequestEntry, eventBridgeQueueSize),
	}
	for i := 0; i < senders; i++ {
		s.wg.Add(1)
		go s.sender()
	}
	return s
}

// Send queues the event for the next batch. Events used to be sent one
// PutEvents call at a time, one after another: the sink then handled one
// event per round trip to the event bus, whatever the volume. An error
// sending a batch is logged by the sender, not returned here.
func (s *EventBridgeSink) Send(ctx context.Context, ev *kube.EnhancedEvent) error {
	log.Info().Msg("Sending event to EventBridge ")
	var toSend string
	if s.cfg.Detail != nil {
		res, err := convertLayoutTemplate(s.cfg.Detail, ev)
		if err != nil {
			return err
		}

		b, err := json.Marshal(res)
		toSend = string(b)
		if err != nil {
			return err
		}
	} else {
		toSend = string(ev.ToJSON())
	}
	tym := time.Now()
	inputRequest := &eventbridge.PutEventsRequestEntry{
		Detail:       &toSend,
		DetailType:   &s.cfg.DetailType,
		Time:         &tym,
		Source:       &s.cfg.Source,
		EventBusName: &s.cfg.EventBusName,
	}
	log.Info().Str("InputEvent", inputRequest.String()).Msg("Request")

	select {
	case s.entries <- inputRequest:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// sender sends the queued entries in batches, until the queue is closed.
func (s *EventBridgeSink) sender() {
	defer s.wg.Done()
	for {
		first, ok := <-s.entries
		if !ok {
			return
		}
		batch := []*eventbridge.PutEventsRequestEntry{first}
		size := entrySize(first)
		linger := time.NewTimer(eventBridgeLinger)
	fill:
		for len(batch) < eventBridgeMaxBatch {
			select {
			case entry, ok := <-s.entries:
				if !ok {
					break fill
				}
				if size+entrySize(entry) > eventBridgeMaxBatchBytes {
					s.put(batch)
					batch, size = nil, 0
				}
				batch = append(batch, entry)
				size += entrySize(entry)
			case <-linger.C:
				break fill
			}
		}
		linger.Stop()
		s.put(batch)
	}
}

func entrySize(entry *eventbridge.PutEventsRequestEntry) int {
	return len(aws.StringValue(entry.Detail)) + len(aws.StringValue(entry.DetailType)) + len(aws.StringValue(entry.Source))
}

func (s *EventBridgeSink) put(batch []*eventbridge.PutEventsRequestEntry) {
	if len(batch) == 0 {
		return
	}
	// TODO: Retry failed entries
	out, err := s.svc.PutEventsWithContext(context.Background(), &eventbridge.PutEventsInput{Entries: batch})
	if err != nil {
		log.Error().Err(err).Int("entries", len(batch)).Msg("EventBridge Error")
		return
	}
	if aws.Int64Value(out.FailedEntryCount) == 0 {
		return
	}
	for i, result := range out.Entries {
		if result.ErrorCode == nil {
			continue
		}
		event := log.Error().Str("errorCode", aws.StringValue(result.ErrorCode)).Str("errorMessage", aws.StringValue(result.ErrorMessage))
		if i < len(batch) {
			event = event.Str("InputEvent", batch[i].String())
		}
		event.Msg("EventBridge Error")
	}
}

// Close sends what is queued, then stops the senders.
func (s *EventBridgeSink) Close() {
	s.once.Do(func() {
		close(s.entries)
		s.wg.Wait()
	})
}
