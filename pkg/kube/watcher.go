package kube

import (
	"hash/fnv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blaxel-ai/kubernetes-event-exporter/pkg/metrics"
	"github.com/rs/zerolog/log"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

var startUpTime = time.Now()

type EventHandler func(event *EnhancedEvent)

type EventWatcher struct {
	wg                  sync.WaitGroup
	informer            cache.SharedInformer
	stopper             chan struct{}
	objectMetadataCache ObjectMetadataProvider
	omitLookup          bool
	fn                  EventHandler
	maxEventAgeSeconds  time.Duration
	metricsStore        *metrics.Store
	dynamicClient       *dynamic.DynamicClient
	clientset           *kubernetes.Clientset

	// preFilter, when set, drops an event before its involved object is looked
	// up: the lookup is the expensive part of handling an event, so an event no
	// route will accept should not pay for it.
	preFilter func(*corev1.Event) bool
	// lookupWorkers is how many events are looked up and handed on at once.
	// The informer delivers events one at a time, and a lookup is an API round
	// trip: done inline, the informer falls behind as soon as events arrive
	// faster than one round trip each, and events age past maxEventAgeSeconds
	// in its queue. 0 or 1 handles them inline.
	lookupWorkers int
	workers       []chan *corev1.Event
	workersWg     sync.WaitGroup
	// abandon is closed when the drain time on Stop is up: the workers then
	// drop what they still hold instead of looking it up.
	abandon chan struct{}
	dropped atomic.Int64
	// drainTimeout is how long Stop lets the workers look up what they hold.
	// Defaults to lookupDrainTimeout.
	drainTimeout time.Duration
}

// lookupQueueSize is how many events wait for each lookup worker. A full
// queue blocks the informer, which is the backpressure we want: events then
// age in the informer, where maxEventAgeSeconds is applied, not in memory.
const lookupQueueSize = 1024

// lookupDrainTimeout bounds how long Stop waits for the lookup workers to get
// through their queues. A full backlog is thousands of API round trips: past
// this, the rest is dropped so the sinks still get to send what they hold
// before the pod is killed. A lookup already running when the time is up is
// bounded by lookupTimeout, so Stop returns within the two.
const lookupDrainTimeout = 5 * time.Second

// SetPreFilter sets a check run before an event's involved object is looked
// up; an event it rejects is dropped. Call before Start.
func (e *EventWatcher) SetPreFilter(fn func(*corev1.Event) bool) {
	e.preFilter = fn
}

// SetLookupWorkers sets how many events are looked up concurrently. Events of
// the same involved object always go to the same worker, so they keep their
// order. Call before Start.
func (e *EventWatcher) SetLookupWorkers(n int) {
	e.lookupWorkers = n
}

func NewEventWatcher(config *rest.Config, namespace string, MaxEventAgeSeconds int64, metricsStore *metrics.Store, fn EventHandler, omitLookup bool, cacheSize int, fieldSelector string) *EventWatcher {
	clientset := kubernetes.NewForConfigOrDie(config)

	factoryOpts := []informers.SharedInformerOption{
		informers.WithNamespace(namespace),
	}
	if fieldSelector != "" {
		log.Info().Str("fieldSelector", fieldSelector).Msg("applying server-side field selector to Events watch")
		factoryOpts = append(factoryOpts, informers.WithTweakListOptions(func(opts *metav1.ListOptions) {
			opts.FieldSelector = fieldSelector
		}))
	}
	factory := informers.NewSharedInformerFactoryWithOptions(clientset, 0, factoryOpts...)
	informer := factory.Core().V1().Events().Informer()

	watcher := &EventWatcher{
		informer:            informer,
		stopper:             make(chan struct{}),
		objectMetadataCache: NewObjectMetadataProvider(cacheSize),
		omitLookup:          omitLookup,
		fn:                  fn,
		maxEventAgeSeconds:  time.Second * time.Duration(MaxEventAgeSeconds),
		metricsStore:        metricsStore,
		dynamicClient:       dynamic.NewForConfigOrDie(config),
		clientset:           clientset,
	}

	// Add the event handler
	_, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			watcher.OnAdd(obj, false)
		},
		UpdateFunc: watcher.OnUpdate,
		DeleteFunc: watcher.OnDelete,
	})
	if err != nil {
		log.Error().Err(err).Msg("Failed to add event handler to informer")
	}

	// Set watch error handler
	err = informer.SetWatchErrorHandler(func(r *cache.Reflector, err error) {
		watcher.metricsStore.WatchErrors.Inc()
		log.Error().Err(err).Msg("watch error received")
	})
	if err != nil {
		log.Error().Err(err).Msg("Failed to set watch error handler")
	}

	return watcher
}

func (e *EventWatcher) OnAdd(obj interface{}, isInInitialList bool) {
	event := obj.(*corev1.Event)
	e.onEvent(event)
}

func (e *EventWatcher) OnUpdate(oldObj, newObj interface{}) {
	// Ignore updates
}

