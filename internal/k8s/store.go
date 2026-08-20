package k8s

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
)

// watchKey uniquely identifies an active watch.
type watchKey struct {
	GVR       schema.GroupVersionResource
	Namespace string
}

// Store manages dynamic informers per (GVR, namespace) pair.
// It maintains a thread-safe cache and pushes updates via send func.
type Store struct {
	client    dynamic.Interface
	ctxName   string // kube-context this store belongs to; stamped onto ResourceUpdatedMsg
	static    bool // when true (the manifest pseudo-cluster) the cache is the sole copy of the data; teardown is suppressed
	mu        sync.RWMutex
	cache     map[watchKey]map[string]*unstructured.Unstructured // outer=watchKey, inner=name
	informers map[watchKey]context.CancelFunc
	synced    map[watchKey]bool // buckets whose informer completed its initial list; see HasSynced
	stripped  map[watchKey]bool // buckets fed by a SubscribeStripped informer; see StripPayloads
	send      func(tea.Msg)
	debouncer *Debouncer
}

// MarkStatic flags this store as a static, client-less pseudo-cluster (the
// pinned "manifests" context). A static store has no informers, so its cache is
// the only copy of its data and can never be repopulated. Unsubscribe and
// UnsubscribeAll therefore no-op on it: tearing a bucket down would orphan that
// data permanently. Subscribe still returns the cached items synchronously,
// which is the sole population path for such a store.
func (s *Store) MarkStatic() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.static = true
}

// NewStore creates a new Store for the given kube-context. ctxName is stamped
// onto every ResourceUpdatedMsg so the app can route updates to the panes
// belonging to that cluster. send can be nil initially and set later via SetSend.
func NewStore(client dynamic.Interface, ctxName string, send func(tea.Msg)) *Store {
	s := &Store{
		client:    client,
		ctxName:   ctxName,
		cache:     make(map[watchKey]map[string]*unstructured.Unstructured),
		informers: make(map[watchKey]context.CancelFunc),
		synced:    make(map[watchKey]bool),
		stripped:  make(map[watchKey]bool),
		send:      send,
	}
	s.debouncer = NewDebouncer(50*time.Millisecond, s.doNotify)
	return s
}

// Context returns the kube-context name this store belongs to.
func (s *Store) Context() string { return s.ctxName }

// SetSend sets the send function (typically p.Send from tea.Program).
func (s *Store) SetSend(send func(tea.Msg)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.send = send
}

// Subscribe starts an informer for the given GVR+namespace if not already running.
// Returns the current cached items immediately.
//
// Objects reach the cache WHOLE. Every ordinary pane goes through here, so a
// Secret view can still show its data; SubscribeStripped is the opt-in that does
// not, and a Subscribe over a bucket some earlier SubscribeStripped is feeding
// REPLACES that informer with a full one (see subscribe).
func (s *Store) Subscribe(gvr schema.GroupVersionResource, namespace string) []*unstructured.Unstructured {
	return s.subscribe(gvr, namespace, false)
}

// SubscribeStripped is Subscribe for a bucket that is watched only so that
// EXISTENCE and KEY questions about its objects can be answered — the issues
// queue's reference targets, which it never lists as rows.
//
// Its informer runs StripPayloads over every object BEFORE the cache sees it, so
// the bucket holds names, keys and the rest of the metadata but no values. That
// is the difference between watching `secrets@""` and holding every
// `helm.sh/release.v1` blob in the cluster in RSS — routinely 100 KB to 1 MB per
// release revision — for a subscription nothing ever renders.
//
// The contract that comes with it: objects from a stripped bucket are usable for
// existence and key checks and NOTHING else. `.data`/`.binaryData` keys are
// present with EMPTY values, so a reader that renders them shows a ConfigMap of
// blanks rather than failing. Anything that must display or decode a value has to
// go through Subscribe, which supersedes a stripped subscription of the same
// bucket rather than sharing it.
func (s *Store) SubscribeStripped(gvr schema.GroupVersionResource, namespace string) []*unstructured.Unstructured {
	return s.subscribe(gvr, namespace, true)
}

