package k8s

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestStoreCacheUpsertAndList(t *testing.T) {
	s := NewStore(nil, "", nil)
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	obj.SetNamespace("default")

	s.CacheUpsert(gvr, "default", obj)
	items := s.List(gvr, "default")
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(items))
	}
	if items[0].GetName() != "test-pod" {
		t.Fatalf("expected 'test-pod', got '%s'", items[0].GetName())
	}
}

func TestStoreCacheDelete(t *testing.T) {
	s := NewStore(nil, "", nil)
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	s.CacheUpsert(gvr, "default", obj)

	s.CacheDelete(gvr, "default", obj)
	items := s.List(gvr, "default")
	if len(items) != 0 {
		t.Fatalf("expected 0 items after delete, got %d", len(items))
	}
}

func TestStoreListEmpty(t *testing.T) {
	s := NewStore(nil, "", nil)
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	items := s.List(gvr, "default")
	if items != nil {
		t.Fatalf("expected nil for empty cache, got %v", items)
	}
}

func TestStoreMultipleGVRs(t *testing.T) {
	s := NewStore(nil, "", nil)
	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	svcsGVR := schema.GroupVersionResource{Version: "v1", Resource: "services"}

	pod := &unstructured.Unstructured{}
	pod.SetName("my-pod")
	s.CacheUpsert(podsGVR, "default", pod)

	svc := &unstructured.Unstructured{}
	svc.SetName("my-svc")
	s.CacheUpsert(svcsGVR, "default", svc)

	pods := s.List(podsGVR, "default")
	svcs := s.List(svcsGVR, "default")
	if len(pods) != 1 || len(svcs) != 1 {
		t.Fatalf("expected 1 pod and 1 svc, got %d pods, %d svcs", len(pods), len(svcs))
	}
}

func TestStoreCountInNamespace(t *testing.T) {
	s := NewStore(nil, "", nil)
	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	svcsGVR := schema.GroupVersionResource{Version: "v1", Resource: "services"}

	// Mirror the static-manifest store's dual-keying: each namespaced object is
	// upserted under its namespace AND once into the all-namespaces ("") bucket.
	upsertDual := func(gvr schema.GroupVersionResource, ns, name string) {
		o := &unstructured.Unstructured{}
		o.SetName(name)
		o.SetNamespace(ns)
		s.CacheUpsert(gvr, ns, o)
		s.CacheUpsert(gvr, "", o)
	}

	// 2 pods + 1 svc in "default"; 1 pod in "kube-system".
	upsertDual(podsGVR, "default", "pod-a")
	upsertDual(podsGVR, "default", "pod-b")
	upsertDual(svcsGVR, "default", "svc-a")
	upsertDual(podsGVR, "kube-system", "pod-c")

	// The "" bucket holds every distinct object exactly once: 4 total.
	if got := s.CountInNamespace(""); got != 4 {
		t.Fatalf("expected CountInNamespace(\"\")=4 distinct objects, got %d", got)
	}

	// A namespaced bucket counts only that namespace's objects across all GVRs.
	if got := s.CountInNamespace("default"); got != 3 {
		t.Fatalf("expected CountInNamespace(\"default\")=3, got %d", got)
	}
	if got := s.CountInNamespace("kube-system"); got != 1 {
		t.Fatalf("expected CountInNamespace(\"kube-system\")=1, got %d", got)
	}

	// An unknown namespace counts zero.
	if got := s.CountInNamespace("nope"); got != 0 {
		t.Fatalf("expected CountInNamespace(\"nope\")=0, got %d", got)
	}
}

func TestStoreUnsubscribeClearsCache(t *testing.T) {
	s := NewStore(nil, "", nil)
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	s.CacheUpsert(gvr, "default", obj)

	s.Unsubscribe(gvr, "default")
	items := s.List(gvr, "default")
	if items != nil {
		t.Fatal("cache should be cleared after Unsubscribe")
	}
}

// TestStoreStaticUnsubscribePreservesCache verifies that a store marked static
// (the client-less manifest pseudo-cluster) never tears down its cache on
// Unsubscribe. Its cache is the sole copy of its data — no informer will ever
// repopulate it — so teardown would orphan it permanently (the bug behind
// "switching back to All Namespaces hides all pods forever").
func TestStoreStaticUnsubscribePreservesCache(t *testing.T) {
	s := NewStore(nil, "", nil)
	s.MarkStatic()
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	s.CacheUpsert(gvr, "", obj)

	s.Unsubscribe(gvr, "")
	if items := s.List(gvr, ""); len(items) != 1 {
		t.Fatalf("static store cache should survive Unsubscribe, got %d items", len(items))
	}
}

