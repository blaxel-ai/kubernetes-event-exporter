package kube

import (
	"context"
	stderrors "errors"
	"strings"
	"sync"
	"time"

	"github.com/blaxel-ai/kubernetes-event-exporter/pkg/metrics"
	lru "github.com/hashicorp/golang-lru"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/restmapper"
)

type ObjectMetadataProvider interface {
	GetObjectMetadata(reference *v1.ObjectReference, clientset *kubernetes.Clientset, dynClient dynamic.Interface, metricsStore *metrics.Store) (ObjectMetadata, error)
}

// restMapper resolves a kind to its resource. It is meta.ResettableRESTMapper so
// a kind the cached discovery does not know yet (a CRD installed after start)
// can trigger one refresh.
type restMapper interface {
	meta.RESTMapper
	Reset()
}

// minNotFoundCacheSize keeps the UIDs of deleted objects for at least this
// many objects: short-lived pods are deleted by the thousand, and an entry is
// only a UID.
const minNotFoundCacheSize = 16384

// minDiscoveryResetInterval is the least time between two discovery refreshes
// for the same unknown kind. A kind discovery does not know (an aggregated API
// that is down, a CRD version no longer served) would otherwise refetch the
// whole discovery for every one of its events, from every lookup worker at
// once. It is per kind, so a newly installed kind is never held back by
// another kind refreshed just before.
const minDiscoveryResetInterval = 30 * time.Second

// lookupTimeout bounds one GET of an involved object. A stalled request would
// otherwise hold its lookup worker, and on shutdown keep the sinks from
// flushing before the pod is killed.
const lookupTimeout = 5 * time.Second

type ObjectMetadataCache struct {
	cache *lru.ARCCache
	// notFound remembers the UIDs of objects the API server said are gone. A
	// UID is never reused, so the answer never changes: without this, every
	// event of a deleted object (most events of short-lived pods) cost an API
	// call that was bound to fail.
	notFound *lru.ARCCache

	mapperOnce sync.Once
	mapper     restMapper
	// newMapper builds the mapper from the discovery client. Swapped in tests.
	newMapper func(discovery.DiscoveryInterface) restMapper

	resetMu sync.Mutex
	// lastReset is when discovery was last refreshed for each unknown kind.
	// It holds only kinds discovery did not know, so it stays small.
	lastReset map[schema.GroupVersionKind]time.Time
	// now is the clock. Swapped in tests.
	now func() time.Time
}

var _ ObjectMetadataProvider = &ObjectMetadataCache{}

type ObjectMetadata struct {
	Annotations     map[string]string
	Labels          map[string]string
	OwnerReferences []metav1.OwnerReference
	Deleted         bool
}

func NewObjectMetadataProvider(size int) ObjectMetadataProvider {
	cache, err := lru.NewARC(size)
	if err != nil {
		panic("cannot init cache: " + err.Error())
	}
	notFound, err := lru.NewARC(max(size, minNotFoundCacheSize))
	if err != nil {
		panic("cannot init cache: " + err.Error())
	}

	var o ObjectMetadataProvider = &ObjectMetadataCache{
		cache:     cache,
		notFound:  notFound,
		newMapper: newDiscoveryMapper,
		now:       time.Now,
	}

	return o
}

// newDiscoveryMapper reads the API server's discovery once and keeps it in
// memory. Discovery used to be read again for every lookup, which is several
// requests and a large response to parse per event.
func newDiscoveryMapper(client discovery.DiscoveryInterface) restMapper {
	return restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(client))
}

func (o *ObjectMetadataCache) restMapping(gk schema.GroupKind, version string, clientset *kubernetes.Clientset) (*meta.RESTMapping, error) {
	o.mapperOnce.Do(func() {
		var client discovery.DiscoveryInterface
		if clientset != nil {
			client = clientset.Discovery()
		}
		o.mapper = o.newMapper(client)
	})
	mapping, err := o.mapper.RESTMapping(gk, version)
	if meta.IsNoMatchError(err) {
		// A kind installed after the discovery was read: read it once more.
		// The mapper does not do it itself once its cache is filled. Every
		// caller retries, not only the one that refreshed: refreshFor waits
		// for a refresh in progress, so the others see the new discovery.
		o.refreshFor(gk.WithVersion(version))
		mapping, err = o.mapper.RESTMapping(gk, version)
	}
	return mapping, err
}

