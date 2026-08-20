package workload

import (
	"testing"

	"github.com/aohoyd/aku/internal/k8s"
	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugin/plugintest"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// testSecretsGVR is the reference target for these tests. Secrets are the
// worst-case kind for the coverage question: they are the one a user most often
// cannot list cluster-wide, so an unsynced Secret bucket is the RBAC scenario
// RefExists exists to survive.
var testSecretsGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}

// secretObj builds a minimal unstructured Secret.
func secretObj(name, namespace string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"name": name, "namespace": namespace},
	}}
}

func TestRefExists(t *testing.T) {
	t.Run("bucket synced and object present", func(t *testing.T) {
		store := k8s.NewStore(nil, "test", nil)
		store.CacheUpsert(testSecretsGVR, "default", secretObj("regcred", "default"))
		store.MarkSyncedForTest(testSecretsGVR, "default")

		verifiable, exists := RefExists(plugintest.NewFakeCluster(store), testSecretsGVR, "default", "regcred")
		if !verifiable || !exists {
			t.Fatalf("got (verifiable=%v, exists=%v), want (true, true)", verifiable, exists)
		}
	})

	t.Run("bucket synced and object absent is known-missing", func(t *testing.T) {
		store := k8s.NewStore(nil, "test", nil)
		store.CacheUpsert(testSecretsGVR, "default", secretObj("other-secret", "default"))
		store.MarkSyncedForTest(testSecretsGVR, "default")

		verifiable, exists := RefExists(plugintest.NewFakeCluster(store), testSecretsGVR, "default", "regcred")
		if !verifiable || exists {
			t.Fatalf("got (verifiable=%v, exists=%v), want (true, false)", verifiable, exists)
		}
	})

	t.Run("all-namespaces bucket synced and object present", func(t *testing.T) {
		// The issues scan runs in All-Namespaces mode, so the target object is
		// commonly only in the "" bucket. Store.Get already falls back to it.
		store := k8s.NewStore(nil, "test", nil)
		store.CacheUpsert(testSecretsGVR, "", secretObj("regcred", "default"))
		store.MarkSyncedForTest(testSecretsGVR, "")

		verifiable, exists := RefExists(plugintest.NewFakeCluster(store), testSecretsGVR, "default", "regcred")
		if !verifiable || !exists {
			t.Fatalf("got (verifiable=%v, exists=%v), want (true, true)", verifiable, exists)
		}
	})

	t.Run("same name in a different namespace does not satisfy the reference", func(t *testing.T) {
		// The load-bearing case for keying on namespace+name rather than name
		// alone: in the "" bucket every namespace's objects sit side by side, so
		// a bare name match would let other-ns/regcred answer for
		// default/regcred and silently hide a real dangling reference.
		store := k8s.NewStore(nil, "test", nil)
		store.CacheUpsert(testSecretsGVR, "", secretObj("regcred", "other-ns"))
		store.MarkSyncedForTest(testSecretsGVR, "")

		verifiable, exists := RefExists(plugintest.NewFakeCluster(store), testSecretsGVR, "default", "regcred")
		if !verifiable || exists {
			t.Fatalf("got (verifiable=%v, exists=%v), want (true, false)", verifiable, exists)
		}
	})

	t.Run("neither bucket synced is unverifiable", func(t *testing.T) {
		// Content is present but nothing is marked synced: a cache holding some
		// objects is not evidence that it holds all of them.
		store := k8s.NewStore(nil, "test", nil)
		store.CacheUpsert(testSecretsGVR, "default", secretObj("other-secret", "default"))

		verifiable, exists := RefExists(plugintest.NewFakeCluster(store), testSecretsGVR, "default", "regcred")
		if verifiable || exists {
			t.Fatalf("got (verifiable=%v, exists=%v), want (false, false)", verifiable, exists)
		}
	})

	t.Run("a foreign synced bucket does not cover this one", func(t *testing.T) {
		// HasSynced is bucket-exact: coverage of secrets@other-ns says nothing
		// about secrets@default.
		store := k8s.NewStore(nil, "test", nil)
		store.MarkSyncedForTest(testSecretsGVR, "other-ns")

		verifiable, exists := RefExists(plugintest.NewFakeCluster(store), testSecretsGVR, "default", "regcred")
		if verifiable || exists {
			t.Fatalf("got (verifiable=%v, exists=%v), want (false, false)", verifiable, exists)
		}
	})

	t.Run("never-subscribed bucket is unverifiable", func(t *testing.T) {
		store := k8s.NewStore(nil, "test", nil)

		verifiable, exists := RefExists(plugintest.NewFakeCluster(store), testSecretsGVR, "default", "regcred")
		if verifiable || exists {
			t.Fatalf("got (verifiable=%v, exists=%v), want (false, false)", verifiable, exists)
		}
	})

	t.Run("subscribed but never synced is unverifiable", func(t *testing.T) {
		// Subscribe creates the (empty) bucket before the nil-client guard, so
		// "was subscribed" must not be mistaken for coverage.
		store := k8s.NewStore(nil, "test", nil)
		store.Subscribe(testSecretsGVR, "default")

		verifiable, exists := RefExists(plugintest.NewFakeCluster(store), testSecretsGVR, "default", "regcred")
		if verifiable || exists {
			t.Fatalf("got (verifiable=%v, exists=%v), want (false, false)", verifiable, exists)
		}
	})

	t.Run("cluster-scoped kind uses the empty namespace", func(t *testing.T) {
		store := k8s.NewStore(nil, "test", nil)
		store.CacheUpsert(NodesGVR, "", namedObj("node-1", "", "node-uid-1", "v1", "Node"))
		store.MarkSyncedForTest(NodesGVR, "")
		cl := plugintest.NewFakeCluster(store)

		if verifiable, exists := RefExists(cl, NodesGVR, "", "node-1"); !verifiable || !exists {
			t.Fatalf("present node: got (%v, %v), want (true, true)", verifiable, exists)
		}
		if verifiable, exists := RefExists(cl, NodesGVR, "", "node-2"); !verifiable || exists {
			t.Fatalf("absent node: got (%v, %v), want (true, false)", verifiable, exists)
		}
	})

	t.Run("nil cluster is unverifiable and does not panic", func(t *testing.T) {
		verifiable, exists := RefExists(nil, testSecretsGVR, "default", "regcred")
		if verifiable || exists {
			t.Fatalf("got (verifiable=%v, exists=%v), want (false, false)", verifiable, exists)
		}
	})

	t.Run("cluster with a nil store is unverifiable and does not panic", func(t *testing.T) {
		verifiable, exists := RefExists(plugintest.NewFakeCluster(nil), testSecretsGVR, "default", "regcred")
		if verifiable || exists {
			t.Fatalf("got (verifiable=%v, exists=%v), want (false, false)", verifiable, exists)
		}
	})

	t.Run("empty name is unverifiable", func(t *testing.T) {
		// An unset reference is not a dangling one: a pod with no
		// serviceAccountName must never be reported as missing ServiceAccount "".
		store := k8s.NewStore(nil, "test", nil)
		store.MarkSyncedForTest(testSecretsGVR, "default")

		verifiable, exists := RefExists(plugintest.NewFakeCluster(store), testSecretsGVR, "default", "")
		if verifiable || exists {
			t.Fatalf("got (verifiable=%v, exists=%v), want (false, false)", verifiable, exists)
		}
	})

	t.Run("static manifest store is covered by a non-empty bucket", func(t *testing.T) {
		// The pinned manifest pseudo-cluster runs no informer, so its coverage
		// comes from Store.HasSynced's non-empty rule. A manifest that defines
		// Secrets can still surface a reference to one it does not define.
		store := k8s.NewStore(nil, "manifests", nil)
		store.MarkStatic()
		store.CacheUpsert(testSecretsGVR, "default", secretObj("defined", "default"))
		cl := plugintest.NewFakeCluster(store)

		if verifiable, exists := RefExists(cl, testSecretsGVR, "default", "defined"); !verifiable || !exists {
			t.Fatalf("defined secret: got (%v, %v), want (true, true)", verifiable, exists)
		}
		if verifiable, exists := RefExists(cl, testSecretsGVR, "default", "undefined"); !verifiable || exists {
			t.Fatalf("undefined secret: got (%v, %v), want (true, false)", verifiable, exists)
		}
	})

	t.Run("static manifest store with an empty bucket stays silent", func(t *testing.T) {
		// A manifest containing no Secrets at all must say nothing about
		// Secrets — its pull secrets are provisioned outside the chart.
		store := k8s.NewStore(nil, "manifests", nil)
		store.MarkStatic()
		store.Subscribe(testSecretsGVR, "default")

		verifiable, exists := RefExists(plugintest.NewFakeCluster(store), testSecretsGVR, "default", "regcred")
		if verifiable || exists {
			t.Fatalf("got (verifiable=%v, exists=%v), want (false, false)", verifiable, exists)
		}
	})
}

