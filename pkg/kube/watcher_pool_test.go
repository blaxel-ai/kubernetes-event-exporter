package kube

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blaxel-ai/kubernetes-event-exporter/pkg/metrics"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// slowProvider stands in for the API: every lookup takes a while.
type slowProvider struct {
	delay   time.Duration
	lookups atomic.Int64
}

func (p *slowProvider) GetObjectMetadata(*corev1.ObjectReference, *kubernetes.Clientset, dynamic.Interface, *metrics.Store) (ObjectMetadata, error) {
	p.lookups.Add(1)
	time.Sleep(p.delay)
	return ObjectMetadata{}, nil
}

func freshEvent(uid, reason string, seq int) *corev1.Event {
	return &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: fmt.Sprintf("%s.%d", uid, seq)},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: uid, UID: k8stypes.UID(uid)},
		Reason:         reason,
		Message:        fmt.Sprint(seq),
		LastTimestamp:  metav1.Time{Time: time.Now()},
	}
}

func newPoolWatcher(t *testing.T, provider ObjectMetadataProvider, workers int, fn EventHandler) *EventWatcher {
	t.Helper()
	store := metrics.NewMetricsStore(fmt.Sprintf("test_pool_%d_", time.Now().UnixNano()))
	t.Cleanup(func() { metrics.DestroyMetricsStore(store) })
	w := &EventWatcher{
		objectMetadataCache: provider,
		maxEventAgeSeconds:  time.Minute,
		fn:                  fn,
		metricsStore:        store,
		lookupWorkers:       workers,
	}
	return w
}

func TestPreFilterSkipsTheLookup(t *testing.T) {
	provider := &slowProvider{}
	var handled atomic.Int64
	w := newPoolWatcher(t, provider, 0, func(*EnhancedEvent) { handled.Add(1) })
	w.SetPreFilter(func(e *corev1.Event) bool { return e.Reason == "Completed" })

	w.onEvent(freshEvent("a", "ProviderUpdateSuccess", 0))
	w.onEvent(freshEvent("a", "Completed", 1))

	assert.Equal(t, int64(1), provider.lookups.Load(), "a rejected event costs no lookup")
	assert.Equal(t, int64(1), handled.Load())
}

func TestLookupWorkersRunLookupsConcurrentlyAndKeepEachObjectsOrder(t *testing.T) {
	provider := &slowProvider{delay: 20 * time.Millisecond}
	var mu sync.Mutex
	seen := map[string][]string{}
	w := newPoolWatcher(t, provider, 16, func(e *EnhancedEvent) {
		mu.Lock()
		defer mu.Unlock()
		seen[e.InvolvedObject.Name] = append(seen[e.InvolvedObject.Name], e.Message)
	})
	w.startWorkers()

	const objects, perObject = 32, 5
	start := time.Now()
	for seq := 0; seq < perObject; seq++ {
		for o := 0; o < objects; o++ {
			w.onEvent(freshEvent(fmt.Sprintf("pod-%d", o), "Completed", seq))
		}
	}
	w.stopWorkers()
	elapsed := time.Since(start)

	assert.Equal(t, int64(objects*perObject), provider.lookups.Load())
	// One at a time would take objects*perObject*delay = 3.2s.
	assert.Less(t, elapsed, 2*time.Second, "lookups run concurrently")
	for o := 0; o < objects; o++ {
		assert.Equal(t, []string{"0", "1", "2", "3", "4"}, seen[fmt.Sprintf("pod-%d", o)], "an object's events keep their order")
	}
}

// gatedProvider holds every lookup until release is closed.
type gatedProvider struct {
	release chan struct{}
	lookups atomic.Int64
}

func (p *gatedProvider) GetObjectMetadata(*corev1.ObjectReference, *kubernetes.Clientset, dynamic.Interface, *metrics.Store) (ObjectMetadata, error) {
	p.lookups.Add(1)
	<-p.release
	return ObjectMetadata{}, nil
}

func TestLookupWorkersDropEventsThatAgedInTheQueue(t *testing.T) {
	provider := &gatedProvider{release: make(chan struct{})}
	var handled atomic.Int64
	w := newPoolWatcher(t, provider, 2, func(*EnhancedEvent) { handled.Add(1) })
	w.maxEventAgeSeconds = 100 * time.Millisecond
	w.startWorkers()

	// Same object, so the same worker: the second waits behind the first.
	w.onEvent(freshEvent("pod", "Completed", 0))
	w.onEvent(freshEvent("pod", "Completed", 1))
	assert.Eventually(t, func() bool { return provider.lookups.Load() == 1 }, time.Second, time.Millisecond)
	time.Sleep(2 * w.maxEventAgeSeconds)
	close(provider.release)
	w.stopWorkers()

	assert.Equal(t, int64(1), provider.lookups.Load(), "an event too old once dequeued is not looked up")
	assert.Equal(t, int64(1), handled.Load())
}

func TestStopWorkersBoundsTheDrain(t *testing.T) {
	provider := &slowProvider{delay: 20 * time.Millisecond}
	w := newPoolWatcher(t, provider, 2, func(*EnhancedEvent) {})
	w.drainTimeout = 100 * time.Millisecond
	w.startWorkers()

	const events = 200 // 4s of lookups on one worker
	for seq := 0; seq < events; seq++ {
		w.onEvent(freshEvent("pod", "Completed", seq))
	}
	start := time.Now()
	w.stopWorkers()

	assert.Less(t, time.Since(start), time.Second, "Stop does not wait for the whole backlog")
	assert.Less(t, provider.lookups.Load(), int64(events))
	assert.Equal(t, int64(events), provider.lookups.Load()+w.dropped.Load(), "every event is looked up or counted as dropped")
}