// refreshFor refreshes discovery for an unknown kind, at most once per
// minDiscoveryResetInterval for each kind. The refresh runs under the lock,
// so a caller that finds it throttled returns only once the refresh it was
// throttled by is done.
func (o *ObjectMetadataCache) refreshFor(gvk schema.GroupVersionKind) {
	o.resetMu.Lock()
	defer o.resetMu.Unlock()
	now := o.now()
	if last, ok := o.lastReset[gvk]; ok && now.Sub(last) < minDiscoveryResetInterval {
		return
	}
	if o.lastReset == nil {
		o.lastReset = map[schema.GroupVersionKind]time.Time{}
	}
	o.lastReset[gvk] = now
	o.mapper.Reset()
}

// isObjectNotFound reports whether the API server said the object itself does
// not exist. A 404 for a missing endpoint (a resource version no longer
// served, an aggregated API that is gone) carries no Status from the server:
// client-go marks it as an unexpected response. It says nothing about the
// object, which may well be live, so it must not be remembered by UID.
func isObjectNotFound(err error) bool {
	if !errors.IsNotFound(err) {
		return false
	}
	var status errors.APIStatus
	if !stderrors.As(err, &status) {
		return false
	}
	if details := status.Status().Details; details != nil {
		for _, cause := range details.Causes {
			if cause.Type == metav1.CauseTypeUnexpectedServerResponse {
				return false
			}
		}
	}
	return true
}

func (o *ObjectMetadataCache) GetObjectMetadata(reference *v1.ObjectReference, clientset *kubernetes.Clientset, dynClient dynamic.Interface, metricsStore *metrics.Store) (ObjectMetadata, error) {
	// ResourceVersion changes when the object is updated.
	// We use "UID/ResourceVersion" as cache key so that if the object is updated we get the new metadata.
	cacheKey := strings.Join([]string{string(reference.UID), reference.ResourceVersion}, "/")
	if val, ok := o.cache.Get(cacheKey); ok {
		metricsStore.KubeApiReadCacheHits.Inc()
		return val.(ObjectMetadata), nil
	}

	var group, version string
	s := strings.Split(reference.APIVersion, "/")
	if len(s) == 1 {
		group = ""
		version = s[0]
	} else {
		group = s[0]
		version = s[1]
	}

	gk := schema.GroupKind{Group: group, Kind: reference.Kind}

	mapping, err := o.restMapping(gk, version, clientset)
	if err != nil {
		return ObjectMetadata{}, err
	}

	if reference.UID != "" {
		if _, gone := o.notFound.Get(reference.UID); gone {
			metricsStore.KubeApiReadCacheHits.Inc()
			return ObjectMetadata{}, errors.NewNotFound(mapping.Resource.GroupResource(), reference.Name)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), lookupTimeout)
	item, err := dynClient.
		Resource(mapping.Resource).
		Namespace(reference.Namespace).
		Get(ctx, reference.Name, metav1.GetOptions{})
	cancel()

	metricsStore.KubeApiReadRequests.Inc()

	if err != nil {
		if reference.UID != "" && isObjectNotFound(err) {
			o.notFound.Add(reference.UID, struct{}{})
		}
		return ObjectMetadata{}, err
	}

	objectMetadata := ObjectMetadata{
		OwnerReferences: item.GetOwnerReferences(),
		Labels:          item.GetLabels(),
		Annotations:     item.GetAnnotations(),
	}

	if item.GetDeletionTimestamp() != nil {
		objectMetadata.Deleted = true
	}

	o.cache.Add(cacheKey, objectMetadata)
	return objectMetadata, nil
}
