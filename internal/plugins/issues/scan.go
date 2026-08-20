package issues

import (
	"fmt"

	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugins/workload"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// scanEntry describes one kind the queue watches.
//
// The three flags are INDEPENDENT and must stay that way:
//
//   - clusterScoped — the kind has no namespace, so its objects live in the ""
//     cache bucket and its rows carry an empty namespace.
//   - allNamespacesOnly — the kind is scanned only when the pane is in
//     All-Namespaces mode.
//   - subscribeOnly — the kind's informer is started but its objects are never
//     classified; it exists purely so lookups INTO its bucket can be trusted.
//
// PersistentVolumeClaims are the reason the flags cannot be collapsed into one
// bool: they are namespaced (clusterScoped: false — their rows carry a real
// namespace, which both the NAMESPACE column and the <kind>.<ns>.<name> row name
// depend on) yet they are read from the "" bucket, because they are scanned only
// in All-Namespaces mode and in that mode the informer watches every namespace
// into the "" bucket. Conflating the two would blank the PVC row's namespace and
// break its row name — and with it drill-down resolution.
type scanEntry struct {
	gvr schema.GroupVersionResource
	// kind is the literal Kind string, stamped onto rows instead of
	// obj.GetKind(). A store-cached object is not guaranteed to carry a
	// non-empty kind, and an empty one would silently corrupt the row name.
	kind              string
	clusterScoped     bool
	allNamespacesOnly bool
	// stripPayload marks a subscribe-only kind whose objects are watched for their
	// NAMES and KEYS alone, so the informer blanks their payload values before the
	// store caches them (k8s.Store.SubscribeStripped). It is meaningful only
	// alongside subscribeOnly: a kind whose rows or messages are read must keep
	// its whole object.
	//
	// ConfigMaps and Secrets carry it because they are the only reference targets
	// with a payload, and in All-Namespaces mode the queue watches every one in
	// the cluster — `helm.sh/release.v1` Secrets included, which run 100 KB to
	// 1 MB per release revision and would sit in RSS for the rest of the session
	// (unsubscribeGuarded refuses teardown while a ClusterPopulating pane is open,
	// so only ctrl+r or exit reclaims them). What the detector actually asks of
	// them is "does this object exist" and "does it have this key", and both
	// survive the strip.
	stripPayload bool
	// subscribeOnly marks a kind that is watched but never scanned for findings.
	// Adding a kind to the table does NOT on its own subscribe it: collect
	// resolves the classifier first and skips a kind it cannot classify, so that
	// it buys no session-long watch. ConfigMaps, Secrets and ServiceAccounts
	// implement no health interface and would therefore never be watched at all —
	// and workload.RefExists reads an unwatched bucket as "cannot verify" and stays
	// silent, so without this flag every dangling-reference finding disappears.
	// The flag is honoured BEFORE classifier resolution for exactly that reason.
	//
	// The other way a reference target goes unwatched is allNamespacesOnly, whose
	// `continue` also precedes Subscribe: that is why PersistentVolumeClaims need
	// a subscribe-only entry of their own on top of their scanned one, or a
	// namespaced pane verifies no claimName at all.
	subscribeOnly bool
}

// bucket returns the (gvr, namespace) cache bucket to read for a pane sitting in
// paneNS. k8s.Store.List reads only the exact bucket it is given, so this choice
// — not any later filtering — is what scopes the queue.
//
// Only clusterScoped decides the bucket. allNamespacesOnly decides *whether* the
// kind is scanned (ObjectsFor skips it unless the pane is in All-Namespaces mode)
// and must not influence the bucket, or a namespaced all-namespaces-only kind
// like PersistentVolumeClaim would lose the namespace on its rows. The two flags
// agree on every entry in today's table but one, and that is an accident of the
// current entries rather than a rule: nodes set both, the scanned PVC entry sets
// only allNamespacesOnly (which is precisely the entry a collapse of the two would
// break), and a future cluster-scoped kind scanned in every mode
// (PersistentVolumes, say) would set only clusterScoped.
func (e scanEntry) bucket(paneNS string) string {
	if e.clusterScoped {
		return ""
	}
	return paneNS
}

// scanned lists the kinds the queue covers. Adding a kind here is only half the
// job: its plugin must also implement the health pair (plugin.HealthReporter and
// plugin.HealthReasoner together) or plugin.Detector, or the scan skips it — and
// skips it BEFORE subscribing (see collect). A kind that is only a lookup target
// must therefore be marked subscribeOnly rather than merely listed.
//
// ReplicaSets are deliberately absent: a failing ReplicaSet is already
// represented twice over, by its own pods and by its Deployment.
//
// Nodes and PVCs are All-Namespaces-only as ROW sources because a namespaced
// pane is a question about one namespace, and neither kind answers it: nodes are
// cluster-scoped entirely, and per-namespace PVC noise would follow the pane
// around. That says nothing about watching them: a PVC is also a reference
// target, and being unwatched is not the same as producing no rows, which is why
// PVCs carry a second, subscribe-only entry below.
//
// Services are a normal entry despite having no health pair: the scan accepts a
// kind with EITHER the health pair or a Detector, and the services plugin's
// no-endpoints check is a Detector precisely because nothing in a Service's own
// object says whether anything is behind it. They are listed AFTER the two
// workload kinds their scale-to-zero check reads, so those buckets are already
// subscribed by the time it runs — a pure ordering nicety, since Subscribe is
// idempotent and the first scan after opening the view finds nothing anyway.
//
// The subscribe-only kinds are the missing-reference detector's targets.
// PersistentVolumeClaims are listed TWICE, and the second entry is not
// redundant: the scanned PVC entry is allNamespacesOnly, and collect skips such
// an entry — Subscribe included — in a namespaced pane, so without a plain
// subscribe-only entry the PVC bucket is watched at neither `@<ns>` nor `@""`
// there. workload.RefExists reads an unwatched bucket as "cannot verify" and
// stays silent, so every claimName in the pane became unverifiable and the whole
// MissingPVC family silently disappeared from the queue — in a namespaced pane,
// which is the common startup state (defaultNs comes from the kubeconfig
// context). Subscribe is idempotent, so in All-Namespaces mode the two entries
// collapse to one watch; and unlike nodes this is a namespace-scoped watch, not
// a cluster-wide one, so a namespace-scoped user can afford it.
//
// Every GVR here is the `workload` package's exported var, never a fresh literal.
// That is not tidiness: the subscribe-only entries exist purely so
// workload.RefExists can read the buckets workload.MissingRefs looks references up
// in, and a bucket is keyed by its GVR — so a table that spelled its own literal
// would silently watch a bucket nobody reads, with no error anywhere and the whole
// dangling-reference family missing from the queue.
var scanned = []scanEntry{
	{gvr: workload.PodsGVR, kind: "Pod"},
	{gvr: workload.DeploymentsGVR, kind: "Deployment"},
	{gvr: workload.StatefulSetsGVR, kind: "StatefulSet"},
	{gvr: workload.DaemonSetsGVR, kind: "DaemonSet"},
	{gvr: workload.ServicesGVR, kind: "Service"},
	{gvr: workload.NodesGVR, kind: "Node", clusterScoped: true, allNamespacesOnly: true},
	{gvr: workload.PVCsGVR, kind: "PersistentVolumeClaim", allNamespacesOnly: true},
	{gvr: workload.PVCsGVR, kind: "PersistentVolumeClaim", subscribeOnly: true},
	{gvr: workload.ConfigMapsGVR, kind: "ConfigMap", subscribeOnly: true, stripPayload: true},
	{gvr: workload.SecretsGVR, kind: "Secret", subscribeOnly: true, stripPayload: true},
	{gvr: workload.ServiceAccountsGVR, kind: "ServiceAccount", subscribeOnly: true},
}

// ObjectsFor implements plugin.ClusterPopulating: it scans the pane's cluster
// store for everything the owning kinds call unhealthy and returns one synthetic
// row per (subject, category, fingerprint) group — findings folded onto the
// workload that owns them, with the fan-out in COUNT rather than one row per
// affected pod.
//
// The scan is an in-memory pass over already-cached informer buckets and makes
// zero API calls, which is why the app can afford to re-run it on every
// ResourceUpdatedMsg rather than tracking which GVRs matter. It is not free,
// though: each kind's RowHealth (and, for an unhealthy object, HealthReason) is a
// real classification — the pods path alone deep-copies and reflection-decodes the
// pod status per call — so "no API calls" is the claim, not "no CPU".
//
// Subscribe is called per kind so the informers exist at all, and the rows it
// returns ARE the bucket contents (Store.Subscribe ends in List on every path), so
// the scan iterates that return value rather than calling List again. The first
// scan after opening the view returns few or no rows (the caches are still
// syncing) and the view fills in on the update messages that follow. Those
// subscriptions intentionally outlive the pane — see the CLAUDE.md note on the
// accepted `_ktui` subscription leak (and its user-facing half in the README's
// Issues bullet). In the other direction they are protected only at aku's
// pane-driven teardown paths: unsubscribeGuarded (internal/app/commands.go) is the
// single choke point both unsubscribeIfUnused and unsubscribeOnStoreIfUnused reach,
// and it tears nothing down on any store while any plugin.ClusterPopulating pane is
// open, because neither caller can tell which GVRs this scan needs and
// Store.Unsubscribe would drop a whole kind's cache. Wholesale teardown is NOT
// covered — `ctrl+r` (UnsubscribeAll) and a cluster torn down by SyncRefs still
// drop these buckets, and the scan simply repopulates them on its next pass.
//
// nil and empty are DIFFERENT answers here, and refreshClusterPopulatingSplits
// (internal/app/app.go) depends on the distinction: nil means "could not scan" — a
// nil cluster or a cluster with no store, i.e. a degraded connection — and leaves
// an already-populated pane alone, while a non-nil empty slice means "scanned, and
// nothing is broken" and clears the pane. So every successful scan returns non-nil
// even when it finds nothing.
//
// The pipeline is collect (collect.go) → group (group.go) → dedupe (dedupe.go) →
// row-build, and each stage is a pure function over the previous one's output.
// Nothing is sorted here beyond the deterministic (name, id) order group already
// imposes: ui.ResourceList.SetObjects re-sorts every row set unconditionally
// through sortObjects — severity via SortValue, then an unconditional GetName()
// tiebreak — so any order chosen here would simply be discarded.
func (p *Plugin) ObjectsFor(cl plugin.Cluster, namespace string) []*unstructured.Unstructured {
	items := collect(cl, namespace)
	if items == nil {
		return nil
	}

	folded := dedupe(group(items))
	rows := make([]*unstructured.Unstructured, 0, len(folded))
	for _, g := range folded {
		rows = append(rows, newRow(g))
	}
	return rows
}

// newRow builds the self-contained synthetic row for one folded group.
//
// Everything displayed describes the SUBJECT — the owner-collapsed object the
// group is a statement about — while `_members` carries the resources the finding
// was actually detected on, so drill-down can still reach every one of them.
//
// g.subject is a pointer INTO the informer cache (Store.Subscribe/List hand out
// the cached pointers), so `_source` aliases the same map every other reader of
// that bucket sees. It is a stable snapshot rather than a racing alias —
// Store.CacheUpsert DeepCopies on the way in and REPLACES the map entry on update
// rather than mutating the object in place — but it is still shared, so it is
// strictly read-only here. plugin.MarshalYAML DeepCopies before stripping
// managedFields, which is what makes the YAML path safe; anything new that touches
// `_source` must copy first.
//
// The subject's kind and GVR come from the scan table or the discovery index
// (resolved in collect), never off the object: a store-cached object is not
// guaranteed to carry a kind, and an empty one would corrupt the row name rather
// than merely blank a cell.
func newRow(g grouped) *unstructured.Unstructured {
	meta := map[string]any{"name": g.name}
	if ns := g.subject.GetNamespace(); ns != "" {
		meta["namespace"] = ns
	}
	// Carried over so the AGE column — and the SortValue("AGE") fall-through to
	// the built-in creationTimestamp handler — work on a synthetic row. Copied
	// only when the source actually has one, so a source without a timestamp
	// renders "?" rather than the epoch. It is the SUBJECT's age, which is also
	// the stable one: members come and go under a workload that never recovered.
	if ts, found, _ := unstructured.NestedString(g.subject.Object, "metadata", "creationTimestamp"); found && ts != "" {
		meta["creationTimestamp"] = ts
	}

	return &unstructured.Unstructured{Object: map[string]any{
		"metadata":  meta,
		"_severity": severityOf(g.severity),
		"_category": string(g.category),
		"_kind":     g.subjectKind,
		"_resource": g.subject.GetName(),
		"_reason":   g.reason,
		"_message":  g.message,
		"_gvr":      encodeGVR(g.subjectGVR),
		// Derived from the member list rather than stored on the group, so the
		// cell and the list it summarises cannot drift.
		"_count":   int64(g.count()),
		"_members": memberList(g.members),
		"_source":  g.subject.Object,
	}}
}

// memberList encodes a group's members for the row.
//
// References, not objects: the members can number in the hundreds and are already
// in the store, so a row that embedded them would multiply the queue's memory by
// the fan-out and hand every consumer a snapshot several informer ticks stale.
// The list is UNCAPPED — drill-down must reach every member, so truncation belongs
// in Describe's printed list and nowhere else — and keeps the (namespace, name,
// kind) order the fold established.
func memberList(members []memberRef) []any {
	out := make([]any, 0, len(members))
	for _, m := range members {
		out = append(out, map[string]any{
			"gvr":       encodeGVR(m.gvr),
			"namespace": m.namespace,
			"name":      m.name,
		})
	}
	return out
}

// encodeGVR renders a GVR as "group/version/resource", the encoding handleGotoGVR
// (internal/app/commands.go) splits on "/" and parseGVR (plugin.go) decodes.
// Deliberately not GroupVersionResource.String(), which formats as
// "v1, Resource=pods" and does not round-trip.
func encodeGVR(gvr schema.GroupVersionResource) string {
	return fmt.Sprintf("%s/%s/%s", gvr.Group, gvr.Version, gvr.Resource)
}

// severityOf maps a plugin.Health to the row's `_severity` string, returning ""
// for anything outside the queue's Error/Warning floor — including Healthy and any
// level a future aku might add. Returning "" (and dropping the row) rather than
// guessing keeps the queue to findings it can actually label.
func severityOf(h plugin.Health) string {
	switch h {
	case plugin.Error:
		return severityError
	case plugin.Warning:
		return severityWarning
	default:
		return ""
	}
}
