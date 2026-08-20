// Package issues implements the issues synthetic resource: a cluster-wide triage
// queue listing every resource aku already considers unhealthy, folded onto the
// workload that owns it.
//
// The package contains NO detection logic of its own, and must never grow any.
// Every classification it displays is produced by the *owning* kind's
// plugin.HealthReporter.RowHealth (how bad), plugin.HealthReasoner.HealthReason
// (why), plugin.HealthCategorizer.HealthCategory (which family) and the optional
// plugin.Detector, all of which live beside that kind's other rendering code. The
// scan (ObjectsFor) walks a fixed table of GVRs, resolves each one's plugin
// through plugin.ByGVR, and copies the answers onto self-contained synthetic rows
// — so adding a kind to the queue means implementing methods on that kind's
// plugin, not editing a detector here.
//
// What the package DOES own is the layer above detection: collect (collect.go)
// attributes each finding to an owner-collapsed subject, group (group.go) folds
// findings sharing a (subject, category, fingerprint) into one row with the
// fan-out in COUNT, and dedupe (dedupe.go) collapses two views of one incident
// into the row that explains it.
//
// This is a deliberate, load-bearing choice. The feature is ported in spirit
// from radar's "Current Issues" view, which composes four detector channels into
// ~55 categories across some 33k lines of detection plus classification/grouping
// code (~20k of detectors and a ~13k classify/group/dedupe layer). aku already
// computes the same signal to tint its table rows, so the queue is an
// aggregation of what exists rather than a second, inevitably-diverging opinion
// about what "broken" means.
//
// Rows are synthetic: the display fields are `_`-prefixed (mirroring the
// containers plugin's embedded-source convention) and `_source` carries the full
// live object so Enter, YAML and Describe can act on the real resource.
package issues

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/render"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Compile-time interface assertions, the discovery mechanism for every optional
// plugin interface in aku (type assertion, never registration).
var (
	_ plugin.ResourcePlugin    = (*Plugin)(nil)
	_ plugin.HealthReporter    = (*Plugin)(nil)
	_ plugin.Sortable          = (*Plugin)(nil)
	_ plugin.DefaultSorter     = (*Plugin)(nil)
	_ plugin.ClusterPopulating = (*Plugin)(nil) // ObjectsFor, in scan.go
	_ plugin.DrillDowner       = (*Plugin)(nil)
	_ plugin.EventSubject      = (*Plugin)(nil)
)

var syntheticGVR = schema.GroupVersionResource{
	Group: "_ktui", Version: "v1", Resource: "issues",
}

// Plugin displays every unhealthy resource in the cluster as one flat queue.
//
// It holds no state whatsoever: a single instance is registered once and serves
// every pane in every cluster, so any per-pane field would be written by
// whichever pane refreshed last. The cluster and namespace a scan targets are
// therefore passed per call (plugin.ClusterPopulating), never stored.
type Plugin struct {
	plugin.Base
}

// New creates a new issues plugin. It takes no arguments by design — see the
// statelessness note on Plugin.
func New() *Plugin {
	return &Plugin{}
}

func (p *Plugin) Name() string                     { return "issues" }
func (p *Plugin) ShortName() string                { return "is" }
func (p *Plugin) GVR() schema.GroupVersionResource { return syntheticGVR }

// IsClusterScoped reports false: the queue follows the pane's namespace, and
// being namespaced is what makes effectiveColumns prepend NAMESPACE in
// All-Namespaces mode. Cluster-scoped rows (nodes) simply carry an empty
// namespace, exactly as they do in any other all-namespaces table.
func (p *Plugin) IsClusterScoped() bool { return false }