func (s *Store) subscribe(gvr schema.GroupVersionResource, namespace string, strip bool) []*unstructured.Unstructured {
	key := watchKey{GVR: gvr, Namespace: namespace}

	s.mu.Lock()
	if _, exists := s.informers[key]; exists {
		// A full subscription over a stripped bucket must WIN: the stripped cache
		// cannot answer the question a pane is about to ask, and the two cannot
		// coexist because a bucket has one informer. The reverse — a stripped
		// subscription over a full bucket — is a no-op: full objects answer an
		// existence check perfectly well, and downgrading would break whichever
		// pane asked for the full ones.
		if strip || !s.stripped[key] {
			s.mu.Unlock()
			return s.List(gvr, namespace)
		}
		s.teardownLocked(key)
	}

	// Initialize cache bucket
	if s.cache[key] == nil {
		s.cache[key] = make(map[string]*unstructured.Unstructured)
	}
	if strip {
		s.stripped[key] = true
	} else {
		delete(s.stripped, key)
	}

	// Guard against a nil dynamic client. Starting an informer over a nil client
	// makes the dynamic informer's watch func dereference it on a background
	// goroutine, panicking asynchronously (and unrecoverably). Degraded clusters
	// and unit tests that build a Store without a real client carry a nil client;
	// for them keep the cache bucket but do not launch an informer. Cached items
	// stay available via List / CacheUpsert.
	if s.client == nil {
		s.mu.Unlock()
		return s.List(gvr, namespace)
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.informers[key] = cancel
	s.mu.Unlock()

	go s.runInformer(ctx, key, strip)

	return s.List(gvr, namespace)
}

// teardownLocked stops one bucket's informer and drops everything derived from
// it. The caller must hold s.mu. It is the shared body of Unsubscribe and of the
// stripped→full upgrade in subscribe, so the two cannot drift over which maps a
// torn-down bucket leaves entries in.
func (s *Store) teardownLocked(key watchKey) {
	if cancel, ok := s.informers[key]; ok {
		cancel()
		delete(s.informers, key)
	}
	delete(s.cache, key)
	delete(s.synced, key)
	delete(s.stripped, key)
	s.debouncer.Cancel(key)
}

// IsSubscribed reports whether an informer has been started (and not yet
// unsubscribed) for the given GVR+namespace. It is side-effect-free: it only
// inspects the existing informers map under the store's lock and never starts an
// informer. This lets callers (and tests) observe whether Subscribe was invoked
// for a key without depending on the asynchronously-populated informer cache
// that List reads from (which is empty immediately after Subscribe, regardless
// of whether Subscribe ran).
func (s *Store) IsSubscribed(gvr schema.GroupVersionResource, namespace string) bool {
	key := watchKey{GVR: gvr, Namespace: namespace}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.informers[key]
	return ok
}

// HasSynced reports whether the cache bucket for GVR+namespace is known to
// hold the full server-side contents of that bucket — i.e. whether an empty
// bucket may be read as "there are no such objects".
//
// It exists because "synced and genuinely empty" and "never synced" are
// otherwise indistinguishable, and conflating them is unsafe in one specific
// direction. A cross-object checker that asks "does Secret regcred exist?" by
// looking in an unsynced bucket sees nothing and concludes the reference is
// dangling. For a user without RBAC to list Secrets cluster-wide — a common
// setup — that bucket stays empty forever, and every Secret reference in the
// cluster is reported as missing. IsSubscribed cannot substitute: it reports
// that an informer was *started*, not that it ever listed anything, and on a
// nil-client store Subscribe creates the empty bucket and returns at the
// nil-client guard without registering an informer at all. Callers must treat
// "not synced" as unverifiable and stay silent, never as "absent".
//
// Sync is tracked per (GVR, namespace) bucket, set once the bucket's informer
// completes its initial list, and cleared by Unsubscribe / UnsubscribeAll.
//
// Static store rule: a static (pinned "manifests" pseudo-cluster) store runs no
// informers, so it would never report synced under the rule above. Instead, a
// bucket on a static store is synced IFF it is non-empty. The reasoning:
//   - The static cache is authoritative for what the manifest defines, so a
//     blanket "subscribed ⇒ synced" is tempting — but Subscribe creates the
//     bucket BEFORE the nil-client guard, so "was subscribed" is evidence of
//     nothing whatsoever.
//   - It would also be wrong. manifest.Load's makePod copies the whole pod
//     template — imagePullSecrets, volumes, serviceAccountName — so treating
//     every subscribed bucket as authoritative would emit a missing-reference
//     finding for every object the manifest does not itself define. Pull
//     secrets and ServiceAccounts provisioned outside the chart are the common
//     case: a false-positive flood.
//   - "Non-empty" splits it correctly. A manifest that defines ConfigMaps and
//     references an undefined one still surfaces the genuine authoring bug,
//     while a manifest containing no Secrets at all stays silent about Secrets.
func (s *Store) HasSynced(gvr schema.GroupVersionResource, namespace string) bool {
	key := watchKey{GVR: gvr, Namespace: namespace}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.synced[key] {
		return true
	}
	return s.static && len(s.cache[key]) > 0
}

// markSynced records that the bucket's informer finished its initial list. It
// no-ops when the informer is no longer registered, so a sync completing
// concurrently with Unsubscribe cannot resurrect coverage for a torn-down
// bucket.
func (s *Store) markSynced(key watchKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.informers[key]; !ok {
		return
	}
	s.synced[key] = true
}

// MarkSyncedForTest marks one (gvr, namespace) bucket as synced. It is a
// test-only seam (mirroring NotifyForTest) for the nil-client stores that
// content-bearing tests in other packages build with NewStore(nil, …) +
// CacheUpsert: those run no informer, so without this the "bucket is covered
// and the object is genuinely absent" branch of a reference check is
// unreachable and cannot be tested at all.
func (s *Store) MarkSyncedForTest(gvr schema.GroupVersionResource, namespace string) {
	key := watchKey{GVR: gvr, Namespace: namespace}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.synced[key] = true
}

// SubscriptionKeys returns a human-readable snapshot of the informer keys
// currently registered on the store, each formatted as
// "group/version/resource@namespace", in unspecified order. Side-effect-free;
// useful for observability and test diagnostics.
func (s *Store) SubscriptionKeys() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	keys := make([]string, 0, len(s.informers))
	for k := range s.informers {
		keys = append(keys, k.GVR.String()+"@"+k.Namespace)
	}
	return keys
}