// TestStoreStaticUnsubscribeAllPreservesCache mirrors the above for the bulk
// teardown path (reloadAll's UnsubscribeAll).
func TestStoreStaticUnsubscribeAllPreservesCache(t *testing.T) {
	s := NewStore(nil, "", nil)
	s.MarkStatic()
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	s.CacheUpsert(gvr, "", obj)

	s.UnsubscribeAll()
	if items := s.List(gvr, ""); len(items) != 1 {
		t.Fatalf("static store cache should survive UnsubscribeAll, got %d items", len(items))
	}
}

func TestStoreUnsubscribeAll(t *testing.T) {
	s := NewStore(nil, "", nil)
	gvr1 := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	gvr2 := schema.GroupVersionResource{Version: "v1", Resource: "services"}

	obj1 := &unstructured.Unstructured{}
	obj1.SetName("pod")
	s.CacheUpsert(gvr1, "default", obj1)

	obj2 := &unstructured.Unstructured{}
	obj2.SetName("svc")
	s.CacheUpsert(gvr2, "default", obj2)

	s.UnsubscribeAll()
	if s.List(gvr1, "default") != nil || s.List(gvr2, "default") != nil {
		t.Fatal("all caches should be cleared after UnsubscribeAll")
	}
}

func TestStoreNotify(t *testing.T) {
	var received bool
	var got tea.Msg
	s := NewStore(nil, "prod-ctx", func(msg tea.Msg) {
		received = true
		got = msg
	})
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	s.CacheUpsert(gvr, "default", obj)
	s.doNotify(watchKey{GVR: gvr, Namespace: "default"})

	if !received {
		t.Fatal("send function should have been called")
	}

	upd, ok := got.(ResourceUpdatedMsg)
	if !ok {
		t.Fatalf("expected ResourceUpdatedMsg, got %T", got)
	}
	if upd.Context != "prod-ctx" {
		t.Fatalf("expected msg.Context %q, got %q", "prod-ctx", upd.Context)
	}
	if upd.GVR != gvr {
		t.Fatalf("expected msg.GVR %v, got %v", gvr, upd.GVR)
	}
	if upd.Namespace != "default" {
		t.Fatalf("expected msg.Namespace %q, got %q", "default", upd.Namespace)
	}
}

// TestStoreContextAccessor verifies the store reports the context name it was
// constructed with.
func TestStoreContextAccessor(t *testing.T) {
	s := NewStore(nil, "staging-ctx", nil)
	if s.Context() != "staging-ctx" {
		t.Fatalf("expected Context() %q, got %q", "staging-ctx", s.Context())
	}
}

func TestStoreCacheAllNamespacesNoCollision(t *testing.T) {
	s := NewStore(nil, "", nil)
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	// Two pods with same name in different namespaces, stored under all-ns watch key ""
	pod1 := &unstructured.Unstructured{}
	pod1.SetName("nginx")
	pod1.SetNamespace("staging")
	s.CacheUpsert(gvr, "", pod1)

	pod2 := &unstructured.Unstructured{}
	pod2.SetName("nginx")
	pod2.SetNamespace("production")
	s.CacheUpsert(gvr, "", pod2)

	items := s.List(gvr, "")
	if len(items) != 2 {
		t.Fatalf("expected 2 items (same name, different namespaces), got %d", len(items))
	}

	// Verify both namespaces are present
	nss := map[string]bool{}
	for _, item := range items {
		nss[item.GetNamespace()] = true
	}
	if !nss["staging"] || !nss["production"] {
		t.Fatalf("expected both staging and production, got %v", nss)
	}
}

func TestStoreCacheDeleteAllNamespaces(t *testing.T) {
	s := NewStore(nil, "", nil)
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	pod1 := &unstructured.Unstructured{}
	pod1.SetName("nginx")
	pod1.SetNamespace("staging")
	s.CacheUpsert(gvr, "", pod1)

	pod2 := &unstructured.Unstructured{}
	pod2.SetName("nginx")
	pod2.SetNamespace("production")
	s.CacheUpsert(gvr, "", pod2)

	// Delete only the staging one
	s.CacheDelete(gvr, "", pod1)
	items := s.List(gvr, "")
	if len(items) != 1 {
		t.Fatalf("expected 1 item after delete, got %d", len(items))
	}
	if items[0].GetNamespace() != "production" {
		t.Fatalf("expected production pod to remain, got %q", items[0].GetNamespace())
	}
}

func TestStoreDeepCopy(t *testing.T) {
	s := NewStore(nil, "", nil)
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	obj.SetLabels(map[string]string{"app": "test"})
	s.CacheUpsert(gvr, "default", obj)

	// Modify original
	obj.SetLabels(map[string]string{"app": "modified"})

	// Cached version should be unaffected
	items := s.List(gvr, "default")
	labels := items[0].GetLabels()
	if labels["app"] != "test" {
		t.Fatalf("expected cached label 'test', got '%s'", labels["app"])
	}
}