// Columns declares the queue's table columns.
//
// KIND, NAME, REASON and MESSAGE are all Flex — content-sized, the way
// api-resources sizes its KIND column — because a fixed width here truncates
// without an ellipsis (table.renderRow renders each cell with
// Width(w).MaxWidth(w), a hard cut), and the values this view exists to show are
// exactly the long ones: KIND holds "PersistentVolumeClaim" (21), REASON holds
// strings like "MinimumReplicasUnavailable" and "Init:CreateContainerConfigError"
// (31), and MESSAGE holds a whole sentence naming a missing object. Flex costs
// nothing on a queue of short values — it sizes to the widest cell actually
// present, so a pods-only queue keeps KIND at header width, and a queue with no
// detector findings keeps MESSAGE at its own.
//
// Four Flex columns is more than any other plugin declares, which is affordable
// only because pluginColumnsToTableColumns sizes Flex as widest-cell+3 and cannot
// produce a non-positive width; events already ships a Flex MESSAGE of its own.
//
// SEVERITY is 10, not 9, and COUNT is 7, not 6: pluginColumnsToTableColumns
// (internal/ui/resourcelist.go) bakes the sort indicator INTO the title without
// widening a fixed-width column, so a sorted header is "SEVERITY ▲" (10 cells) or
// "COUNT ▲" (7) and one cell less would hard-cut the arrow off. DefaultSort is
// SEVERITY, so that is the state the queue opens in every single time, and COUNT
// is sortable by hand. AGE needs no such slack: "AGE ▲" is 5 and its width is 6.
func (p *Plugin) Columns() []plugin.Column {
	return []plugin.Column{
		{Title: "SEVERITY", Width: 10},
		{Title: "KIND", Flex: true},
		{Title: "NAME", Flex: true},
		{Title: "COUNT", Width: 7},
		{Title: "REASON", Flex: true},
		{Title: "MESSAGE", Flex: true},
		{Title: "AGE", Width: 6},
	}
}

// Row renders a synthetic issue row. The NAME cell shows the bare resource name
// (`_resource`) of the row's SUBJECT, not the object's composite
// `<lowercased-kind>.<ns>.<name>.<category>[.<fp8>]` row name, which exists only
// to give drill-down resolution a stable identity to match on.
//
// COUNT is the fan-out: how many OTHER resources this one row stands for. AGE is
// the *subject's* age, taken from the creationTimestamp the scan copies onto the
// row — not the age of the issue. A snapshot of the store cannot honestly report
// how long a resource has been broken without per-kind condition parsing.
func (p *Plugin) Row(obj *unstructured.Unstructured) []string {
	return []string{
		severity(obj),
		field(obj, "_kind"),
		field(obj, "_resource"),
		countCell(obj),
		field(obj, "_reason"),
		field(obj, "_message"),
		render.FormatAge(obj),
	}
}

// countCell renders `_count`, blanking a zero.
//
// An unfolded row — a standalone pod, a workload reported degraded on its own — is
// the common case, and a column of "0"s would drown out the handful of rows whose
// fan-out is the point of the column existing. A malformed or missing `_count`
// blanks the same way, for the same reason every string accessor here degrades to
// an empty cell: Row runs on every repaint, including on rows that did not come
// from ObjectsFor.
func countCell(obj *unstructured.Unstructured) string {
	n, found, err := unstructured.NestedInt64(obj.Object, "_count")
	if err != nil || !found || n == 0 {
		return ""
	}
	return strconv.FormatInt(n, 10)
}

// RowHealth implements plugin.HealthReporter, tinting each row by the severity the
// owning kind produced. On a folded row that is the group's representative
// severity, which is the MAXIMUM over its members by construction
// (betterRepresentative orders by severity first) and may have been promoted higher
// still by the dedupe pass — so a row never renders calmer than the worst thing
// underneath it. Reading `_severity` is all it takes: the fold already resolved
// that question, and re-deriving it here would be a second opinion that could
// disagree with the ID's.
//
// Anything other than the two severities the scan emits — including a missing
// `_severity` — is Healthy, so a malformed row renders untinted rather than
// misleadingly red.
func (p *Plugin) RowHealth(obj *unstructured.Unstructured) plugin.Health {
	switch severity(obj) {
	case severityError:
		return plugin.Error
	case severityWarning:
		return plugin.Warning
	default:
		return plugin.Healthy
	}
}

