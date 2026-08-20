package workload

import (
	"github.com/aohoyd/aku/internal/plugin"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// RefExists answers "does the object this reference points at exist?" as a
// TRI-state, split across two booleans: (verifiable, exists).
//
//	(true,  true)  — the target kind is covered and the object is there.
//	(true,  false) — the target kind is covered and the object is genuinely
//	                 absent. This is the ONLY answer a caller may report as a
//	                 dangling reference.
//	(false, false) — the target kind is not observable from this cache, so the
//	                 question cannot be answered at all. Callers must stay
//	                 silent; exists is meaningless here and is always false.
//
// A two-valued answer is unsafe, and not marginally so. Collapsing the tri-state
// onto a bool forces "I cannot see this kind" to be spelled the same way as
// "this reference is broken", because an unobservable kind reads as an empty
// cache and an empty cache satisfies no reference. The failure is not a rare
// edge: a user without permission to list Secrets cluster-wide has a Secrets
// bucket that stays empty for the whole session, so EVERY Secret reference in
// EVERY workload is reported as dangling — nine correct rows buried under
// hundreds of fabricated ones, in the one view whose entire value is that its
// rows are real. The unverifiable state is what makes a missing-reference
// detector safe to ship to a cluster you do not fully own; silence about a kind
// you cannot see is the correct answer, not a degraded one.
//
// An empty name is unverifiable rather than missing: an unset reference (a pod
// with no serviceAccountName, an optional volume with no claim) is not a
// dangling one, and reporting it as such would flag half the cluster.
//
// The coverage gate and the lookup are deliberately ASYMMETRIC about the
// all-namespaces bucket, and both halves of that come from k8s.Store:
//
//   - The lookup is Store.Get, which already consults the (gvr, namespace)
//     bucket and then falls back to the (gvr, "") one, keying on
//     namespace+name in both. RefExists must NOT re-implement that fallback,
//     and must never use Store.List: a per-reference List materialises the
//     whole bucket, which on every informer tick is an O(refs × bucket)
//     allocation storm.
//   - The gate accepts EITHER bucket, because Get may answer from either.
//     Store.HasSynced itself is bucket-exact with no fallback, since sync is a
//     property of a bucket while existence is a property of an object.
//
// RefExists deliberately does not Subscribe anything. Starting an informer from
// a read path would make the gate meaningless on the first call — the freshly
// created bucket is empty and unsynced, so the very reference that triggered
// the subscribe would be answered against a cache that has listed nothing.
// Subscribing the referenced kinds is the scan's job.
func RefExists(cl plugin.Cluster, gvr schema.GroupVersionResource, namespace, name string) (verifiable, exists bool) {
	if name == "" {
		return false, false
	}
	store := plugin.StoreOf(cl)
	if store == nil {
		return false, false
	}
	if !store.HasSynced(gvr, namespace) && !store.HasSynced(gvr, "") {
		return false, false
	}
	return true, store.Get(gvr, namespace, name) != nil
}
