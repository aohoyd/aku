package plugin

import (
	"github.com/aohoyd/aku/internal/k8s"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// ScanCache memoises whole-bucket reads for the duration of ONE issues scan.
//
// The memo is keyed on the BUCKET the question resolves to, never on the
// namespace it was asked about, and that distinction is the whole bound. In
// All-Namespaces mode — the issues queue's normal mode — every namespace's
// question is answered from the one `(gvr, "")` bucket, so a namespace-keyed memo
// would re-`List` and re-partition that whole bucket once per distinct Service
// namespace and, with one Service per namespace, never hit at all. Keyed on the
// bucket the cost is `O(Σ bucket)` per scan: one `store.List(gvr, bucket)` per
// (gvr, bucket), with the per-namespace answers served from a namespace index
// built lazily on the first namespaced question about that bucket.
//
// It exists because Detector is a per-OBJECT interface while some detections are
// per-NAMESPACE questions. The Service no-endpoints check is the case: a
// selector match is a question about every pod in the namespace, so it cannot be
// narrowed to the O(1) Store.Get the missing-reference detector uses. Run once
// per cached Service it re-Lists the whole pods bucket — which in the issues
// queue's usual All-Namespaces mode is every pod in the cluster — and re-filters
// it by namespace, on the Bubble Tea update goroutine, on every
// ResourceUpdatedMsg. 200 Services over 3,000 pods is ~600k pointer copies per
// tick, and scaledToZero adds two more full-bucket Lists per Service on top.
//
// The seam is the Cluster, NOT the Detector signature. Widening
// Detect(cl, obj, cache) was considered and rejected: it would put a
// pipeline-internal optimisation into the interface every plugin implements, and
// every implementor would have to accept and ignore it. Instead the issues scan
// decorates the Cluster it already passes (WithScanCache) and a detector reads
// through CachedObjects, which is a plain uncached bucket read for any caller
// whose Cluster carries no cache — a Detector called outside a scan, or a test.
//
// One consequence is deliberate and worth stating: within a scan every reader
// sees the SAME snapshot of a bucket, even if an informer writes to it midway
// through. That is the more consistent answer, not a staler one — two Services
// disagreeing about the pod set inside one scan would be a worse bug than either
// answer alone — and the next informer tick re-scans with a fresh cache anyway.
//
// The zero value is ready to use, and a *ScanCache is scan-scoped: keeping one
// across ticks would freeze the queue on the first tick's data.
//
// Not safe for concurrent use. A scan is one synchronous pass on one goroutine.
type ScanCache struct {
	entries map[scanCacheKey]*scanCacheEntry
}

type scanCacheKey struct {
	gvr schema.GroupVersionResource
	// bucket is the RESOLVED k8s.Store bucket — "" for the all-namespaces one —
	// and not the namespace the caller asked about. See the type comment.
	bucket string
}

// scanCacheEntry is one bucket, read once. index is the by-namespace partition of
// objs, built on demand: a caller asking about the bucket's own namespace (and
// every caller of an all-namespaces question) needs no partition at all.
type scanCacheEntry struct {
	objs  []*unstructured.Unstructured
	index map[string][]*unstructured.Unstructured
}

// namespaced returns the entry's objects that live in namespace, building the
// index on first use.
func (e *scanCacheEntry) namespaced(namespace string) []*unstructured.Unstructured {
	if e.index == nil {
		e.index = make(map[string][]*unstructured.Unstructured)
		for _, obj := range e.objs {
			ns := obj.GetNamespace()
			e.index[ns] = append(e.index[ns], obj)
		}
	}
	return e.index[namespace]
}

// scanCached is the accessor a decorated Cluster answers. It is unexported so
// the cache cannot become part of any plugin's public surface: the only way to
// reach it is CachedObjects.
type scanCached interface {
	scanCache() *ScanCache
}

// WithScanCache returns cl decorated so that CachedObjects reads through cache.
// A nil cache returns cl unchanged, so callers need no branch.
func WithScanCache(cl Cluster, cache *ScanCache) Cluster {
	if cl == nil || cache == nil {
		return cl
	}
	return scanCachingCluster{Cluster: cl, cache: cache}
}

// scanCachingCluster is the decorator. It embeds the Cluster so Store() and
// Discovery() — and any interface a future Cluster gains — pass straight
// through: everything that reads a cluster must keep working on the decorated
// one, since the scan hands it to the owner walk and to every detector.
type scanCachingCluster struct {
	Cluster
	cache *ScanCache
}

func (c scanCachingCluster) scanCache() *ScanCache { return c.cache }

// CachedObjects returns the cached objects of gvr that live in namespace, and
// whether the bucket that answered is synced. It is the read a Detector should
// use for a whole-namespace question, and the ONLY thing that consults a
// ScanCache.
//
// The bucket choice mirrors the asymmetry k8s.Store.Get already implements for
// single objects: the kind's own (gvr, namespace) bucket is consulted first,
// then the all-namespaces (gvr, "") bucket, which is where a pane running in
// All-Namespaces mode — the issues queue's normal mode — puts everything. When
// the answering bucket is the all-namespaces one and a REAL namespace was asked
// about, the result is filtered to that namespace, so a same-labelled object
// elsewhere can never answer the query.
//
// namespace == "" means ALL NAMESPACES here, exactly as it does in
// k8s.Store.List, scanEntry.bucket and RefExists' HasSynced fallback — never
// "the empty namespace". The bucket is therefore returned VERBATIM for it,
// filtered by nothing. Filtering it on `GetNamespace() == ""` would be right for
// a cluster-scoped kind and catastrophically wrong for a namespaced one: it
// would empty the bucket while still reporting covered == true, which is the one
// answer — "scanned, nothing there" — the coverage tri-state exists to make
// unsayable.
//
// Coverage is the same tri-state everything else in the queue uses, collapsed to
// the two answers this call can give: covered=false means the question could not
// be answered at all and the caller must stay silent, never that the namespace
// is empty. A SYNCED but empty bucket is a real answer.
func CachedObjects(cl Cluster, gvr schema.GroupVersionResource, namespace string) (objs []*unstructured.Unstructured, covered bool) {
	if cached, ok := cl.(scanCached); ok {
		if cache := cached.scanCache(); cache != nil {
			return cache.lookup(cl, gvr, namespace)
		}
	}
	return readBucket(cl, gvr, namespace)
}

// lookup answers from the memo, materialising each BUCKET at most once per scan
// however many namespaces are asked about it.
//
// Coverage is re-resolved per call rather than memoised. It is two map reads
// under the store's RLock — nothing compared with the List it guards — and it is
// what picks the memo key in the first place, so memoising it would need a second
// namespace-keyed map to hold the answers this one no longer keys on.
func (c *ScanCache) lookup(cl Cluster, gvr schema.GroupVersionResource, namespace string) ([]*unstructured.Unstructured, bool) {
	store := StoreOf(cl)
	if store == nil {
		return nil, false
	}
	bucket, covered := resolveBucket(store, gvr, namespace)
	if !covered {
		return nil, false
	}

	key := scanCacheKey{gvr: gvr, bucket: bucket}
	entry, ok := c.entries[key]
	if !ok {
		entry = &scanCacheEntry{objs: store.List(gvr, bucket)}
		if c.entries == nil {
			c.entries = map[scanCacheKey]*scanCacheEntry{}
		}
		c.entries[key] = entry
	}
	// The bucket IS the answer whenever it is the one the question named — which
	// includes the all-namespaces question, where "" means every namespace rather
	// than the blank one.
	if bucket == namespace {
		return entry.objs, true
	}
	return entry.namespaced(namespace), true
}

// resolveBucket picks the bucket that can answer a question about namespace —
// the kind's own, else the all-namespaces one — and reports whether it is synced.
// (nil, false) territory is the caller's: an unresolved bucket is unverifiable,
// never empty.
func resolveBucket(store *k8s.Store, gvr schema.GroupVersionResource, namespace string) (bucket string, covered bool) {
	if store.HasSynced(gvr, namespace) {
		return namespace, true
	}
	if namespace != "" && store.HasSynced(gvr, "") {
		return "", true
	}
	return "", false
}

// readBucket is the uncached read: resolve the bucket, then narrow it to the
// namespace only when the bucket is wider than the question.
func readBucket(cl Cluster, gvr schema.GroupVersionResource, namespace string) ([]*unstructured.Unstructured, bool) {
	store := StoreOf(cl)
	if store == nil {
		return nil, false
	}
	bucket, covered := resolveBucket(store, gvr, namespace)
	if !covered {
		return nil, false
	}

	all := store.List(gvr, bucket)
	if bucket == namespace {
		return all, true
	}
	// Store.List allocates a fresh slice on every call, so compacting in place
	// touches nothing anyone else holds.
	kept := all[:0]
	for _, obj := range all {
		if obj.GetNamespace() == namespace {
			kept = append(kept, obj)
		}
	}
	return kept, true
}