func TestStoreConcurrentCacheOperations(t *testing.T) {
	s := NewStore(nil, "", func(msg tea.Msg) {})
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	const goroutines = 20
	const opsPerGoroutine = 100

	var wg sync.WaitGroup

	// Spawn goroutines that perform concurrent CacheUpsert
	for i := range goroutines {
		wg.Go(func() {
			for j := range opsPerGoroutine {
				obj := &unstructured.Unstructured{}
				obj.SetName(fmt.Sprintf("pod-%d-%d", i, j))
				obj.SetNamespace("default")
				s.CacheUpsert(gvr, "default", obj)
			}
		})
	}

	// Spawn goroutines that perform concurrent List
	for range goroutines {
		wg.Go(func() {
			for range opsPerGoroutine {
				_ = s.List(gvr, "default")
			}
		})
	}

	// Spawn goroutines that perform concurrent CacheDelete
	for i := range goroutines {
		wg.Go(func() {
			for j := range opsPerGoroutine {
				obj := &unstructured.Unstructured{}
				obj.SetName(fmt.Sprintf("pod-%d-%d", i, j))
				obj.SetNamespace("default")
				s.CacheDelete(gvr, "default", obj)
			}
		})
	}

	wg.Wait()

	// Verify the store is still consistent: List should not panic
	items := s.List(gvr, "default")
	t.Logf("items remaining after concurrent ops: %d", len(items))
}

func TestStoreSubscribeUnsubscribeNoLeak(t *testing.T) {
	// NewStore with nil client: Subscribe will launch runInformer which will
	// panic or fail on nil client. We manually insert a cancel entry to
	// simulate the subscribe path without needing a real client.
	// Instead, we directly test Subscribe+Unsubscribe on cache-only paths.
	s := NewStore(nil, "", func(msg tea.Msg) {})
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	// Force GC and stabilize goroutine count
	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	before := runtime.NumGoroutine()

	const iterations = 50
	for range iterations {
		// Manually set up a cache bucket and informer cancel entry
		// to mimic Subscribe without starting a real informer (no k8s client).
		key := watchKey{GVR: gvr, Namespace: "default"}
		s.mu.Lock()
		if s.cache[key] == nil {
			s.cache[key] = make(map[string]*unstructured.Unstructured)
		}
		_, cancel := context.WithCancel(context.Background())
		s.informers[key] = cancel
		s.mu.Unlock()

		s.Unsubscribe(gvr, "default")
	}

	// Allow goroutines to settle
	runtime.GC()
	time.Sleep(100 * time.Millisecond)
	after := runtime.NumGoroutine()

	// Allow a small margin for runtime goroutines
	if after > before+5 {
		t.Fatalf("possible goroutine leak: before=%d, after=%d", before, after)
	}
}

// TestStoreSubscribeNilClientNoInformer verifies that Subscribe on a store with
// a nil dynamic client does not launch an informer goroutine (which would
// dereference the nil client on a background goroutine and panic
// asynchronously). It must instead behave like a cache-only store: return the
// currently-cached items and start no informer. Degraded clusters and many unit
// tests build a Store this way.
func TestStoreSubscribeNilClientNoInformer(t *testing.T) {
	s := NewStore(nil, "", nil)
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	// Seed one cached object so we can confirm Subscribe returns the cache.
	obj := &unstructured.Unstructured{}
	obj.SetName("cached-pod")
	obj.SetNamespace("default")
	s.CacheUpsert(gvr, "default", obj)

	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	before := runtime.NumGoroutine()

	// This must not panic and must not start an informer goroutine.
	items := s.Subscribe(gvr, "default")
	if len(items) != 1 || items[0].GetName() != "cached-pod" {
		t.Fatalf("expected the cached pod back from Subscribe, got %v", items)
	}

	// No informer should have been registered for the nil-client store.
	s.mu.RLock()
	_, hasInformer := s.informers[watchKey{GVR: gvr, Namespace: "default"}]
	s.mu.RUnlock()
	if hasInformer {
		t.Fatal("Subscribe on a nil-client store must not register an informer")
	}

	// Give any erroneously-launched informer goroutine a chance to appear.
	runtime.GC()
	time.Sleep(100 * time.Millisecond)
	after := runtime.NumGoroutine()
	if after > before+2 {
		t.Fatalf("Subscribe on a nil-client store started goroutines: before=%d, after=%d", before, after)
	}
}

// ---------------------------------------------------------------------------
// HasSynced — the cache-coverage signal
// ---------------------------------------------------------------------------

var (
	syncTestPodsGVR  = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	syncTestNodesGVR = schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
)

// TestStoreHasSyncedNeverSubscribed pins the base case the whole feature exists
// for: a bucket nobody ever watched is NOT synced, so "no objects here" is never
// mistaken for "no such objects exist".
func TestStoreHasSyncedNeverSubscribed(t *testing.T) {
	s := NewStore(nil, "", nil)
	if s.HasSynced(syncTestPodsGVR, "default") {
		t.Fatal("a never-subscribed bucket must not report synced")
	}
}

