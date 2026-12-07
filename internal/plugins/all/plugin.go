// Package all implements the `all` synthetic resource: one flat table of every
// object of the kinds `kubectl get all` lists — pods, services, daemonsets,
// deployments, replicasets, statefulsets, horizontalpodautoscalers, cronjobs and
// jobs — in the pane's namespace (or cluster-wide in All-Namespaces mode).
//
// The package renders nothing of its own. Every cell and every row tint is
// produced by the OWNING kind's plugin, resolved through plugin.ByGVR: STATUS is
// the owning plugin's own STATUS/READY/COMPLETIONS cell and the health tint is its
// RowHealth, so a row here means exactly what it means in that kind's own view.
// Enter, `d`, `y` and events all act on the real object (via `_source`), the same
// way the issues queue proxies its subject.
//
// Rows are synthetic in the same convention as issues: `_`-prefixed display
// fields plus `_source` carrying the live object, and a row name of
// `<lowercased-kind>.<ns>.<name>` that is unique per pane and stable across
// informer ticks — resolveSnapSourceObject (internal/app/app.go) matches a drill
// frame's source by name ALONE for a row with no top-level kind/apiVersion.
package all

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugins/workload"
	"github.com/aohoyd/aku/internal/render"
	"github.com/charmbracelet/x/ansi"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	_ plugin.ResourcePlugin    = (*Plugin)(nil)
	_ plugin.HealthReporter    = (*Plugin)(nil)
	_ plugin.Sortable          = (*Plugin)(nil)
	_ plugin.DefaultSorter     = (*Plugin)(nil)
	_ plugin.ClusterPopulating = (*Plugin)(nil)
	_ plugin.DrillDowner       = (*Plugin)(nil)
	_ plugin.EventSubject      = (*Plugin)(nil)
	_ plugin.Sourcer           = (*Plugin)(nil)
)

var syntheticGVR = schema.GroupVersionResource{
	Group: "_ktui", Version: "v1", Resource: "all",
}

// kindEntry is one kind the view lists. kind is stamped onto rows instead of
// obj.GetKind(): a store-cached object is not guaranteed to carry a kind, and an
// empty one would corrupt the row name rather than merely blank a cell.
type kindEntry struct {
	gvr  schema.GroupVersionResource
	kind string
}

// kinds is the `kubectl get all` set, in kubectl's order. Every GVR is the
// `workload` package's exported var so the buckets read here are the same ones
// the owning plugins subscribe. All nine are namespaced, so each is read from the
// pane's own bucket (the "" bucket in All-Namespaces mode).
var kinds = []kindEntry{
	{gvr: workload.PodsGVR, kind: "Pod"},
	{gvr: workload.ServicesGVR, kind: "Service"},
	{gvr: workload.DaemonSetsGVR, kind: "DaemonSet"},
	{gvr: workload.DeploymentsGVR, kind: "Deployment"},
	{gvr: workload.ReplicaSetsGVR, kind: "ReplicaSet"},
	{gvr: workload.StatefulSetsGVR, kind: "StatefulSet"},
	{gvr: workload.HorizontalPodAutoscalersGVR, kind: "HorizontalPodAutoscaler"},
	{gvr: workload.CronJobsGVR, kind: "CronJob"},
	{gvr: workload.JobsGVR, kind: "Job"},
}

// statusColumns lists, in preference order, the owning plugin's column titles
// whose cell becomes this view's STATUS. It is the one piece of per-kind-shaped
// knowledge here, and it is expressed over the generic Columns()/Row() contract
// rather than over any kind: pods have STATUS, the apps workloads READY, jobs
// COMPLETIONS; a kind with none of them (services, HPAs, cronjobs) gets a blank.
var statusColumns = []string{"STATUS", "READY", "COMPLETIONS"}

// Plugin lists every `kubectl get all` object in one table. It holds no state: a
// single instance serves every pane on every cluster, so the cluster and
// namespace are passed per call (plugin.ClusterPopulating), never stored.
type Plugin struct {
	plugin.Base
}