// danglingSecretRefs is a miniature stand-in for the real missing-reference
// detector: the "emit iff verifiable && !exists" rule every caller of RefExists
// must apply. It lets the coverage property below be asserted end to end rather
// than only on RefExists' return values.
func danglingSecretRefs(cl plugin.Cluster, namespace string, refs []string) []string {
	var missing []string
	for _, ref := range refs {
		verifiable, exists := RefExists(cl, testSecretsGVR, namespace, ref)
		if verifiable && !exists {
			missing = append(missing, ref)
		}
	}
	return missing
}

// TestRefExistsProducesNoFindingsWhenTargetKindIsUnobservable is the property
// that keeps the whole reference detector honest, ported from radar's
// TestDetectMissingRefsRespectsCacheCoverage.
//
// The references below genuinely do not exist — and while the Secrets bucket is
// unsynced the detector must still report NOTHING. Missing-but-unverifiable and
// present-but-unverifiable are indistinguishable from inside the cache, so they
// must be treated identically. The moment coverage arrives the same references
// are reported, which is what proves the silence was coverage-driven and not a
// detector that simply never fires.
//
// Without this, a user who cannot list Secrets cluster-wide sees every Secret
// reference in the cluster reported as broken: a handful of correct rows buried
// under hundreds of fabricated ones.
func TestRefExistsProducesNoFindingsWhenTargetKindIsUnobservable(t *testing.T) {
	refs := []string{"regcred", "db-credentials", "tls-cert"}

	store := k8s.NewStore(nil, "test", nil)
	store.Subscribe(testSecretsGVR, "default") // informer started, initial list never completed
	cl := plugintest.NewFakeCluster(store)

	if got := danglingSecretRefs(cl, "default", refs); len(got) != 0 {
		t.Fatalf("unsynced Secrets bucket must yield zero findings, got %v", got)
	}

	// Same store, same (still absent) objects — only coverage changed.
	store.MarkSyncedForTest(testSecretsGVR, "default")
	got := danglingSecretRefs(cl, "default", refs)
	if len(got) != len(refs) {
		t.Fatalf("once synced all %d absent refs must be reported, got %v", len(refs), got)
	}
}