// TestStoreHasSyncedNilClientNotSynced covers the degraded/unit-test store:
// Subscribe returns at the nil-client guard having created only the empty cache
// bucket, so no informer ever runs and nothing can be synced. This is the case
// that makes "was subscribed" worthless as a coverage signal.
func TestStoreHasSyncedNilClientNotSynced(t *testing.T) {
	s := NewStore(nil, "", nil)
	s.Subscribe(syncTestPodsGVR, "default")

	// IsSubscribed reads false here precisely because of the nil-client guard;
	// pin that so the HasSynced assertion below is not accidentally vacuous.
	if s.IsSubscribed(syncTestPodsGVR, "default") {
		t.Fatal("nil-client Subscribe unexpectedly registered an informer")
	}
	if s.HasSynced(syncTestPodsGVR, "default") {
		t.Fatal("a nil-client store runs no informer and must never report synced")
	}

	// Cached content alone does not imply coverage on a non-static store: the
	// non-empty rule is a static-store-only concession (see the static tests).
	obj := &unstructured.Unstructured{}
	obj.SetName("api")
	obj.SetNamespace("default")
	s.CacheUpsert(syncTestPodsGVR, "default", obj)
	if s.HasSynced(syncTestPodsGVR, "default") {
		t.Fatal("a non-static store must not infer sync from a non-empty bucket")
	}
}

// TestStoreHasSyncedLiveInformer drives a real informer against a dynamicfake
// client and polls (never sleeps a fixed amount) until the bucket reports
// synced. Unsubscribe must then clear the flag: the bucket is gone, so its
// contents are unknown again.
func TestStoreHasSyncedLiveInformer(t *testing.T) {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		k8sruntime.NewScheme(),
		map[schema.GroupVersionResource]string{syncTestPodsGVR: "PodList"},
	)
	s := NewStore(dyn, "live", nil)
	t.Cleanup(s.UnsubscribeAll)

	if s.HasSynced(syncTestPodsGVR, "default") {
		t.Fatal("bucket reported synced before Subscribe")
	}

	s.Subscribe(syncTestPodsGVR, "default")

	deadline := time.Now().Add(10 * time.Second)
	for !s.HasSynced(syncTestPodsGVR, "default") {
		if time.Now().After(deadline) {
			t.Fatal("informer never reported synced within 10s")
		}
		time.Sleep(2 * time.Millisecond)
	}

	s.Unsubscribe(syncTestPodsGVR, "default")
	if s.HasSynced(syncTestPodsGVR, "default") {
		t.Fatal("Unsubscribe must clear the synced flag")
	}
}

// TestStoreHasSyncedUnsubscribeAllClears mirrors the above for the bulk teardown
// path.
func TestStoreHasSyncedUnsubscribeAllClears(t *testing.T) {
	s := NewStore(nil, "", nil)
	s.Subscribe(syncTestPodsGVR, "default")
	s.MarkSyncedForTest(syncTestPodsGVR, "default")
	if !s.HasSynced(syncTestPodsGVR, "default") {
		t.Fatal("MarkSyncedForTest did not take effect")
	}

	s.UnsubscribeAll()
	if s.HasSynced(syncTestPodsGVR, "default") {
		t.Fatal("UnsubscribeAll must clear the synced flags")
	}
}

// TestStoreHasSyncedStaticNonEmpty pins the static/pinned manifest rule: a
// subscribed bucket on a static store is synced IFF it holds objects. A manifest
// that defines ConfigMaps is authoritative about ConfigMaps; a manifest that
// defines no Secrets says nothing about Secrets, and treating "subscribed" as
// coverage there would flag every pull secret and ServiceAccount the chart does
// not itself create.
func TestStoreHasSyncedStaticNonEmpty(t *testing.T) {
	s := NewStore(nil, "manifests", nil)
	s.MarkStatic()

	cmGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	secGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

	s.Subscribe(cmGVR, "")
	s.Subscribe(secGVR, "")

	// Both buckets exist and both are subscribed; only one has content.
	if s.HasSynced(cmGVR, "") {
		t.Fatal("an empty static bucket must not report synced")
	}
	if s.HasSynced(secGVR, "") {
		t.Fatal("an empty static bucket must not report synced")
	}

	cm := &unstructured.Unstructured{}
	cm.SetName("app-config")
	cm.SetNamespace("default")
	s.CacheUpsert(cmGVR, "", cm)

	if !s.HasSynced(cmGVR, "") {
		t.Fatal("a non-empty static bucket must report synced")
	}
	if s.HasSynced(secGVR, "") {
		t.Fatal("the still-empty static secrets bucket must stay unsynced")
	}
}