// New creates the all plugin.
func New() *Plugin { return &Plugin{} }

func (p *Plugin) Name() string                     { return "all" }
func (p *Plugin) ShortName() string                { return "all" }
func (p *Plugin) GVR() schema.GroupVersionResource { return syntheticGVR }

// IsClusterScoped reports false so the view follows the pane's namespace and
// effectiveColumns prepends NAMESPACE in All-Namespaces mode.
func (p *Plugin) IsClusterScoped() bool { return false }

// Columns declares the table. KIND is Flex because "HorizontalPodAutoscaler" (23)
// would be hard-cut by any sensible fixed width, and STATUS is Flex because the
// pods STATUS vocabulary ("Init:CreateContainerConfigError") is the longest thing
// here.
func (p *Plugin) Columns() []plugin.Column {
	return []plugin.Column{
		{Title: "KIND", Flex: true},
		{Title: "NAME", Flex: true},
		{Title: "STATUS", Flex: true},
		{Title: "AGE", Width: 8},
	}
}

// Row renders a synthetic row. NAME shows the bare resource name (`_resource`),
// not the composite row name, which exists only for drill-down identity.
func (p *Plugin) Row(obj *unstructured.Unstructured) []string {
	return []string{
		field(obj, "_kind"),
		field(obj, "_resource"),
		field(obj, "_status"),
		render.FormatAge(obj),
	}
}

// RowHealth implements plugin.HealthReporter by delegating to the owning kind's
// HealthReporter on the live source object, so a row tints here exactly as it
// does in that kind's own view. A row whose kind does not report health, or whose
// source cannot be resolved, is Healthy (untinted) rather than misleadingly red.
func (p *Plugin) RowHealth(obj *unstructured.Unstructured) plugin.Health {
	src, srcObj, ok := resolveSource(obj)
	if !ok {
		return plugin.Healthy
	}
	hr, ok := src.(plugin.HealthReporter)
	if !ok {
		return plugin.Healthy
	}
	return hr.RowHealth(srcObj)
}

// DefaultSort implements plugin.DefaultSorter: KIND ascending, which with
// sortObjects' unconditional GetName() tiebreak (and a row name that starts
// `<kind>.<ns>.<name>`) groups the table by kind → namespace → name, the way
// `kubectl get all` reads.
func (p *Plugin) DefaultSort() plugin.SortPreference {
	return plugin.SortPreference{Column: "KIND", Ascending: true}
}

// SortValue implements plugin.Sortable. KIND/NAME/STATUS return their displayed
// values (returning "" for NAME would sort by the composite row name instead).
// STATUS is ANSI-stripped: the owning plugin's cell may be coloured (pods tint
// their STATUS), and the escape prefix would otherwise order the column by
// colour. AGE returns "" deliberately to reach the built-in creationTimestamp
// handler, which works because ObjectsFor copies the source's creationTimestamp
// onto every row.
func (p *Plugin) SortValue(obj *unstructured.Unstructured, column string) string {
	switch column {
	case "KIND":
		return field(obj, "_kind")
	case "NAME":
		return field(obj, "_resource")
	case "STATUS":
		return ansi.Strip(field(obj, "_status"))
	default:
		return ""
	}
}

// ObjectsFor implements plugin.ClusterPopulating: one row per cached object of
// each listed kind, read from the pane's bucket. A kind with no registered plugin
// is skipped BEFORE Subscribe, so it buys no session-long watch and no row that
// nothing could render or drill into.
//
// Store.Subscribe ends in List on every path, so its return value IS the bucket
// and no second List is needed. The first scan after opening the view returns few
// or no rows (caches still syncing); refreshClusterPopulatingSplits re-runs it on
// every ResourceUpdatedMsg. The subscriptions outlive the pane — the accepted
// `_ktui` leak documented in CLAUDE.md — and are protected from pane-driven
// teardown by unsubscribeGuarded while this pane is open, like the issues queue.
//
// nil and empty are DIFFERENT answers: nil (no store — a degraded connection)
// leaves an already-populated pane alone; a non-nil empty slice means "scanned,
// nothing there" and clears it. Nothing is sorted here: ui.ResourceList.SetObjects
// re-sorts every row set unconditionally.
func (p *Plugin) ObjectsFor(cl plugin.Cluster, namespace string) []*unstructured.Unstructured {
	store := plugin.StoreOf(cl)
	if store == nil {
		return nil
	}
	rows := make([]*unstructured.Unstructured, 0)
	for _, e := range kinds {
		src, ok := plugin.ByGVR(e.gvr)
		if !ok {
			continue
		}
		for _, obj := range store.Subscribe(e.gvr, namespace) {
			rows = append(rows, newRow(e, src, obj))
		}
	}
	return rows
}