// Ignore events older than the maxEventAgeSeconds
func (e *EventWatcher) isEventDiscarded(event *corev1.Event) bool {
	timestamp := event.LastTimestamp.Time
	if timestamp.IsZero() {
		timestamp = event.EventTime.Time
	}
	eventAge := time.Since(timestamp)
	if eventAge > e.maxEventAgeSeconds {
		// Log discarded events if they were created after the watcher started
		// (to suppres warnings from initial synchrnization)
		if timestamp.After(startUpTime) {
			log.Warn().
				Str("event age", eventAge.String()).
				Str("event namespace", event.Namespace).
				Str("event name", event.Name).
				Msg("Event discarded as being older then maxEventAgeSeconds")
			e.metricsStore.EventsDiscarded.Inc()
		}
		return true
	}
	return false
}

func (e *EventWatcher) onEvent(event *corev1.Event) {
	if e.isEventDiscarded(event) {
		return
	}
	if e.preFilter != nil && !e.preFilter(event) {
		return
	}
	if len(e.workers) == 0 {
		e.process(event)
		return
	}
	e.workers[e.shardOf(event)] <- event
}

// shardOf picks the worker of an event from its involved object, so the
// events of one object are handled in the order they came.
func (e *EventWatcher) shardOf(event *corev1.Event) int {
	key := string(event.InvolvedObject.UID)
	if key == "" {
		key = event.InvolvedObject.Namespace + "/" + event.InvolvedObject.Kind + "/" + event.InvolvedObject.Name
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return int(h.Sum32() % uint32(len(e.workers)))
}

// process looks the event's involved object up and hands the event on.
func (e *EventWatcher) process(event *corev1.Event) {

	log.Debug().
		Str("msg", event.Message).
		Str("namespace", event.Namespace).
		Str("reason", event.Reason).
		Str("involvedObject", event.InvolvedObject.Name).
		Msg("Received event")

	e.metricsStore.EventsProcessed.Inc()

	ev := &EnhancedEvent{
		Event: *event.DeepCopy(),
	}
	ev.Event.ManagedFields = nil

	if e.omitLookup {
		ev.InvolvedObject.ObjectReference = *event.InvolvedObject.DeepCopy()
	} else {
		objectMetadata, err := e.objectMetadataCache.GetObjectMetadata(&event.InvolvedObject, e.clientset, e.dynamicClient, e.metricsStore)
		if err != nil {
			if errors.IsNotFound(err) {
				ev.InvolvedObject.Deleted = true
				log.Error().Err(err).Msg("Object not found, likely deleted")
			} else {
				log.Error().Err(err).Msg("Failed to get object metadata")
			}
			ev.InvolvedObject.ObjectReference = *event.InvolvedObject.DeepCopy()
		} else {
			ev.InvolvedObject.Labels = objectMetadata.Labels
			ev.InvolvedObject.Annotations = objectMetadata.Annotations
			ev.InvolvedObject.OwnerReferences = objectMetadata.OwnerReferences
			ev.InvolvedObject.ObjectReference = *event.InvolvedObject.DeepCopy()
			ev.InvolvedObject.Deleted = objectMetadata.Deleted
		}
	}

	e.fn(ev)
}

func (e *EventWatcher) OnDelete(obj interface{}) {
	// Ignore deletes
}

func (e *EventWatcher) Start() {
	e.startWorkers()
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		e.informer.Run(e.stopper)
	}()
}

// startWorkers starts the lookup workers, when more than one is configured.
func (e *EventWatcher) startWorkers() {
	if e.lookupWorkers > 1 {
		e.abandon = make(chan struct{})
		e.workers = make([]chan *corev1.Event, e.lookupWorkers)
		for i := range e.workers {
			queue := make(chan *corev1.Event, lookupQueueSize)
			e.workers[i] = queue
			e.workersWg.Add(1)
			go func() {
				defer e.workersWg.Done()
				for event := range queue {
					select {
					case <-e.abandon:
						e.dropped.Add(1)
						continue
					default:
					}
					// The event may have waited in the queue: check its age
					// again, as onEvent did when it was queued.
					if e.isEventDiscarded(event) {
						continue
					}
					e.process(event)
				}
			}()
		}
	}
}

// stopWorkers lets the workers finish the events they hold, for up to the
// drain timeout, then drops the rest and stops them. No event may be sent to
// them any more.
func (e *EventWatcher) stopWorkers() {
	if len(e.workers) == 0 {
		return
	}
	for _, queue := range e.workers {
		close(queue)
	}
	done := make(chan struct{})
	go func() {
		e.workersWg.Wait()
		close(done)
	}()
	timeout := e.drainTimeout
	if timeout <= 0 {
		timeout = lookupDrainTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		close(e.abandon)
		<-done
	}
	if n := e.dropped.Load(); n > 0 {
		log.Warn().Int64("events", n).Msg("Events dropped on shutdown before their lookup")
	}
	e.workers = nil
}

func (e *EventWatcher) Stop() {
	close(e.stopper)
	e.wg.Wait()
	// The informer has stopped: no more events.
	e.stopWorkers()
}

func (e *EventWatcher) setStartUpTime(time time.Time) {
	startUpTime = time
}