// TestStoreHasSyncedStaticPerBucket verifies the static rule is evaluated per
// (gvr, namespace) bucket, not per GVR: manifest objects are dual-keyed into
// their own namespace and into "", and an unrelated namespace bucket stays
// unsynced.
func TestStoreHasSyncedStaticPerBucket(t *testing.T) {
	s := NewStore(nil, "manifests", nil)
	s.MarkStatic()

	obj := &unstructured.Unstructured{}
	obj.SetName("app-config")
	obj.SetNamespace("default")
	s.CacheUpsert(syncTestPodsGVR, "default", obj)
	s.CacheUpsert(syncTestPodsGVR, "", obj)

	if !s.HasSynced(syncTestPodsGVR, "default") {
		t.Fatal("namespaced static bucket with content must be synced")
	}
	if !s.HasSynced(syncTestPodsGVR, "") {
		t.Fatal("all-namespaces static bucket with content must be synced")
	}
	if s.HasSynced(syncTestPodsGVR, "kube-system") {
		t.Fatal("an empty static bucket in another namespace must not be synced")
	}
}

// TestStoreMarkSyncedForTest pins the test-only seam: nil-client stores (which
// every content-bearing test in the issues/workload packages builds) can be
// driven into the synced state so the "known-missing" branch of a reference
// check is reachable at all.
func TestStoreMarkSyncedForTest(t *testing.T) {
	s := NewStore(nil, "", nil)
	if s.HasSynced(syncTestPodsGVR, "default") {
		t.Fatal("precondition: bucket must start unsynced")
	}

	s.MarkSyncedForTest(syncTestPodsGVR, "default")

	if !s.HasSynced(syncTestPodsGVR, "default") {
		t.Fatal("MarkSyncedForTest must make HasSynced report true")
	}
	// It marks exactly one bucket.
	if s.HasSynced(syncTestPodsGVR, "other") {
		t.Fatal("MarkSyncedForTest leaked into another namespace bucket")
	}
	if s.HasSynced(syncTestNodesGVR, "default") {
		t.Fatal("MarkSyncedForTest leaked into another GVR")
	}

	// The flag survives content changes and is cleared by Unsubscribe.
	s.Unsubscribe(syncTestPodsGVR, "default")
	if s.HasSynced(syncTestPodsGVR, "default") {
		t.Fatal("Unsubscribe must clear a test-marked bucket too")
	}
}

// TestStoreMarkSyncedRequiresARegisteredInformer pins markSynced's guard, which
// is the one thing standing between an Unsubscribe and a resurrected coverage
// flag.
//
// runInformer calls markSynced from its own goroutine after WaitForCacheSync
// returns, so an Unsubscribe racing that return would otherwise publish "this
// bucket is covered" for a bucket whose cache has just been deleted — and a
// covered-but-empty bucket is exactly the state in which workload.RefExists
// reports every reference into it as dangling. Unsubscribe removes the informer
// entry, so the guard's absent-informer test is what makes the late mark a no-op.
//
// The informer entry is inserted by hand because the nil-client store runs no
// informer at all (Subscribe returns at its nil-client guard), which is the same
// seam TestStoreSubscribeUnsubscribeNoLeak uses.
func TestStoreMarkSyncedRequiresARegisteredInformer(t *testing.T) {
	s := NewStore(nil, "", nil)
	key := watchKey{GVR: syncTestPodsGVR, Namespace: "default"}

	// A bucket nobody registered an informer for: the late-sync case.
	s.markSynced(key)
	if s.HasSynced(syncTestPodsGVR, "default") {
		t.Fatal("markSynced on an unregistered bucket must be a no-op — a sync completing " +
			"after Unsubscribe would otherwise resurrect coverage for a deleted cache")
	}

	// With the informer registered it takes effect, so the assertion above is
	// about the guard and not about markSynced being broken outright.
	_, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.informers[key] = cancel
	s.mu.Unlock()
	s.markSynced(key)
	if !s.HasSynced(syncTestPodsGVR, "default") {
		t.Fatal("markSynced on a registered bucket must publish the sync flag")
	}

	// And the real sequence: Unsubscribe drops both the informer and the flag, so
	// a mark arriving afterwards cannot bring it back.
	s.Unsubscribe(syncTestPodsGVR, "default")
	s.markSynced(key)
	if s.HasSynced(syncTestPodsGVR, "default") {
		t.Fatal("a sync completing after Unsubscribe must not re-cover the bucket")
	}
}

// TestStoreHasSyncedConcurrent exercises HasSynced against concurrent
// Subscribe/Unsubscribe/mark traffic; the point is the -race run.
func TestStoreHasSyncedConcurrent(t *testing.T) {
	s := NewStore(nil, "", func(tea.Msg) {})

	const goroutines = 12
	const ops = 100

	var wg sync.WaitGroup
	for i := range goroutines {
		wg.Go(func() {
			ns := fmt.Sprintf("ns-%d", i)
			for range ops {
				s.Subscribe(syncTestPodsGVR, ns)
				s.MarkSyncedForTest(syncTestPodsGVR, ns)
				s.Unsubscribe(syncTestPodsGVR, ns)
			}
		})
	}
	for i := range goroutines {
		wg.Go(func() {
			ns := fmt.Sprintf("ns-%d", i)
			for range ops {
				_ = s.HasSynced(syncTestPodsGVR, ns)
				_ = s.HasSynced(syncTestPodsGVR, "")
			}
		})
	}
	wg.Wait()
}