// newRow builds the self-contained synthetic row for one object.
//
// obj is a pointer INTO the informer cache, so `_source` aliases the map every
// other reader of that bucket sees: a stable snapshot (Store.CacheUpsert
// DeepCopies in and replaces on update) but shared, so strictly read-only here.
// plugin.MarshalYAML DeepCopies before stripping managedFields, which is what
// makes the YAML path safe.
func newRow(e kindEntry, src plugin.ResourcePlugin, obj *unstructured.Unstructured) *unstructured.Unstructured {
	meta := map[string]any{"name": rowName(e.kind, obj.GetNamespace(), obj.GetName())}
	if ns := obj.GetNamespace(); ns != "" {
		meta["namespace"] = ns
	}
	// Carried over so AGE — and the SortValue("AGE") fall-through to the built-in
	// creationTimestamp handler — work on a synthetic row. Copied only when present
	// so a source without one renders "?" rather than the epoch.
	if ts, found, _ := unstructured.NestedString(obj.Object, "metadata", "creationTimestamp"); found && ts != "" {
		meta["creationTimestamp"] = ts
	}
	// Carried over because ui.ResourceList keys multi-selection (space, ctrl+a)
	// by metadata.uid and silently skips a row without one — so without this a
	// bulk delete on the table could never select anything. The source's uid is
	// unique across kinds and namespaces, which is exactly what the selection set
	// needs; a source without one (hand-built manifests) simply stays unselectable.
	if uid := obj.GetUID(); uid != "" {
		meta["uid"] = string(uid)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"metadata":  meta,
		"_kind":     e.kind,
		"_resource": obj.GetName(),
		"_status":   statusCell(src, obj),
		"_gvr":      encodeGVR(e.gvr),
		"_source":   obj.Object,
	}}
}

// rowName is `<lowercased-kind>.<ns>.<name>` (or `<lowercased-kind>.<name>` with
// no namespace) — derived from the object's identity alone, never counted or
// time-derived, so it is stable across ticks and unique within a pane even in
// All-Namespaces mode, where two namespaces may hold a pod of the same name.
func rowName(kind, namespace, name string) string {
	if namespace == "" {
		return strings.ToLower(kind) + "." + name
	}
	return strings.ToLower(kind) + "." + namespace + "." + name
}

// statusCell picks the owning plugin's most status-like cell: the first of
// statusColumns its Columns() declares, read out of its Row(). Column titles are
// compared upper-cased, as sortValueFor does. A plugin declaring none, or a Row
// shorter than its Columns, yields "". The cell is kept VERBATIM, colour escapes
// included, so it renders here as it does in the owning view; the table measures
// Flex widths with ansi.StringWidth, and SortValue strips before comparing.
func statusCell(src plugin.ResourcePlugin, obj *unstructured.Unstructured) string {
	cols := src.Columns()
	idx := -1
	for _, want := range statusColumns {
		idx = slices.IndexFunc(cols, func(c plugin.Column) bool {
			return strings.ToUpper(c.Title) == want
		})
		if idx >= 0 {
			break
		}
	}
	if idx < 0 {
		return ""
	}
	row := src.Row(obj)
	if idx >= len(row) {
		return ""
	}
	return row[idx]
}