// Unsubscribe stops the informer for a GVR+namespace and clears its cache.
func (s *Store) Unsubscribe(gvr schema.GroupVersionResource, namespace string) {
	key := watchKey{GVR: gvr, Namespace: namespace}
	s.mu.Lock()
	defer s.mu.Unlock()

	// A static store's cache is its only copy of the data; never tear it down.
	if s.static {
		return
	}

	s.teardownLocked(key)
}

// UnsubscribeAll stops all informers and clears all caches.
func (s *Store) UnsubscribeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()

	// A static store's cache is its only copy of the data; never tear it down.
	if s.static {
		return
	}

	s.debouncer.Stop()
	for _, cancel := range s.informers {
		cancel()
	}
	s.informers = make(map[watchKey]context.CancelFunc)
	s.cache = make(map[watchKey]map[string]*unstructured.Unstructured)
	s.synced = make(map[watchKey]bool)
	s.stripped = make(map[watchKey]bool)
}

// List returns cached items for a GVR+namespace (no API call).
// The returned pointers are shared with the cache; callers must not mutate them.
func (s *Store) List(gvr schema.GroupVersionResource, namespace string) []*unstructured.Unstructured {
	key := watchKey{GVR: gvr, Namespace: namespace}
	s.mu.RLock()
	defer s.mu.RUnlock()

	bucket := s.cache[key]
	if bucket == nil {
		return nil
	}
	items := make([]*unstructured.Unstructured, 0, len(bucket))
	for _, obj := range bucket {
		items = append(items, obj)
	}
	return items
}

// CountInNamespace sums the cached objects across every GVR bucket for the given
// namespace. The static manifest store dual-keys every object into the
// all-namespaces ("") bucket exactly once, so CountInNamespace("") yields the
// total distinct object count for such a store without enumerating GVRs.
func (s *Store) CountInNamespace(namespace string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for key, bucket := range s.cache {
		if key.Namespace == namespace {
			n += len(bucket)
		}
	}
	return n
}

// cacheKeyFor builds an object's key within a watch bucket from its namespace
// and name. Namespaced objects are keyed "namespace/name" so the
// all-namespaces ("") bucket cannot collide two same-named objects.
func cacheKeyFor(namespace, name string) string {
	if namespace != "" {
		return namespace + "/" + name
	}
	return name
}

