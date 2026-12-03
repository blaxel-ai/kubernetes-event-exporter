package kube

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blaxel-ai/kubernetes-event-exporter/pkg/metrics"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// countingMapper is a static mapper that counts how often it is built and
// reset, standing in for the discovery-backed one.
type countingMapper struct {
	*meta.DefaultRESTMapper
	resets int
}

func (m *countingMapper) Reset() { m.resets++ }

func newTestProvider(t *testing.T) (*ObjectMetadataCache, *countingMapper, *int) {
	t.Helper()
	mapper := &countingMapper{DefaultRESTMapper: meta.NewDefaultRESTMapper(nil)}
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, meta.RESTScopeNamespace)
	built := 0
	provider := NewObjectMetadataProvider(16).(*ObjectMetadataCache)
	provider.newMapper = func(discovery.DiscoveryInterface) restMapper {
		built++
		return mapper
	}
	return provider, mapper, &built
}

func podRef(name, uid string) *corev1.ObjectReference {
	return &corev1.ObjectReference{APIVersion: "v1", Kind: "Pod", Namespace: "ns", Name: name, UID: k8stypes.UID(uid)}
}

func toUnstructured(t *testing.T, obj runtime.Object) runtime.Object {
	t.Helper()
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	require.NoError(t, err)
	u := &unstructured.Unstructured{Object: content}
	u.SetAPIVersion("v1")
	u.SetKind("Pod")
	return u
}

func gets(client *dynamicfake.FakeDynamicClient) int {
	n := 0
	for _, action := range client.Actions() {
		if action.GetVerb() == "get" {
			n++
		}
	}
	return n
}

func TestGetObjectMetadataReadsDiscoveryOnce(t *testing.T) {
	provider, _, built := newTestProvider(t)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", UID: "uid-a", Labels: map[string]string{"app": "x"}}}
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), toUnstructured(t, pod))
	store := metrics.NewMetricsStore("test_discovery_once_")
	defer metrics.DestroyMetricsStore(store)

	for i := 0; i < 5; i++ {
		ref := podRef("a", "uid-a")
		ref.ResourceVersion = string(rune('0' + i)) // a new version each time: no cache hit
		got, err := provider.GetObjectMetadata(ref, nil, client, store)
		require.NoError(t, err)
		assert.Equal(t, "x", got.Labels["app"])
	}
	assert.Equal(t, 1, *built, "discovery is read once, not per event")
	assert.Equal(t, 5, gets(client))
}

func TestGetObjectMetadataRemembersDeletedObjects(t *testing.T) {
	provider, _, _ := newTestProvider(t)
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	store := metrics.NewMetricsStore("test_not_found_")
	defer metrics.DestroyMetricsStore(store)

	for i := 0; i < 3; i++ {
		ref := podRef("gone", "uid-gone")
		ref.ResourceVersion = string(rune('0' + i))
		_, err := provider.GetObjectMetadata(ref, nil, client, store)
		assert.True(t, errors.IsNotFound(err), "a deleted object is still reported as not found")
	}
	assert.Equal(t, 1, gets(client), "the API is asked once per deleted object")

	// Another object of the same name is not affected.
	_, err := provider.GetObjectMetadata(podRef("gone", "uid-other"), nil, client, store)
	assert.True(t, errors.IsNotFound(err))
	assert.Equal(t, 2, gets(client))
}

func TestGetObjectMetadataRefreshesDiscoveryForAnUnknownKind(t *testing.T) {
	provider, mapper, built := newTestProvider(t)
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	store := metrics.NewMetricsStore("test_unknown_kind_")
	defer metrics.DestroyMetricsStore(store)

	ref := &corev1.ObjectReference{APIVersion: "example.com/v1", Kind: "Widget", Namespace: "ns", Name: "w", UID: "uid-w"}
	_, err := provider.GetObjectMetadata(ref, nil, client, store)
	assert.True(t, meta.IsNoMatchError(err))
	assert.Equal(t, 1, mapper.resets, "an unknown kind refreshes discovery once")
	assert.Equal(t, 1, *built)
	assert.Equal(t, 0, gets(client))
}

