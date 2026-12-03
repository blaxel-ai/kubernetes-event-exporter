package sinks

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/service/eventbridge"
	"github.com/blaxel-ai/kubernetes-event-exporter/pkg/kube"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
)

type fakePutEvents struct {
	mu      sync.Mutex
	delay   time.Duration
	batches [][]*eventbridge.PutEventsRequestEntry
	fail    func(i int) bool
}

func (f *fakePutEvents) PutEventsWithContext(_ aws.Context, in *eventbridge.PutEventsInput, _ ...request.Option) (*eventbridge.PutEventsOutput, error) {
	time.Sleep(f.delay)
	f.mu.Lock()
	f.batches = append(f.batches, in.Entries)
	f.mu.Unlock()
	out := &eventbridge.PutEventsOutput{FailedEntryCount: aws.Int64(0)}
	for i := range in.Entries {
		result := &eventbridge.PutEventsResultEntry{EventId: aws.String(fmt.Sprint(i))}
		if f.fail != nil && f.fail(i) {
			result = &eventbridge.PutEventsResultEntry{ErrorCode: aws.String("InternalFailure"), ErrorMessage: aws.String("boom")}
			*out.FailedEntryCount++
		}
		out.Entries = append(out.Entries, result)
	}
	return out, nil
}

func (f *fakePutEvents) sent() (entries, calls int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, b := range f.batches {
		entries += len(b)
	}
	return entries, len(f.batches)
}

func testEvent(i int) *kube.EnhancedEvent {
	return &kube.EnhancedEvent{Event: corev1.Event{Reason: "Completed", Message: fmt.Sprint(i)}}
}

func TestEventBridgeSinkBatchesAndSendsEverythingOnClose(t *testing.T) {
	fake := &fakePutEvents{delay: 10 * time.Millisecond}
	sink := newEventBridgeSink(&EventBridgeConfig{Source: "test", DetailType: "CloudEvent", EventBusName: "bus"}, fake)

	const events = 200
	start := time.Now()
	for i := 0; i < events; i++ {
		assert.NoError(t, sink.Send(context.Background(), testEvent(i)))
	}
	sink.Close()
	elapsed := time.Since(start)

	entries, calls := fake.sent()
	assert.Equal(t, events, entries, "every event is sent, the queued ones on Close")
	assert.LessOrEqual(t, calls, events/eventBridgeMaxBatch+defaultEventBridgeSenders, "events go out in batches")
	// One call per event, one after another, would take events*delay = 2s.
	assert.Less(t, elapsed, time.Second)
	for _, batch := range fake.batches {
		assert.LessOrEqual(t, len(batch), eventBridgeMaxBatch)
	}
}

func TestEventBridgeSinkSendsALoneEventWithoutWaitingForABatch(t *testing.T) {
	fake := &fakePutEvents{}
	sink := newEventBridgeSink(&EventBridgeConfig{}, fake)
	defer sink.Close()

	assert.NoError(t, sink.Send(context.Background(), testEvent(0)))
	assert.Eventually(t, func() bool {
		entries, _ := fake.sent()
		return entries == 1
	}, 10*eventBridgeLinger, time.Millisecond)
}

func TestEventBridgeSinkKeepsBatchesUnderTheSizeLimit(t *testing.T) {
	fake := &fakePutEvents{}
	sink := newEventBridgeSink(&EventBridgeConfig{Senders: 1}, fake)

	big := make([]byte, 60*1024)
	for i := range big {
		big[i] = 'x'
	}
	for i := 0; i < 8; i++ {
		ev := testEvent(i)
		ev.Message = string(big)
		assert.NoError(t, sink.Send(context.Background(), ev))
	}
	sink.Close()

	entries, _ := fake.sent()
	assert.Equal(t, 8, entries)
	for _, batch := range fake.batches {
		size := 0
		for _, entry := range batch {
			size += entrySize(entry)
		}
		assert.LessOrEqual(t, size, eventBridgeMaxBatchBytes)
	}
}

func TestEventBridgeSinkSurvivesFailedEntries(t *testing.T) {
	fake := &fakePutEvents{fail: func(i int) bool { return i%2 == 0 }}
	sink := newEventBridgeSink(&EventBridgeConfig{}, fake)
	for i := 0; i < 20; i++ {
		assert.NoError(t, sink.Send(context.Background(), testEvent(i)))
	}
	sink.Close()
	entries, _ := fake.sent()
	assert.Equal(t, 20, entries)
}
