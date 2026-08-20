package plugin

import (
	"testing"

	"github.com/aohoyd/aku/internal/k8s"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var scanCacheGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}

// scanCacheCluster carries a store and a discovery so the decorator's
// pass-through can be asserted on both.
type scanCacheCluster struct {
	store     *k8s.Store
	discovery *k8s.Discovery
}

func (c *scanCacheCluster) Store() *k8s.Store         { return c.store }
func (c *scanCacheCluster) Discovery() *k8s.Discovery { return c.discovery }

func scanCachePod(namespace, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   map[string]any{"name": name, "namespace": namespace},
	}}
}

// syncedStore builds a nil-client store whose (gvr, namespace) bucket is marked
// synced and seeded with pods.
func syncedStore(namespace string, pods ...*unstructured.Unstructured) *k8s.Store {
	store := k8s.NewStore(nil, "test", nil)
	store.MarkSyncedForTest(scanCacheGVR, namespace)
	for _, pod := range pods {
		store.CacheUpsert(scanCacheGVR, namespace, pod)
	}
	return store
}

func names(objs []*unstructured.Unstructured) []string {
	out := make([]string, 0, len(objs))
	for _, obj := range objs {
		out = append(out, obj.GetName())
	}
	return out
}

// The whole point of the type: N callers asking the same question inside one
// scan cost ONE bucket read, not N.
//
// The read count is asserted two ways, because either alone is weak. The memo's
// own size says the bucket was consulted once; the mid-scan write says the
// second caller really answered from the memo rather than from a store that
// happened not to change.
func TestCachedObjectsReadsEachBucketOncePerScan(t *testing.T) {
	store := syncedStore("default", scanCachePod("default", "api-1"))
	cl := WithScanCache(&scanCacheCluster{store: store}, &ScanCache{})

	first, covered := CachedObjects(cl, scanCacheGVR, "default")
	if !covered || len(first) != 1 {
		t.Fatalf("first read = %v (covered %v), want one pod", names(first), covered)
	}

	store.CacheUpsert(scanCacheGVR, "default", scanCachePod("default", "api-2"))

	second, _ := CachedObjects(cl, scanCacheGVR, "default")
	if len(second) != 1 {
		t.Errorf("second read = %v, want the same one-pod snapshot: the bucket was read twice",
			names(second))
	}

	cache := cl.(scanCachingCluster).cache
	if len(cache.entries) != 1 {
		t.Errorf("cache holds %d entries, want 1 per (gvr, namespace)", len(cache.entries))
	}
}

// A caller whose Cluster carries no cache reads the store live. The decoration
// is an optimisation and must never be a behaviour: Detectors run outside a scan
// too.
func TestCachedObjectsWithoutACacheReadsLive(t *testing.T) {
	store := syncedStore("default", scanCachePod("default", "api-1"))
	cl := &scanCacheCluster{store: store}

	if objs, _ := CachedObjects(cl, scanCacheGVR, "default"); len(objs) != 1 {
		t.Fatalf("first read = %v, want one pod", names(objs))
	}
	store.CacheUpsert(scanCacheGVR, "default", scanCachePod("default", "api-2"))
	if objs, _ := CachedObjects(cl, scanCacheGVR, "default"); len(objs) != 2 {
		t.Errorf("second read = %v, want both pods", names(objs))
	}
}

// Buckets are memoised per (gvr, BUCKET): two namespaces each holding their own
// synced bucket are two reads, and neither may answer the other.
func TestCachedObjectsKeysOnNamespace(t *testing.T) {
	store := k8s.NewStore(nil, "test", nil)
	for _, ns := range []string{"default", "prod"} {
		store.MarkSyncedForTest(scanCacheGVR, ns)
		store.CacheUpsert(scanCacheGVR, ns, scanCachePod(ns, "api"))
	}
	cl := WithScanCache(&scanCacheCluster{store: store}, &ScanCache{})

	for _, ns := range []string{"default", "prod"} {
		objs, covered := CachedObjects(cl, scanCacheGVR, ns)
		if !covered || len(objs) != 1 || objs[0].GetNamespace() != ns {
			t.Errorf("%s: read %v (covered %v), want one pod in %s", ns, names(objs), covered, ns)
		}
	}
	if cache := cl.(scanCachingCluster).cache; len(cache.entries) != 2 {
		t.Errorf("cache holds %d entries, want one per bucket", len(cache.entries))
	}
}

// THE bound the memo exists for, and the case a namespace-keyed one missed
// entirely: in All-Namespaces mode every namespace's question is answered from
// the ONE (gvr, "") bucket, so N Services in N namespaces must still cost a
// single store.List — not one per namespace, which is byte-identical to no memo
// at all when there is one Service per namespace.
func TestCachedObjectsReadsTheSharedBucketOnceAcrossNamespaces(t *testing.T) {
	store := k8s.NewStore(nil, "test", nil)
	store.MarkSyncedForTest(scanCacheGVR, "")
	for _, ns := range []string{"a", "b", "c"} {
		store.CacheUpsert(scanCacheGVR, "", scanCachePod(ns, "api"))
	}
	cl := WithScanCache(&scanCacheCluster{store: store}, &ScanCache{})

	for _, ns := range []string{"a", "b", "c"} {
		objs, covered := CachedObjects(cl, scanCacheGVR, ns)
		if !covered || len(objs) != 1 || objs[0].GetNamespace() != ns {
			t.Errorf("%s: read %v (covered %v), want the one pod in %s", ns, names(objs), covered, ns)
		}
	}
	if cache := cl.(scanCachingCluster).cache; len(cache.entries) != 1 {
		t.Errorf("cache holds %d entries, want 1: three namespaces resolve to one bucket", len(cache.entries))
	}

	// The snapshot property still holds per bucket: a mid-scan write is invisible
	// to every namespace served by it, not just to the one that read it first.
	store.CacheUpsert(scanCacheGVR, "", scanCachePod("d", "api"))
	if objs, _ := CachedObjects(cl, scanCacheGVR, "d"); len(objs) != 0 {
		t.Errorf("read %v after a mid-scan write, want the pre-write snapshot", names(objs))
	}
}