// ---------------------------------------------------------------------------
// Get — the O(1) single-object accessor
// ---------------------------------------------------------------------------

func TestStoreGetPresent(t *testing.T) {
	s := NewStore(nil, "", nil)

	obj := &unstructured.Unstructured{}
	obj.SetName("api")
	obj.SetNamespace("default")
	s.CacheUpsert(syncTestPodsGVR, "default", obj)

	got := s.Get(syncTestPodsGVR, "default", "api")
	if got == nil {
		t.Fatal("Get returned nil for a cached object")
	}
	if got.GetName() != "api" || got.GetNamespace() != "default" {
		t.Fatalf("Get returned %s/%s, want default/api", got.GetNamespace(), got.GetName())
	}

	// Same pointer List hands out — Get is an alias into the cache, not a copy.
	items := s.List(syncTestPodsGVR, "default")
	if len(items) != 1 {
		t.Fatalf("List returned %d items, want 1", len(items))
	}
	if items[0] != got {
		t.Fatal("Get must return the same pointer List does")
	}
}

func TestStoreGetAbsentAndUnknownBucket(t *testing.T) {
	s := NewStore(nil, "", nil)

	obj := &unstructured.Unstructured{}
	obj.SetName("api")
	obj.SetNamespace("default")
	s.CacheUpsert(syncTestPodsGVR, "default", obj)

	if got := s.Get(syncTestPodsGVR, "default", "nope"); got != nil {
		t.Fatalf("Get for a missing name returned %v, want nil", got)
	}
	if got := s.Get(syncTestPodsGVR, "kube-system", "api"); got != nil {
		t.Fatalf("Get on an unsubscribed bucket returned %v, want nil", got)
	}
	if got := s.Get(syncTestNodesGVR, "default", "api"); got != nil {
		t.Fatalf("Get on an unknown GVR returned %v, want nil", got)
	}
	if got := s.Get(syncTestPodsGVR, "default", ""); got != nil {
		t.Fatalf("Get with an empty name returned %v, want nil", got)
	}
}

// TestStoreGetClusterScoped covers the cluster-scoped shape, where cacheObjKey is
// the bare name and the bucket is "".
func TestStoreGetClusterScoped(t *testing.T) {
	s := NewStore(nil, "", nil)

	node := &unstructured.Unstructured{}
	node.SetName("worker-1")
	s.CacheUpsert(syncTestNodesGVR, "", node)

	if got := s.Get(syncTestNodesGVR, "", "worker-1"); got == nil || got.GetName() != "worker-1" {
		t.Fatalf("Get for a cluster-scoped object returned %v, want worker-1", got)
	}
	if got := s.Get(syncTestNodesGVR, "", "worker-2"); got != nil {
		t.Fatalf("Get for an absent node returned %v, want nil", got)
	}
}

// TestStoreGetAllNamespacesFallback pins the lookup a reference check in
// All-Namespaces mode depends on: the object lives only in the "" bucket, keyed
// namespace/name. Matching on the bare name would cross namespaces, so a pod in
// "other" must not answer a lookup for "default".
func TestStoreGetAllNamespacesFallback(t *testing.T) {
	s := NewStore(nil, "", nil)

	a := &unstructured.Unstructured{}
	a.SetName("regcred")
	a.SetNamespace("default")
	s.CacheUpsert(syncTestPodsGVR, "", a)

	b := &unstructured.Unstructured{}
	b.SetName("only-there")
	b.SetNamespace("other")
	s.CacheUpsert(syncTestPodsGVR, "", b)

	got := s.Get(syncTestPodsGVR, "default", "regcred")
	if got == nil || got.GetNamespace() != "default" {
		t.Fatalf("Get did not fall back to the all-namespaces bucket, got %v", got)
	}
	if got := s.Get(syncTestPodsGVR, "default", "only-there"); got != nil {
		t.Fatalf("Get matched across namespaces: %s/%s", got.GetNamespace(), got.GetName())
	}
	if got := s.Get(syncTestPodsGVR, "other", "only-there"); got == nil {
		t.Fatal("Get should find the other-namespace object under its own namespace")
	}
}

