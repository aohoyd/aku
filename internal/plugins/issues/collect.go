package issues

import (
	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugins/workload"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// collected is one finding about one object, already tagged with the subject the
// fold will group it under. It is the only thing the grouping stage consumes, so
// everything a row needs about *where* a problem lives is fixed here and nothing
// downstream re-reads the store to answer that question.
//
// member and subject are frequently the same pointer — a standalone pod, a
// Deployment-level finding — and that is not a special case: it is what "this
// object owns its own problem" looks like, and the COUNT of a group is defined
// as the members that are NOT the subject.
type collected struct {
	// finding is what is wrong. Its Category is never empty by the time it lands
	// here (see collect).
	finding plugin.Finding
	// member is the object the finding was detected ON — the pod, not the
	// Deployment. Drill-down must reach it, so the fold keeps every member even
	// though it displays only the subject.
	member    *unstructured.Unstructured
	memberGVR schema.GroupVersionResource
	// subject is the owner-collapsed object the finding is ATTRIBUTED to, and the
	// thing identity hashes over. One dangling imagePullSecret on a 20-replica
	// Deployment is 20 members and one subject, hence one row.
	subject    *unstructured.Unstructured
	subjectGVR schema.GroupVersionResource
	// subjectKind is the literal Kind string for the subject, resolved from the
	// scan table or the discovery index rather than obj.GetKind() — a store-cached
	// object is not guaranteed to carry a kind, and the row name (the entire
	// drill-down contract) is built from this.
	subjectKind string
}

// findTopOwner is a test seam for the owner walk, mirroring app.go's
// executeCommandFn. Production always uses workload.FindTopOwner; tests wrap it
// to count calls, which is the only way to observe the memoisation (the walk's
// real cost — a Subscribe and a store read per hop, on every informer tick — is
// invisible in the returned data, since a memo miss and a memo hit produce the
// same subject).
var findTopOwner = workload.FindTopOwner

// collect runs the detection half of the pipeline: it walks every scanned kind
// in the pane's buckets and returns one entry per finding, each already tagged
// with its owner-collapsed subject. Grouping, dedupe and row-building all read
// this and nothing else.
//
// Two finding sources APPEND rather than compete, and the order is part of the
// contract:
//
//  1. the health synthesis — one Finding from RowHealth/HealthReason/
//     HealthCategory when the kind calls the object non-Healthy;
//  2. every Finding the kind's optional Detector returns.
//
// A Detector does NOT replace RowHealth. Getting this backwards deletes every
// crashloop/ImagePullBackOff/OOM row the moment a kind gains Detect, and breaks
// the dedupe pass that needs one pod to emit both a health finding and a
// reference finding.
//
// A kind qualifies for scanning if it has the health pair OR a Detector: pods
// have both, services has only the latter (nothing in a Service's own object says
// whether anything is behind it), and a plugin with neither can contribute nothing
// and is skipped before its informer is started.
//
// nil means "could not scan" — a nil cluster or a cluster with no store — and is
// propagated by ObjectsFor as the "leave the pane alone" signal. A successful
// scan that finds nothing returns an empty, non-nil slice.
func collect(cl plugin.Cluster, namespace string) []collected {
	store := plugin.StoreOf(cl)
	if store == nil {
		return nil
	}

	// Detectors see a cluster decorated with a scan-scoped bucket cache, so a
	// whole-namespace question is asked of the store ONCE per (kind, namespace)
	// for the whole scan instead of once per object. Without it the services
	// detector re-Lists and re-partitions the entire pods bucket per cached
	// Service — O(services × pods) pointer copies on the update goroutine, on
	// every informer tick. The cache is built here, and only here, because this
	// function is the only thing that knows where one scan begins and ends;
	// keeping one across scans would freeze the queue on the first tick's data.
	cl = plugin.WithScanCache(cl, &plugin.ScanCache{})

	out := []collected{}
	owners := &subjectResolver{cl: cl, cache: map[string]subjectRef{}}

	for _, entry := range scanned {
		if entry.allNamespacesOnly && namespace != "" {
			continue
		}

		// Subscribe-only kinds are handled BEFORE classifier resolution, and that
		// ordering is the whole point of the flag: the resolution below `continue`s
		// for a kind aku cannot classify, and ConfigMaps/Secrets/ServiceAccounts
		// implement no health interface, so placing this after it would leave them
		// permanently unwatched — and an unwatched bucket makes every reference
		// into it unverifiable, silencing the missing-ref detector entirely.
		if entry.subscribeOnly {
			// stripPayload kinds are watched for names and keys only, so their
			// informer blanks the values before the cache sees them — the queue
			// otherwise holds every Secret in the cluster, helm release blobs and
			// all, for the rest of the session. A pane that opens on the same
			// bucket later re-subscribes it whole; SubscribeStripped never
			// downgrades an existing full subscription (see k8s.Store.subscribe).
			if entry.stripPayload {
				store.SubscribeStripped(entry.gvr, entry.bucket(namespace))
			} else {
				store.Subscribe(entry.gvr, entry.bucket(namespace))
			}
			continue
		}

		src, ok := plugin.ByGVR(entry.gvr)
		if !ok {
			continue
		}
		// Both halves of the health pair are required together: a RowHealth
		// without a HealthReason would fill the REASON column with blanks.
		reporter, hasReporter := src.(plugin.HealthReporter)
		reasoner, hasReasoner := src.(plugin.HealthReasoner)
		hasHealth := hasReporter && hasReasoner
		detector, hasDetector := src.(plugin.Detector)
		if !hasHealth && !hasDetector {
			continue
		}
		// Optional third companion. Its absence costs a classification, not the
		// finding: an unclassified problem is still a problem.
		categorizer, _ := src.(plugin.HealthCategorizer)

		// Subscribe both starts the informer and returns the bucket's current
		// contents, so this is one lock acquisition and one materialised slice per
		// kind — calling List afterwards would do the identical work twice.
		bucket := entry.bucket(namespace)
		for _, obj := range store.Subscribe(entry.gvr, bucket) {
			// The single deliberate divergence from RowHealth in this package: a
			// pod being deleted reports the phase "Terminating", which
			// plugin.IsFailedPhase counts as failed, so the pods plugin calls it
			// Error. Honouring that verbatim would make the queue loudest exactly
			// when nothing is wrong — every rolling update and every scale-down
			// would flood it with rows for pods that are shutting down on
			// purpose. Only pods are checked because only the pods plugin
			// consults deletionTimestamp at all. It precedes Detect as well as the
			// health synthesis: a pod on its way out is not worth a reference
			// check either.
			if entry.gvr == workload.PodsGVR && obj.GetDeletionTimestamp() != nil {
				continue
			}

			var findings []plugin.Finding
			if hasHealth {
				// Message stays empty here on purpose: REASON already carries the
				// whole signal on this path, and MESSAGE exists for detector
				// findings that must name the object that is missing.
				f := plugin.Finding{
					Severity: reporter.RowHealth(obj),
					Reason:   reasoner.HealthReason(obj),
				}
				if f.Valid() {
					f.Category = healthCategory(categorizer, obj)
					findings = append(findings, f)
				}
			}
			if hasDetector {
				for _, f := range detector.Detect(cl, obj) {
					// Healthy is Health's zero value, so a detector that computes
					// severity in a switch emits one from any branch it forgot.
					if !f.Valid() {
						continue
					}
					// An empty Category is recoverable and a dropped finding is
					// not, so classify it Unknown rather than lose a real problem
					// over a classification gap.
					if f.Category == "" {
						f.Category = plugin.CategoryUnknown
					}
					findings = append(findings, f)
				}
			}
			if len(findings) == 0 {
				continue
			}

			// Resolved once per member, after the findings are known: an object
			// with no findings must not pay for an owner walk.
			subject := owners.resolve(entry, obj)
			for _, f := range findings {
				out = append(out, collected{
					finding:     f,
					member:      obj,
					memberGVR:   entry.gvr,
					subject:     subject.obj,
					subjectGVR:  subject.gvr,
					subjectKind: subject.kind,
				})
			}
		}
	}
	return out
}

// healthCategory classifies a non-Healthy object through the kind's own
// HealthCategorizer, falling back to CategoryUnknown.
//
// Classification deliberately lives with the kind (CLAUDE.md's standing
// invariant): this package must never grow a (kind, reason) → Category map,
// which would have to be hand-synced against six plugins' status derivations and
// would silently rot the moment one of them changed a string.
func healthCategory(c plugin.HealthCategorizer, obj *unstructured.Unstructured) plugin.Category {
	if c == nil {
		return plugin.CategoryUnknown
	}
	if cat := c.HealthCategory(obj); cat != "" {
		return cat
	}
	return plugin.CategoryUnknown
}

// subjectRef is a resolved subject: the object, its GVR and its Kind.
type subjectRef struct {
	obj  *unstructured.Unstructured
	gvr  schema.GroupVersionResource
	kind string
}

// subjectResolver memoises the owner walk for the duration of one scan, keyed on
// the member's DIRECT owner rather than on the member.
//
// The key is the whole point. workload.FindTopOwner subscribes a bucket and
// reads the store on every hop, and the scan re-runs on every informer tick, so
// the walk is the expensive part of a scan. Keying on the member would be
// write-only: collect visits each member exactly once, so nothing would ever
// read the entry back and fifty crashlooping pods of one Deployment would cost
// fifty multi-hop walks. Keying on the direct owner collapses them to one —
// every replica of a workload shares an ownerReference, and the walk from that
// owner upward is identical for all of them, so one member's answer IS the
// others'.
//
// RESIDUAL COST, deliberately not fixed here (it belongs to a decision about
// k8s.Store, not to this package): FindTopOwner still calls Store.Subscribe once
// per hop, and Subscribe on an already-subscribed bucket still executes its
// `return s.List(gvr, namespace)`, materialising the entire bucket. So a scan
// still allocates O(distinct owners × hops × bucket) per informer tick. Fixing
// the key removes ~98% of those in the fan-out case; making Subscribe skip the
// List, or making the walk subscribe once per (gvr, ns) per scan, is a change on
// a hot path shared with every other view and is out of scope.
type subjectResolver struct {
	cl plugin.Cluster
	// cache maps an owner key to the resolved subject. A zero-value entry (nil
	// obj) is a NEGATIVE result — "the walk from this owner resolves nothing" —
	// and must be answered with the asking member itself, never with whatever
	// member happened to populate the slot first.
	cache map[string]subjectRef
}

// resolve returns the subject for one member: its top owner if one resolves,
// else the member itself.
func (r *subjectResolver) resolve(entry scanEntry, obj *unstructured.Unstructured) subjectRef {
	// The fallback, and the common case: the object owns its own problem. Its
	// kind comes from the static scan table, never obj.GetKind().
	self := subjectRef{obj: obj, gvr: entry.gvr, kind: entry.kind}

	key := ownerKey(entry.gvr, obj)
	resolved, cached := r.cache[key]
	if !cached {
		if ownerPlugin, owner := findTopOwner(r.cl, obj); ownerPlugin != nil && owner != nil {
			// A subject whose kind cannot be named would produce a corrupt row
			// name, and the row name is the entire drill-down contract — so an
			// unnameable owner degrades to the member rather than anchoring on a
			// blank.
			if kind := subjectKind(r.cl, ownerPlugin.GVR(), owner); kind != "" {
				resolved = subjectRef{obj: owner, gvr: ownerPlugin.GVR(), kind: kind}
			}
		}
		r.cache[key] = resolved
	}
	if resolved.obj == nil {
		return self
	}
	return resolved
}

// ownerKey is the memo key: the identity of the member's controlling
// ownerReference, so siblings share a slot, or the member's own identity when it
// has no owner (an ownerless member is its own subject and must never share one).
//
// The ownerReference is read through workload.ControllerRef — the same picker
// the walk itself follows (controller: true preferred, else first) — rather than
// re-reading metadata.ownerReferences here, per CLAUDE.md's nav-stack invariant.
// A second copy of that selection could drift from the walk's and key siblings
// on an owner they are not actually resolved through.
//
// An ownerReference is not guaranteed to carry a uid, so the fallback is a
// composite scoped to the member's namespace. It must never be blank: a blank
// key would collapse every uid-less-owner member in the scan onto one subject.
func ownerKey(gvr schema.GroupVersionResource, obj *unstructured.Unstructured) string {
	ref, ok := workload.ControllerRef(obj)
	if !ok {
		return "self/" + memberKey(gvr, obj)
	}
	// Namespace-scoped even for the uid form: an ownerReference is resolved
	// within the child's namespace, so two same-uid refs seen from different
	// namespaces are not guaranteed to walk to the same subject.
	if ref.UID != "" {
		return "owner/" + obj.GetNamespace() + "/" + ref.UID
	}
	return "owner/" + obj.GetNamespace() + "/" + ref.APIVersion + "/" + ref.Kind + "/" + ref.Name
}

// memberKey identifies a member: its uid, or its gvr/namespace/name when it has
// none. The fallback matters — fixtures and hand-built objects routinely lack a
// uid, and keying them all on "" would collapse every uid-less member in the
// scan onto one subject.
func memberKey(gvr schema.GroupVersionResource, obj *unstructured.Unstructured) string {
	if uid := string(obj.GetUID()); uid != "" {
		return uid
	}
	return gvr.String() + "/" + obj.GetNamespace() + "/" + obj.GetName()
}

// subjectKind names an owner's Kind, preferring the cluster's discovery index
// over the object itself: FindTopOwner only follows hops it resolved THROUGH
// discovery, so the index is guaranteed to know the GVR, while a store-cached
// object may carry no kind at all.
func subjectKind(cl plugin.Cluster, gvr schema.GroupVersionResource, obj *unstructured.Unstructured) string {
	if disc := plugin.DiscoveryOf(cl); disc != nil {
		if kind, ok := disc.KindForGVR(gvr); ok && kind != "" {
			return kind
		}
	}
	return obj.GetKind()
}