// namespace == "" is ALL namespaces, the spelling k8s.Store.List and
// scanEntry.bucket already use. The bucket must come back verbatim: filtering it
// on GetNamespace() == "" would report a synced-and-empty answer for every
// namespaced kind, which is the one thing the coverage tri-state exists to
// prevent.
func TestCachedObjectsAllNamespacesReturnsTheBucketVerbatim(t *testing.T) {
	store := k8s.NewStore(nil, "test", nil)
	store.MarkSyncedForTest(scanCacheGVR, "")
	store.CacheUpsert(scanCacheGVR, "", scanCachePod("default", "api"))
	store.CacheUpsert(scanCacheGVR, "", scanCachePod("other", "web"))

	for _, cl := range []Cluster{
		&scanCacheCluster{store: store},
		WithScanCache(&scanCacheCluster{store: store}, &ScanCache{}),
	} {
		objs, covered := CachedObjects(cl, scanCacheGVR, "")
		if !covered {
			t.Fatal("not covered; the (gvr, \"\") bucket is synced")
		}
		if len(objs) != 2 {
			t.Errorf("read %v, want both namespaced pods", names(objs))
		}
	}
}

// The All-Namespaces fallback, and its namespace filter. A pane in
// All-Namespaces mode puts everything in the (gvr, "") bucket keyed
// namespace/name, so the read must find the pods there — and must never let a
// same-named pod from another namespace answer.
func TestCachedObjectsFallsBackToTheAllNamespacesBucket(t *testing.T) {
	store := k8s.NewStore(nil, "test", nil)
	store.MarkSyncedForTest(scanCacheGVR, "")
	store.CacheUpsert(scanCacheGVR, "", scanCachePod("default", "api"))
	store.CacheUpsert(scanCacheGVR, "", scanCachePod("other", "api"))

	for _, cl := range []Cluster{
		&scanCacheCluster{store: store},
		WithScanCache(&scanCacheCluster{store: store}, &ScanCache{}),
	} {
		objs, covered := CachedObjects(cl, scanCacheGVR, "default")
		if !covered {
			t.Fatal("not covered; the (gvr, \"\") bucket is synced")
		}
		if len(objs) != 1 || objs[0].GetNamespace() != "default" {
			t.Errorf("read %v, want only the default-namespace pod", names(objs))
		}
	}
}

// Coverage is the tri-state everything else in the queue uses: an unsynced
// bucket is unverifiable, never "empty". Nothing is memoised for it — there is no
// bucket to key on — and re-resolving costs only the two HasSynced map reads that
// decided it.
func TestCachedObjectsUnsyncedBucketIsNotCovered(t *testing.T) {
	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(scanCacheGVR, "default", scanCachePod("default", "api"))
	cl := WithScanCache(&scanCacheCluster{store: store}, &ScanCache{})

	if objs, covered := CachedObjects(cl, scanCacheGVR, "default"); covered || objs != nil {
		t.Errorf("read %v (covered %v), want (nil, false)", names(objs), covered)
	}
	if cache := cl.(scanCachingCluster).cache; len(cache.entries) != 0 {
		t.Errorf("cache holds %d entries, want none: an uncovered read has no bucket to memoise", len(cache.entries))
	}
}

// The decorator must be transparent: the scan hands the decorated cluster to the
// owner walk and to every detector, so anything that reads a cluster has to keep
// working on it.
func TestWithScanCachePassesTheClusterThrough(t *testing.T) {
	store := k8s.NewStore(nil, "test", nil)
	discovery := k8s.NewDiscovery()
	cl := WithScanCache(&scanCacheCluster{store: store, discovery: discovery}, &ScanCache{})

	if StoreOf(cl) != store {
		t.Error("Store() did not pass through the decorator")
	}
	if DiscoveryOf(cl) != discovery {
		t.Error("Discovery() did not pass through the decorator")
	}
}

// Nil inputs are answers, not panics: a degraded connection supplies no cluster,
// and a caller with no cache must not have to branch.
func TestWithScanCacheNilInputs(t *testing.T) {
	if got := WithScanCache(nil, &ScanCache{}); got != nil {
		t.Errorf("WithScanCache(nil, cache) = %v, want nil", got)
	}
	cl := &scanCacheCluster{store: k8s.NewStore(nil, "test", nil)}
	if got := WithScanCache(cl, nil); got != Cluster(cl) {
		t.Error("WithScanCache(cl, nil) must return cl unchanged")
	}
	if objs, covered := CachedObjects(nil, scanCacheGVR, "default"); objs != nil || covered {
		t.Errorf("CachedObjects(nil, …) = %v, %v; want nil, false", names(objs), covered)
	}
	storeless := WithScanCache(&scanCacheCluster{}, &ScanCache{})
	if objs, covered := CachedObjects(storeless, scanCacheGVR, "default"); objs != nil || covered {
		t.Errorf("CachedObjects(storeless, …) = %v, %v; want nil, false", names(objs), covered)
	}
}