// DefaultSort implements plugin.DefaultSorter: severity ascending, which with
// the SortValue encoding below puts Errors above Warnings.
func (p *Plugin) DefaultSort() plugin.SortPreference {
	return plugin.SortPreference{Column: "SEVERITY", Ascending: true}
}

// SortValue implements plugin.Sortable.
//
// SEVERITY maps to "0"/"1" rather than the displayed word so ascending order is
// Errors-then-Warnings ("Error" < "Warning" happens to hold lexicographically,
// but relying on that would break the moment a third severity is added). No
// composite key is needed: sortObjects (internal/ui/sort.go:73) already tiebreaks
// on GetName(), and because the row name starts
// <lowercased-kind>.<ns>.<name> (before its <category>[.<fp8>] tail) the queue
// reads as all Errors grouped by kind → namespace → name, then all Warnings —
// stable across refreshes for free.
//
// KIND/NAME/REASON/MESSAGE return their displayed values. Returning "" would sort
// by the composite row name instead of the requested column, by two different
// routes: for NAME, sortValueFor (internal/ui/sort.go) falls through to its
// built-in NAME handling; for the others its switch has no case at all, so every
// row keys on "" and the visible order comes entirely from sortObjects' GetName()
// tiebreak. Same useless end state either way — the same trap the notifications
// plugin documents. (MESSAGE is empty on every health-synthesis row and those rows
// consequently do fall back to the tiebreak, which is the honest ordering for a
// column they have no value in.)
//
// COUNT is ZERO-PADDED rather than returned as the displayed digits: sortValueFor
// compares strings, so "10" would sort before "2" and the column that exists to
// surface the biggest fan-out would order by first digit. The pad is wide enough
// for any int64 so the encoding cannot silently stop being monotonic on a large
// count.
//
// AGE returns "" *deliberately*, to reach the built-in AGE handler
// (internal/ui/sort.go:96) which compares metadata.creationTimestamp. That works
// only because the scan copies the source object's creationTimestamp onto every
// row; the formatted "3h"/"2d" cell would sort lexicographically and is useless
// as a key.
func (p *Plugin) SortValue(obj *unstructured.Unstructured, column string) string {
	switch column {
	case "SEVERITY":
		switch severity(obj) {
		case severityError:
			return "0"
		case severityWarning:
			return "1"
		default:
			return "2"
		}
	case "KIND":
		return field(obj, "_kind")
	case "NAME":
		return field(obj, "_resource")
	case "COUNT":
		n, _, _ := unstructured.NestedInt64(obj.Object, "_count")
		return fmt.Sprintf("%019d", n)
	case "REASON":
		return field(obj, "_reason")
	case "MESSAGE":
		return field(obj, "_message")
	default:
		return ""
	}
}

// DrillDown implements plugin.DrillDowner: Enter on an issue row leaves the queue
// for the resources the row is *about*.
//
// A folded row stands for two different things and Enter answers with the more
// specific one. `_members` — the resources the finding was actually detected on —
// wins when it resolves; the SUBJECT (the owner-collapsed workload the row is
// titled after) is the fallback. So Enter on "Deployment web, COUNT 50" opens the
// fifty crashlooping pods, while Enter on an unfolded row opens the one resource
// it names, exactly as it did before the fold existed.
//
// Members are re-fetched from the store rather than carried on the row: `_members`
// holds refs only (three fields, no object), and refreshDrillDownSplit re-runs this
// method via resolveSnapSourceObject on every informer tick, so a snapshot taken at
// scan time would drift within seconds. A member that has since been deleted is
// skipped, never returned as nil or as an empty object.
//
// The subject fallback covers every case where the member list cannot produce a
// coherent child view, each for its own reason:
//
//   - no members — an unfolded row; the subject IS the finding;
//   - HETEROGENEOUS members — different kinds fold together whenever they resolve
//     to the same subject and category (see group), and a child view takes exactly
//     one plugin, so there is no non-arbitrary kind to pick;
//   - a member kind with no registered plugin, or no store to read;
//   - every member gone from the cache — an empty child view is strictly worse
//     than staying on a subject that is still real and still broken.
//
// (nil, nil) — no drill, view unchanged — is reserved for a row that resolves
// nothing at all: a missing or malformed `_gvr`, a subject kind with no registered
// plugin, a missing `_source`. Robustness matters more than usual here precisely
// because of the per-tick refresh: a panic would be a repeating crash, not a one-off.
func (p *Plugin) DrillDown(cl plugin.Cluster, obj *unstructured.Unstructured) (plugin.ResourcePlugin, []*unstructured.Unstructured) {
	if target, members := drillMembers(cl, obj); target != nil {
		return target, members
	}
	return drillSubject(obj)
}

