package kube

import (
	"context"
	"strings"
	"sync"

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
		o.mapper.Reset()
		mapping, err = o.mapper.RESTMapping(gk, version)
	}
	return mapping, err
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

	item, err := dynClient.
		Resource(mapping.Resource).
		Namespace(reference.Namespace).
		Get(context.Background(), reference.Name, metav1.GetOptions{})

	metricsStore.KubeApiReadRequests.Inc()

	if err != nil {
		if errors.IsNotFound(err) && reference.UID != "" {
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