// cacheObjKey returns a unique key for an object within a watch bucket.
// For namespaced objects, includes namespace to avoid collisions in all-namespaces mode.
func cacheObjKey(obj *unstructured.Unstructured) string {
	return cacheKeyFor(obj.GetNamespace(), obj.GetName())
}

// Get returns the single cached object with the given namespace and name, or
// nil if it is not cached. Unlike List — which allocates and fills a slice of
// the entire bucket on every call, and so is an allocation storm when used once
// per reference on every informer tick — Get is an O(1) lookup in the
// already-name-keyed cache map and allocates only its key string.
//
// namespace is the OBJECT's namespace ("" for cluster-scoped kinds). The
// object's own (gvr, namespace) bucket is consulted first, then the
// all-namespaces (gvr, "") bucket, which is where a pane running in
// All-Namespaces mode puts everything. Both lookups key on namespace+name, so a
// same-named object in a different namespace never answers the query.
//
// The returned pointer is shared with the cache; callers must not mutate it.
//
// Get says nothing about coverage: nil means "not in the cache", which is only
// "does not exist" when HasSynced reports true for the bucket that was
// consulted. Because Get spans two buckets, a caller gating on coverage must
// accept either — HasSynced(gvr, ns) || HasSynced(gvr, "").
func (s *Store) Get(gvr schema.GroupVersionResource, namespace, name string) *unstructured.Unstructured {
	if name == "" {
		return nil
	}
	objKey := cacheKeyFor(namespace, name)

	s.mu.RLock()
	defer s.mu.RUnlock()

	if obj := s.cache[watchKey{GVR: gvr, Namespace: namespace}][objKey]; obj != nil {
		return obj
	}
	if namespace == "" {
		return nil // that WAS the all-namespaces bucket
	}
	return s.cache[watchKey{GVR: gvr, Namespace: ""}][objKey]
}

// CacheUpsert adds or updates an object in the cache. Used internally and for testing.
func (s *Store) CacheUpsert(gvr schema.GroupVersionResource, namespace string, obj *unstructured.Unstructured) {
	key := watchKey{GVR: gvr, Namespace: namespace}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache[key] == nil {
		s.cache[key] = make(map[string]*unstructured.Unstructured)
	}
	s.cache[key][cacheObjKey(obj)] = obj.DeepCopy()
}

// CacheDelete removes an object from the cache. Used internally and for testing.
func (s *Store) CacheDelete(gvr schema.GroupVersionResource, namespace string, obj *unstructured.Unstructured) {
	key := watchKey{GVR: gvr, Namespace: namespace}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache[key] != nil {
		delete(s.cache[key], cacheObjKey(obj))
	}
}

// payloadFields are the object fields StripPayloads blanks. They are the only
// places a ConfigMap or a Secret carries bulk: `.data` and `.binaryData` as the
// API returns them, and `.stringData`, which is write-only and should never come
// back from a watch but costs nothing to cover.
var payloadFields = []string{"data", "binaryData", "stringData"}

// StripPayloads blanks the VALUES of a ConfigMap's or Secret's payload maps in
// place, leaving the keys — and every other field, metadata included — untouched.
// It also drops the two fields that carry a second copy of the payload:
// `metadata.managedFields` (a per-key entry for every key) and the
// `kubectl.kubernetes.io/last-applied-configuration` annotation (the entire
// object, data and all, as JSON).
//
// The keys have to survive. The reference-target subscriptions this exists for
// are read by workload.MissingRefs, whose configMapKeyRef/secretKeyRef checks ask
// whether a key is PRESENT (through containers.ConfigMapTextData /
// SecretTextData) — a Secret stripped down to its name alone would answer "no
// such key" for every env var in the cluster and fabricate a MissingSecretKey
// finding per reference, which is exactly the failure the coverage tri-state
// exists to prevent.
//
// It is a no-op on any object with none of those fields, so the same transform
// serves every kind a stripped subscription might watch.
//
// It MUTATES obj, which is safe for and only for an object coming off an
// informer's own decode: nothing else has seen it yet. Store.CacheUpsert
// DeepCopies on the way in, so the cached copy is independent of it either way.
func StripPayloads(obj *unstructured.Unstructured) {
	if obj == nil || obj.Object == nil {
		return
	}
	for _, field := range payloadFields {
		payload, ok := obj.Object[field].(map[string]any)
		if !ok {
			continue
		}
		for k := range payload {
			payload[k] = ""
		}
	}
	unstructured.RemoveNestedField(obj.Object, "metadata", "managedFields")
	unstructured.RemoveNestedField(obj.Object, "metadata", "annotations",
		"kubectl.kubernetes.io/last-applied-configuration")
}