// drillMembers resolves a folded row's members to a live child view, reporting a
// nil plugin for every row the subject fallback should take instead.
func drillMembers(cl plugin.Cluster, obj *unstructured.Unstructured) (plugin.ResourcePlugin, []*unstructured.Unstructured) {
	members := membersOf(obj)
	if len(members) == 0 {
		return nil, nil
	}
	// One kind for the whole list, or there is no single plugin to hand it to.
	gvr := members[0].gvr
	for _, m := range members[1:] {
		if m.gvr != gvr {
			return nil, nil
		}
	}
	target, ok := plugin.ByGVR(gvr)
	if !ok {
		return nil, nil
	}
	store := plugin.StoreOf(cl)
	if store == nil {
		return nil, nil
	}

	// Store.Get, never Store.List: this runs once per member on every informer
	// tick, and List materialises the whole bucket each call.
	out := make([]*unstructured.Unstructured, 0, len(members))
	for _, m := range members {
		if live := store.Get(gvr, m.namespace, m.name); live != nil {
			out = append(out, live)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return target, out
}

// drillSubject opens the one resource the row is titled after, reconstructed from
// `_source` and never re-derived from the row's display fields: `_kind`/`_resource`
// exist for the table and must not become an identity of record.
func drillSubject(obj *unstructured.Unstructured) (plugin.ResourcePlugin, []*unstructured.Unstructured) {
	gvr, ok := parseGVR(field(obj, "_gvr"))
	if !ok {
		return nil, nil
	}
	target, ok := plugin.ByGVR(gvr)
	if !ok {
		return nil, nil
	}
	src, ok := sourceOf(obj)
	if !ok {
		return nil, nil
	}
	return target, []*unstructured.Unstructured{src}
}

// rowMember is one decoded `_members` entry — the DECODE half of the pair whose
// encode half is memberRef (group.go) via memberList (scan.go). Neither is dead
// code for the other: memberRef is what the fold accumulates in memory, rowMember
// is what a row read back off the store yields, and the wire format between them
// is the three-key map memberList writes.
//
// It deliberately carries no Kind, though memberRef does: the scan stores three
// fields and no more, so a member is named through its GVR (see memberLabel)
// rather than through a display string copied onto the row.
type rowMember struct {
	gvr       schema.GroupVersionResource
	namespace string
	name      string
}

// membersOf decodes a row's `_members`, yielding nil for a row that has none.
//
// A SINGLE malformed entry discards the entire list. Returning the entries that
// happened to decode would let a corrupt row present a subset of a fan-out as if it
// were all of it — silently, and identically to a fan-out that really did shrink —
// whereas discarding falls back to the subject, which is visibly a different view.
func membersOf(obj *unstructured.Unstructured) []rowMember {
	raw, ok := obj.Object["_members"].([]any)
	if !ok {
		return nil
	}
	out := make([]rowMember, 0, len(raw))
	for _, entry := range raw {
		ref, ok := entry.(map[string]any)
		if !ok {
			return nil
		}
		encoded, _ := ref["gvr"].(string)
		gvr, ok := parseGVR(encoded)
		if !ok {
			return nil
		}
		name, _ := ref["name"].(string)
		if name == "" {
			return nil
		}
		namespace, _ := ref["namespace"].(string)
		out = append(out, rowMember{gvr: gvr, namespace: namespace, name: name})
	}
	return out
}

// YAML shadows plugin.Base's default so `y` on an issue row shows the subject
// resource rather than the synthetic wrapper aku built to display it.
//
// The SUBJECT, even on a folded row: the row is a statement about the workload, and
// serialising one arbitrarily-chosen member of fifty would answer a question nobody
// asked. Enter is how the members are reached.
//
// plugin.MarshalYAML DeepCopies before stripping managedFields, which is what makes
// this safe on a `_source` that aliases the informer cache — stripping in place
// would delete the field from the live cached object.
func (p *Plugin) YAML(obj *unstructured.Unstructured) (render.Content, error) {
	src, ok := sourceOf(obj)
	if !ok {
		return render.Content{}, fmt.Errorf("issue row has no source object")
	}
	return plugin.MarshalYAML(src)
}

// Describe renders a short header about the *issue*, the members it stands for,
// and then the subject's own describe output.
//
// The header alone would answer almost nothing — "Pod api-7f9c8 is in
// CrashLoopBackOff" is already the row the cursor is on. What a triage queue needs
// next is why, and that lives in the resource's describe (and, on the app's describe
// path, the events appended under it), so `d` on a row shows the real answer without
// leaving the queue.
//
// Every failure to reach the source degrades to the header rather than to an error:
// an unresolvable `_gvr`, a row with no `_source`, a source plugin whose Describe
// fails or has nothing to say. A detail panel that renders nothing is strictly worse
// than one that renders what it knows — and unlike YAML, where showing the synthetic
// wrapper would be actively misleading, there is always something honest to show here.
//
// The header is variable-length, and every optional line is optional for the same
// reason: render.Builder.KV always appends, so an absent value would render as a
// bare "Key:" with nothing after it. Namespace is skipped for a cluster-scoped
// finding (a Node — which the nodes plugin's own Describe skips too), Category and
// Message for a row that has none, and Count for an unfolded row, whose "Count: 0"
// would be noise on the common case.
//
// Under the header, a folded row lists the members it stands for. That list is
// CAPPED at describeMemberCap while `_members` itself is not: a detail panel is the
// one place a fifty-line list is worse than a summary, and DrillDown still reaches
// every member.
func (p *Plugin) Describe(ctx context.Context, obj *unstructured.Unstructured) (render.Content, error) {
	b := render.NewBuilder()
	b.KVStyled(render.LEVEL_0, severityKind(severity(obj)), "Severity", severity(obj))
	if category := field(obj, "_category"); category != "" {
		b.KV(render.LEVEL_0, "Category", category)
	}
	b.KV(render.LEVEL_0, "Kind", field(obj, "_kind"))
	b.KV(render.LEVEL_0, "Resource", field(obj, "_resource"))
	if ns := obj.GetNamespace(); ns != "" {
		b.KV(render.LEVEL_0, "Namespace", ns)
	}
	// countCell already blanks a zero, so the COUNT column and this line cannot
	// disagree about what an unfolded row looks like.
	if count := countCell(obj); count != "" {
		b.KV(render.LEVEL_0, "Count", count)
	}
	b.KV(render.LEVEL_0, "Reason", field(obj, "_reason"))
	if message := field(obj, "_message"); message != "" {
		b.KV(render.LEVEL_0, "Message", message)
	}
	// The resource's age, as in the AGE column — not how long it has been broken,
	// which a store snapshot cannot honestly answer.
	b.KV(render.LEVEL_0, "Age", render.FormatAge(obj))

	appendMembers(b, obj)

	body, ok := describeSource(ctx, obj)
	if !ok {
		return b.Build(), nil
	}
	// Separator, added only once there is something to separate from: the two halves
	// are independently aligned Builder outputs and would otherwise run together as
	// one ragged block.
	b.RawLine(render.LEVEL_0, "")
	return b.Build().Append(body), nil
}

// describeMemberCap is how many members the detail panel prints before summarising
// the rest. The cap lives HERE and nowhere else — `_members` is uncapped so
// DrillDown can reach every member of a fan-out.
const describeMemberCap = 10

// appendMembers adds the "Members" section listing the resources a folded row
// stands for, and adds nothing at all for a row with no (usable) members.
func appendMembers(b *render.Builder, obj *unstructured.Unstructured) {
	members := membersOf(obj)
	if len(members) == 0 {
		return
	}
	// Blank line first: Section starts a new alignment block, and without a gap it
	// reads as another header key rather than as a list below one.
	b.RawLine(render.LEVEL_0, "")
	b.Section(render.LEVEL_0, "Members")
	for _, m := range members[:min(len(members), describeMemberCap)] {
		b.RawLine(render.LEVEL_1, memberLabel(m))
	}
	if len(members) > describeMemberCap {
		b.RawLine(render.LEVEL_1, fmt.Sprintf("showing %d of %d", describeMemberCap, len(members)))
	}
}

// memberLabel names one member as "<kind>/<namespace>/<name>", dropping the
// namespace segment for a cluster-scoped member.
//
// The kind is resolved from the member's GVR — through the registry when the kind
// has a plugin, else through the GVR's own resource — and never read off the row,
// which by design stores only {gvr, namespace, name}. Describe takes no
// plugin.Cluster, so the discovery index is out of reach here; the registry is the
// available half of that lookup and the resource name is a truthful fallback.
func memberLabel(m rowMember) string {
	kind := m.gvr.Resource
	if p, ok := plugin.ByGVR(m.gvr); ok {
		kind = p.Name()
	}
	if m.namespace == "" {
		return kind + "/" + m.name
	}
	return kind + "/" + m.namespace + "/" + m.name
}

// describeSource delegates to the SUBJECT's own plugin, reporting false whenever
// there is nothing usable to append. The subject and not a member, matching the
// header above it: a folded row's detail panel describes the workload, and the
// members are reachable through Enter.
//
// Plain Describe is deliberate. The queue does not implement plugin.Uncoverable
// (DescribeUncovered, which resolves a pod's env from live ConfigMaps/Secrets), so a
// row's env values render unresolved, exactly as the resource view does when env
// resolution is off. That is a choice, not a limitation: DescribeUncovered is handed
// a Cluster, so this could forward to the source plugin's DescribeUncovered with the
// same cl, the way describeSource forwards Describe.
//
// ctx is the caller's, threaded through rather than replaced: the app describes under
// an APITimeout-bounded context, and a source plugin must inherit that bound.
func describeSource(ctx context.Context, obj *unstructured.Unstructured) (render.Content, bool) {
	gvr, ok := parseGVR(field(obj, "_gvr"))
	if !ok {
		return render.Content{}, false
	}
	target, ok := plugin.ByGVR(gvr)
	if !ok {
		return render.Content{}, false
	}
	src, ok := sourceOf(obj)
	if !ok {
		return render.Content{}, false
	}
	content, err := target.Describe(ctx, src)
	if err != nil || content.Raw == "" {
		return render.Content{}, false
	}
	return content, true
}

// EventSubject implements plugin.EventSubject, pointing the describe path's event
// lookup at the SUBJECT instead of the synthetic row standing in for it.
//
// The subject even on a folded row, for the same reason Describe delegates to it:
// fifty members have fifty event streams and none of them is the row's, while the
// workload the row is titled after has exactly one.
//
// This is what completes Describe. The app appends events itself (they need a
// store, which Describe's signature has none of) by resolving a Kind from the pane
// plugin's GVR and matching involvedObject against the selected row — and for the
// queue both halves miss: `_ktui/v1/issues` resolves to no Kind, and the row's
// <lowercased-kind>.<ns>.<name>.<category>[.<fp8>] name is no event's
// involvedObject.name. So without this the
// view would show the delegated describe body but never the events, which on a
// triage queue are usually the actual answer.
//
// Only the GVR and name are redirected. The namespace needs no fixing: the scan
// stamps the source object's own namespace onto the row, so the namespace the app
// already derives from the selection is the subject's.
//
// false — no redirect, and the app skips the events block as it does today — covers
// the same unresolvable rows DrillDown refuses: a missing or malformed `_gvr`, a
// missing `_source`. The name comes from `_source`, never from the `_resource`
// display cell, for the same reason DrillDown reads `_source`: the display fields
// exist for the table and must not become an identity of record.
func (p *Plugin) EventSubject(obj *unstructured.Unstructured) (schema.GroupVersionResource, string, bool) {
	gvr, ok := parseGVR(field(obj, "_gvr"))
	if !ok {
		return schema.GroupVersionResource{}, "", false
	}
	src, ok := sourceOf(obj)
	if !ok {
		return schema.GroupVersionResource{}, "", false
	}
	return gvr, src.GetName(), true
}

// severityKind styles the header's Severity value. Mapped here rather than through
// render.StatusKind, which speaks pod phases and has no opinion on "Warning".
func severityKind(sev string) render.ValueKind {
	switch sev {
	case severityError:
		return render.ValueStatusError
	case severityWarning:
		return render.ValueStatusWarn
	default:
		return render.ValueDefault
	}
}

// sourceOf reconstructs the row's SUBJECT from its `_source`.
//
// The result ALIASES the row's map, which itself aliases the informer cache (see
// newRow) — treat it as read-only.
//
// An absent, wrongly-typed or empty `_source` yields false rather than an empty
// object: a row that did not come from ObjectsFor has no resource behind it, and an
// empty *unstructured.Unstructured is worse than nothing — it would drill into a
// blank one-row view and serialise as `{}`.
func sourceOf(obj *unstructured.Unstructured) (*unstructured.Unstructured, bool) {
	src, ok := obj.Object["_source"].(map[string]any)
	if !ok || len(src) == 0 {
		return nil, false
	}
	return &unstructured.Unstructured{Object: src}, true
}

// parseGVR decodes a row's `_gvr`, the exact inverse of the fmt.Sprintf encoding in
// newRow, and matching the 3-part form of the encoding handleGotoGVR
// (internal/app/commands.go) accepts. Exactly three parts: the group is empty for
// core kinds ("/v1/pods"), and unlike handleGotoGVR — which also takes a 2-part
// "version/resource" shorthand from the user — this decoder only ever reads strings
// newRow wrote, so a split of any other length is a corrupt row rather than a
// shorthand. Whether the decoded GVR names anything real is plugin.ByGVR's business,
// not this function's.
func parseGVR(s string) (schema.GroupVersionResource, bool) {
	parts := strings.Split(s, "/")
	if len(parts) != 3 {
		return schema.GroupVersionResource{}, false
	}
	return schema.GroupVersionResource{Group: parts[0], Version: parts[1], Resource: parts[2]}, true
}

// The two severity strings the scan emits, matching the plugin.Health levels
// above the queue's floor.
const (
	severityError   = "Error"
	severityWarning = "Warning"
)

// severity reads the row's `_severity` field.
func severity(obj *unstructured.Unstructured) string {
	return field(obj, "_severity")
}

// field reads one top-level synthetic string field, yielding "" when absent so
// every accessor degrades to an empty cell instead of panicking on a row that
// did not come from ObjectsFor.
func field(obj *unstructured.Unstructured, key string) string {
	v, _, _ := unstructured.NestedString(obj.Object, key)
	return v
}