func TestGetObjectMetadataDoesNotRememberAMissingEndpoint(t *testing.T) {
	provider, _, _ := newTestProvider(t)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", UID: "uid-a", Labels: map[string]string{"app": "x"}}}
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), toUnstructured(t, pod))
	first := true
	client.PrependReactor("get", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		if first {
			first = false
			// What client-go makes of "404 page not found" from a version no
			// longer served.
			return true, nil, errors.NewGenericServerResponse(404, "GET", schema.GroupResource{Resource: "pods"}, "a", "404 page not found", 0, true)
		}
		return false, nil, nil
	})
	store := metrics.NewMetricsStore("test_missing_endpoint_")
	defer metrics.DestroyMetricsStore(store)

	ref := podRef("a", "uid-a")
	ref.ResourceVersion = "1"
	_, err := provider.GetObjectMetadata(ref, nil, client, store)
	assert.True(t, errors.IsNotFound(err))

	ref.ResourceVersion = "2"
	got, err := provider.GetObjectMetadata(ref, nil, client, store)
	require.NoError(t, err, "a missing endpoint does not mark the object as deleted")
	assert.Equal(t, "x", got.Labels["app"])
}

func TestGetObjectMetadataThrottlesDiscoveryRefreshes(t *testing.T) {
	provider, mapper, _ := newTestProvider(t)
	now := time.Now()
	provider.now = func() time.Time { return now }
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	store := metrics.NewMetricsStore("test_reset_throttle_")
	defer metrics.DestroyMetricsStore(store)

	ref := &corev1.ObjectReference{APIVersion: "example.com/v1", Kind: "Widget", Namespace: "ns", Name: "w", UID: "uid-w"}
	for i := 0; i < 5; i++ {
		_, err := provider.GetObjectMetadata(ref, nil, client, store)
		assert.True(t, meta.IsNoMatchError(err))
	}
	assert.Equal(t, 1, mapper.resets, "repeated unknown kinds refresh discovery once per interval")

	now = now.Add(minDiscoveryResetInterval + time.Second)
	_, _ = provider.GetObjectMetadata(ref, nil, client, store)
	assert.Equal(t, 2, mapper.resets)
}

func TestGetObjectMetadataRefreshesDiscoveryForEachNewKind(t *testing.T) {
	provider, mapper, _ := newTestProvider(t)
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	store := metrics.NewMetricsStore("test_reset_per_kind_")
	defer metrics.DestroyMetricsStore(store)

	for _, kind := range []string{"Widget", "Gadget"} {
		ref := &corev1.ObjectReference{APIVersion: "example.com/v1", Kind: kind, Namespace: "ns", Name: "w", UID: k8stypes.UID("uid-" + kind)}
		_, err := provider.GetObjectMetadata(ref, nil, client, store)
		assert.True(t, meta.IsNoMatchError(err))
	}
	assert.Equal(t, 2, mapper.resets, "a kind refreshed just before does not hold back another")
}

// installingMapper learns the Widget kind on its first Reset, like a
// discovery-backed mapper after a CRD is installed.
type installingMapper struct {
	*countingMapper
	mu sync.Mutex
}

func (m *installingMapper) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.resets == 0 {
		time.Sleep(20 * time.Millisecond) // a refresh takes a while
		m.Add(schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Widget"}, meta.RESTScopeNamespace)
	}
	m.resets++
}

func (m *installingMapper) RESTMapping(gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.countingMapper.RESTMapping(gk, versions...)
}

func TestGetObjectMetadataConcurrentMissesAllSeeTheRefresh(t *testing.T) {
	provider, base, _ := newTestProvider(t)
	mapper := &installingMapper{countingMapper: base}
	provider.newMapper = func(discovery.DiscoveryInterface) restMapper { return mapper }
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	store := metrics.NewMetricsStore("test_concurrent_misses_")
	defer metrics.DestroyMetricsStore(store)

	var wg sync.WaitGroup
	var noMatch atomic.Int64
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ref := &corev1.ObjectReference{APIVersion: "example.com/v1", Kind: "Widget", Namespace: "ns", Name: "w", UID: "uid-w"}
			if _, err := provider.GetObjectMetadata(ref, nil, client, store); meta.IsNoMatchError(err) {
				noMatch.Add(1)
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, int64(0), noMatch.Load(), "a lookup throttled by another's refresh still sees it")
	assert.Equal(t, 1, mapper.resets)
}