// stripTransform is StripPayloads as an informer TransformFunc: it runs on the
// watch's decode goroutine, before the object is cached anywhere, so a payload a
// stripped subscription never wanted is never retained. Anything that is not an
// *Unstructured (a tombstone, say) passes through untouched.
func stripTransform(in any) (any, error) {
	if obj, ok := in.(*unstructured.Unstructured); ok {
		StripPayloads(obj)
	}
	return in, nil
}

func (s *Store) runInformer(ctx context.Context, key watchKey, strip bool) {
	factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(
		s.client, 30*time.Second, key.Namespace, nil,
	)
	informer := factory.ForResource(key.GVR).Informer()
	if strip {
		// SetTransform only ever fails on an already-started informer, and the
		// factory above is fresh — but a silently UNstripped Secret informer is the
		// whole bug this guards against, so refuse to start one and drop the
		// registration so a later Subscribe can try again.
		if err := informer.SetTransform(stripTransform); err != nil {
			s.Unsubscribe(key.GVR, key.Namespace)
			return
		}
	}

	// Suppress per-object notifications during initial list sync.
	// After sync completes, we send one notification with the full state.
	var synced atomic.Bool

	informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if u, ok := obj.(*unstructured.Unstructured); ok {
				s.CacheUpsert(key.GVR, key.Namespace, u)
				if synced.Load() {
					s.debouncer.Trigger(key)
				}
			}
		},
		UpdateFunc: func(_, obj any) {
			if u, ok := obj.(*unstructured.Unstructured); ok {
				s.CacheUpsert(key.GVR, key.Namespace, u)
				if synced.Load() {
					s.debouncer.Trigger(key)
				}
			}
		},
		DeleteFunc: func(obj any) {
			u, ok := obj.(*unstructured.Unstructured)
			if !ok {
				// Handle tombstone from missed watch events
				tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
				if !ok {
					return
				}
				u, ok = tombstone.Obj.(*unstructured.Unstructured)
				if !ok {
					return
				}
			}
			s.CacheDelete(key.GVR, key.Namespace, u)
			if synced.Load() {
				s.debouncer.Trigger(key)
			}
		},
	})

	factory.Start(ctx.Done())
	// WaitForCacheSync returns false when ctx was cancelled before the initial
	// list completed; only a true result means the bucket really is covered, so
	// only then is the bucket's sync flag published for HasSynced. The local
	// `synced` flag keeps its original unconditional semantics (it only gates
	// per-object notification noise).
	listed := cache.WaitForCacheSync(ctx.Done(), informer.HasSynced)
	synced.Store(true)
	if listed {
		s.markSynced(key)
	}
	if ctx.Err() == nil {
		s.doNotify(key)
	}
	<-ctx.Done()
	factory.Shutdown()
}

func (s *Store) doNotify(key watchKey) {
	s.mu.RLock()
	send := s.send
	s.mu.RUnlock()
	if send != nil {
		send(ResourceUpdatedMsg{GVR: key.GVR, Namespace: key.Namespace, Context: s.ctxName})
	}
}

// NotifyForTest synchronously drives the store's notify path for one (gvr,
// namespace) key, invoking the currently-wired send func. It is a test-only
// observability seam (mirroring IsSubscribed / SubscriptionKeys) that lets tests
// in other packages assert SetSend wired the send func functionally, without a
// live informer.
func (s *Store) NotifyForTest(gvr schema.GroupVersionResource, namespace string) {
	s.doNotify(watchKey{GVR: gvr, Namespace: namespace})
}

// ResourceUpdatedMsg is sent when informer data changes. Defined here to avoid import cycle.
// The app layer should match on this type.
type ResourceUpdatedMsg struct {
	GVR       schema.GroupVersionResource
	Namespace string
	// Context identifies the kube-context whose informer produced this update.
	// The app uses it to route the update only to panes on that cluster, so a
	// tick from one cluster never repaints a pane viewing another.
	Context string
}