// DrillDown implements plugin.DrillDowner: Enter opens the row's object in its
// own kind's view, where every affordance of that kind (logs, exec, children,
// edit, delete) works. (nil, nil) — view unchanged — for a row that resolves
// nothing; this re-runs on every informer tick via refreshDrillDownSplit, so
// robustness here matters more than usual.
func (p *Plugin) DrillDown(_ plugin.Cluster, obj *unstructured.Unstructured) (plugin.ResourcePlugin, []*unstructured.Unstructured) {
	src, srcObj, ok := resolveSource(obj)
	if !ok {
		return nil, nil
	}
	return src, []*unstructured.Unstructured{srcObj}
}

// YAML shadows plugin.Base's default so `y` shows the real object rather than
// the synthetic wrapper built to display it.
func (p *Plugin) YAML(obj *unstructured.Unstructured) (render.Content, error) {
	srcObj, ok := sourceOf(obj)
	if !ok {
		return render.Content{}, fmt.Errorf("all row has no source object")
	}
	return plugin.MarshalYAML(srcObj)
}

// Describe forwards to the owning kind's Describe, so `d` on a pod row here is
// the pods plugin's describe (and, on the app's describe path, its events via
// EventSubject).
func (p *Plugin) Describe(ctx context.Context, obj *unstructured.Unstructured) (render.Content, error) {
	src, srcObj, ok := resolveSource(obj)
	if !ok {
		return render.Content{}, fmt.Errorf("all row has no resolvable source object")
	}
	return src.Describe(ctx, srcObj)
}

// EventSubject implements plugin.EventSubject, pointing the app's event lookup
// at the real object: `_ktui/v1/all` resolves to no Kind, and the composite row
// name is no event's involvedObject.name.
func (p *Plugin) EventSubject(obj *unstructured.Unstructured) (schema.GroupVersionResource, string, bool) {
	gvr, ok := parseGVR(field(obj, "_gvr"))
	if !ok {
		return schema.GroupVersionResource{}, "", false
	}
	srcObj, ok := sourceOf(obj)
	if !ok {
		return schema.GroupVersionResource{}, "", false
	}
	return gvr, srcObj.GetName(), true
}

// Source implements plugin.Sourcer, so `ctrl+d` and `e` on a row act on the
// real object through its own kind's GVR rather than on the synthetic wrapper.
func (p *Plugin) Source(obj *unstructured.Unstructured) (plugin.ResourcePlugin, *unstructured.Unstructured, bool) {
	return resolveSource(obj)
}

// resolveSource returns the owning plugin and live object behind a row, from
// `_gvr` and `_source` — never from the display fields, which exist for the table
// and must not become an identity of record.
func resolveSource(obj *unstructured.Unstructured) (plugin.ResourcePlugin, *unstructured.Unstructured, bool) {
	gvr, ok := parseGVR(field(obj, "_gvr"))
	if !ok {
		return nil, nil, false
	}
	src, ok := plugin.ByGVR(gvr)
	if !ok {
		return nil, nil, false
	}
	srcObj, ok := sourceOf(obj)
	if !ok {
		return nil, nil, false
	}
	return src, srcObj, true
}

func sourceOf(obj *unstructured.Unstructured) (*unstructured.Unstructured, bool) {
	src, ok := obj.Object["_source"].(map[string]any)
	if !ok || len(src) == 0 {
		return nil, false
	}
	return &unstructured.Unstructured{Object: src}, true
}

// encodeGVR renders a GVR as "group/version/resource", the encoding parseGVR
// decodes and handleGotoGVR (internal/app/commands.go) splits on "/".
func encodeGVR(gvr schema.GroupVersionResource) string {
	return fmt.Sprintf("%s/%s/%s", gvr.Group, gvr.Version, gvr.Resource)
}

func parseGVR(s string) (schema.GroupVersionResource, bool) {
	parts := strings.Split(s, "/")
	if len(parts) != 3 {
		return schema.GroupVersionResource{}, false
	}
	return schema.GroupVersionResource{Group: parts[0], Version: parts[1], Resource: parts[2]}, true
}

func field(obj *unstructured.Unstructured, key string) string {
	v, _, _ := unstructured.NestedString(obj.Object, key)
	return v
}