// TestStoreGetOwnBucketWinsOverAllNamespaces documents the precedence: the
// namespaced bucket is consulted first, the "" bucket only as a fallback.
func TestStoreGetOwnBucketWinsOverAllNamespaces(t *testing.T) {
	s := NewStore(nil, "", nil)

	own := &unstructured.Unstructured{}
	own.SetName("api")
	own.SetNamespace("default")
	own.SetResourceVersion("2")
	s.CacheUpsert(syncTestPodsGVR, "default", own)

	stale := &unstructured.Unstructured{}
	stale.SetName("api")
	stale.SetNamespace("default")
	stale.SetResourceVersion("1")
	s.CacheUpsert(syncTestPodsGVR, "", stale)

	got := s.Get(syncTestPodsGVR, "default", "api")
	if got == nil || got.GetResourceVersion() != "2" {
		t.Fatalf("Get preferred the wrong bucket, got %v", got)
	}
}

// TestStoreGetDoesNotMaterialiseBucket asserts the O(1) property by behaviour:
// Get is a map lookup, so its allocation volume is independent of bucket size,
// while List (the thing a per-reference lookup must NOT use) allocates the whole
// bucket every call.
func TestStoreGetDoesNotMaterialiseBucket(t *testing.T) {
	s := NewStore(nil, "", nil)
	const n = 2000
	for i := range n {
		o := &unstructured.Unstructured{}
		o.SetName(fmt.Sprintf("pod-%d", i))
		o.SetNamespace("default")
		s.CacheUpsert(syncTestPodsGVR, "default", o)
	}

	allocBytes := func(f func()) uint64 {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range 100 {
			f()
		}
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}

	getBytes := allocBytes(func() { _ = s.Get(syncTestPodsGVR, "default", "pod-1234") })
	listBytes := allocBytes(func() { _ = s.List(syncTestPodsGVR, "default") })

	if getBytes*10 >= listBytes {
		t.Fatalf("Get allocated %d bytes vs List's %d over a %d-object bucket; Get must not materialise the bucket", getBytes, listBytes, n)
	}
}

// The GVRs the stripped-subscription tests drive. Secrets and ConfigMaps are the
// two payload-bearing reference targets the issues queue watches.
var (
	stripSecretsGVR    = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	stripConfigMapsGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
)

// helmReleaseSecret is the object the whole strip exists for: a
// `helm.sh/release.v1` Secret whose single `release` value is the entire chart
// state, routinely 100 KB to 1 MB, one per revision.
func helmReleaseSecret(namespace, name, blob string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
			"annotations": map[string]any{
				"kubectl.kubernetes.io/last-applied-configuration": blob,
				"meta.helm.sh/release-name":                        name,
			},
			"managedFields": []any{map[string]any{"manager": "helm"}},
		},
		"type": "helm.sh/release.v1",
		"data": map[string]any{"release": blob},
	}}
}

// StripPayloads keeps everything an existence-or-key check needs and discards
// everything else: names and data KEYS survive, values do not, and neither do the
// two fields that carry a second copy of the payload.
func TestStripPayloadsKeepsKeysAndDropsValues(t *testing.T) {
	obj := helmReleaseSecret("default", "sh.helm.release.v1.app.v3", "H4sIAAAA-a-very-large-blob")
	StripPayloads(obj)

	data, found, err := unstructured.NestedStringMap(obj.Object, "data")
	if err != nil || !found {
		t.Fatalf("data is gone (found=%v err=%v); a key check needs the keys", found, err)
	}
	if _, ok := data["release"]; !ok {
		t.Errorf("data = %v, want the %q key retained", data, "release")
	}
	if data["release"] != "" {
		t.Errorf("data[%q] = %q, want it blanked", "release", data["release"])
	}
	if obj.GetName() != "sh.helm.release.v1.app.v3" || obj.GetNamespace() != "default" {
		t.Errorf("identity lost: %s/%s", obj.GetNamespace(), obj.GetName())
	}
	if typ, _, _ := unstructured.NestedString(obj.Object, "type"); typ != "helm.sh/release.v1" {
		t.Errorf("type = %q, want it untouched — only the payload is stripped", typ)
	}
	// The two second copies of the payload.
	if _, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "metadata", "managedFields"); found {
		t.Error("managedFields survived the strip")
	}
	annotations := obj.GetAnnotations()
	if _, ok := annotations["kubectl.kubernetes.io/last-applied-configuration"]; ok {
		t.Error("last-applied-configuration survived the strip; it is the whole object again")
	}
	if annotations["meta.helm.sh/release-name"] == "" {
		t.Error("unrelated annotations must survive")
	}
}

// binaryData and stringData are blanked the same way, and an object with no
// payload fields at all is untouched — the same transform serves every kind a
// stripped subscription might watch.
func TestStripPayloadsOtherShapes(t *testing.T) {
	cm := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "app-config", "namespace": "default"},
		"data":       map[string]any{"app.yaml": "server:\n  port: 8080\n"},
		"binaryData": map[string]any{"cert.der": "AAECAw=="},
	}}
	StripPayloads(cm)
	for _, field := range []string{"data", "binaryData"} {
		got, found, err := unstructured.NestedStringMap(cm.Object, field)
		if err != nil || !found || len(got) != 1 {
			t.Fatalf("%s = %v (found=%v err=%v), want its one key kept", field, got, found, err)
		}
		for k, v := range got {
			if v != "" {
				t.Errorf("%s[%q] = %q, want blank", field, k, v)
			}
		}
	}

	sa := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ServiceAccount",
		"metadata": map[string]any{"name": "builder", "namespace": "default"},
	}}
	before := sa.DeepCopy()
	StripPayloads(sa)
	if !reflect.DeepEqual(sa, before) {
		t.Errorf("an object with no payload fields was modified: %v", sa)
	}

	StripPayloads(nil) // must not panic
}

// End to end through a real informer: a stripped subscription caches keys without
// values, and a NORMAL subscription of another bucket is completely unaffected —
// the strip is opt-in per subscription, never a property of the store or the kind.
func TestSubscribeStrippedCachesKeysWithoutValues(t *testing.T) {
	const blob = "H4sIAAAA-a-very-large-blob"
	stripped := helmReleaseSecret("default", "sh.helm.release.v1.app.v3", blob)
	full := helmReleaseSecret("other", "sh.helm.release.v1.app.v3", blob)

	scheme := k8sruntime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{stripSecretsGVR: "SecretList"},
		stripped, full,
	)
	s := NewStore(dyn, "live", nil)
	t.Cleanup(s.UnsubscribeAll)

	s.SubscribeStripped(stripSecretsGVR, "default")
	s.Subscribe(stripSecretsGVR, "other")
	waitSynced(t, s, stripSecretsGVR, "default")
	waitSynced(t, s, stripSecretsGVR, "other")

	got := s.Get(stripSecretsGVR, "default", "sh.helm.release.v1.app.v3")
	if got == nil {
		t.Fatal("the stripped subscription cached nothing; existence checks need the object")
	}
	data, found, _ := unstructured.NestedStringMap(got.Object, "data")
	if !found {
		t.Fatal("the stripped object lost .data entirely; a key check would report every key missing")
	}
	if _, ok := data["release"]; !ok {
		t.Errorf("data = %v, want the %q key", data, "release")
	}
	if data["release"] != "" {
		t.Error("the stripped object still carries its payload")
	}

	// The other bucket went through plain Subscribe and must be whole.
	whole := s.Get(stripSecretsGVR, "other", "sh.helm.release.v1.app.v3")
	if whole == nil {
		t.Fatal("the normal subscription cached nothing")
	}
	if wholeData, _, _ := unstructured.NestedStringMap(whole.Object, "data"); wholeData["release"] != blob {
		t.Errorf("a normal subscription lost its payload: %q", wholeData["release"])
	}
}

// The upgrade path, which is what keeps a Secrets PANE correct after the issues
// queue has already stripped that bucket: a plain Subscribe over a stripped
// bucket replaces the informer with a full one. The reverse must NOT downgrade.
func TestSubscribeUpgradesAStrippedBucket(t *testing.T) {
	const blob = "H4sIAAAA-a-very-large-blob"
	secret := helmReleaseSecret("default", "sh.helm.release.v1.app.v3", blob)

	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		k8sruntime.NewScheme(),
		map[schema.GroupVersionResource]string{stripSecretsGVR: "SecretList"},
		secret,
	)
	s := NewStore(dyn, "live", nil)
	t.Cleanup(s.UnsubscribeAll)

	s.SubscribeStripped(stripSecretsGVR, "default")
	waitSynced(t, s, stripSecretsGVR, "default")

	// A Secrets pane opens on the same bucket.
	s.Subscribe(stripSecretsGVR, "default")
	waitSynced(t, s, stripSecretsGVR, "default")
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := s.Get(stripSecretsGVR, "default", "sh.helm.release.v1.app.v3")
		if got != nil {
			if data, _, _ := unstructured.NestedStringMap(got.Object, "data"); data["release"] == blob {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("Subscribe did not re-list the bucket whole after a stripped subscription")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// And a later stripped subscription must not throw the payload away again.
	s.SubscribeStripped(stripSecretsGVR, "default")
	got := s.Get(stripSecretsGVR, "default", "sh.helm.release.v1.app.v3")
	if data, _, _ := unstructured.NestedStringMap(got.Object, "data"); data["release"] != blob {
		t.Errorf("SubscribeStripped downgraded a full subscription: %q", data["release"])
	}
}

// waitSynced blocks until the bucket's informer has completed its initial list.
func waitSynced(t *testing.T, s *Store, gvr schema.GroupVersionResource, namespace string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !s.HasSynced(gvr, namespace) {
		if time.Now().After(deadline) {
			t.Fatalf("%s@%q never synced; subscriptions: %v", gvr.Resource, namespace, s.SubscriptionKeys())
		}
		time.Sleep(2 * time.Millisecond)
	}
}
