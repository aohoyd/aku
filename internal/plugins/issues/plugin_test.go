package issues

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aohoyd/aku/internal/k8s"
	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugin/plugintest"
	"github.com/aohoyd/aku/internal/plugins/nodes"
	"github.com/aohoyd/aku/internal/render"
	"github.com/charmbracelet/x/ansi"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// synthRow hand-builds the grouped synthetic row shape ObjectsFor emits, so the
// presentation layer can be tested without a store or a cluster. The
// `_`-prefixed keys mirror the embedded-source convention used by the containers
// plugin.
//
// The defaults are the degenerate group every health-synthesis row is: no
// message, no fan-out, no members. The mutators cover the folded cases.
func synthRow(kind, ns, name, severity, reason string, created string, mutate ...func(map[string]any)) *unstructured.Unstructured {
	meta := map[string]any{
		"name":      strings.ToLower(kind) + "." + ns + "." + name,
		"namespace": ns,
	}
	if created != "" {
		meta["creationTimestamp"] = created
	}
	obj := map[string]any{
		"metadata":  meta,
		"_severity": severity,
		"_category": "crashloop",
		"_kind":     kind,
		"_resource": name,
		"_reason":   reason,
		"_message":  "",
		"_gvr":      "/v1/pods",
		"_count":    int64(0),
		"_members":  []any{},
		"_source":   map[string]any{"metadata": map[string]any{"name": name, "namespace": ns}},
	}
	for _, m := range mutate {
		m(obj)
	}
	return &unstructured.Unstructured{Object: obj}
}

// withField overwrites one synthetic field on a hand-built row.
func withField(key string, value any) func(map[string]any) {
	return func(o map[string]any) { o[key] = value }
}

func TestPluginIdentity(t *testing.T) {
	p := New()
	if p.Name() != "issues" {
		t.Errorf("Name() = %q, want %q", p.Name(), "issues")
	}
	if p.ShortName() != "is" {
		t.Errorf("ShortName() = %q, want %q", p.ShortName(), "is")
	}
	gvr := p.GVR()
	if gvr.Group != "_ktui" || gvr.Version != "v1" || gvr.Resource != "issues" {
		t.Errorf("GVR() = %+v, want _ktui/v1/issues", gvr)
	}
	// Namespaced (not cluster-scoped) so effectiveColumns prepends NAMESPACE in
	// All-Namespaces mode and the queue follows the pane's namespace.
	if p.IsClusterScoped() {
		t.Error("IsClusterScoped() = true, want false")
	}
}

// KIND, NAME, REASON and MESSAGE must stay Flex (content-sized). A fixed width
// truncates with no ellipsis (table.renderRow), and the queue's real vocabulary
// overflows any reasonable fixed width: "PersistentVolumeClaim" is 21,
// "MinimumReplicasUnavailable" 26, "Init:CreateContainerConfigError" 31, and a
// MESSAGE naming a missing object is longer still.
//
// SEVERITY's and COUNT's widths must also leave room for the sort indicator the
// table bakes into the title of a fixed-width column ("SEVERITY ▲", 10 cells) —
// see TestFixedWidthColumnsFitSortIndicator below.
func TestPluginColumns(t *testing.T) {
	cols := New().Columns()
	want := []plugin.Column{
		{Title: "SEVERITY", Width: 10},
		{Title: "KIND", Flex: true},
		{Title: "NAME", Flex: true},
		{Title: "COUNT", Width: 7},
		{Title: "REASON", Flex: true},
		{Title: "MESSAGE", Flex: true},
		{Title: "AGE", Width: 6},
	}
	if len(cols) != len(want) {
		t.Fatalf("Columns() returned %d columns, want %d", len(cols), len(want))
	}
	for i, w := range want {
		if cols[i] != w {
			t.Errorf("column %d = %+v, want %+v", i, cols[i], w)
		}
	}
}

// Every fixed-width (non-Flex) column must be wide enough for its own title PLUS
// the sort indicator: pluginColumnsToTableColumns (internal/ui/resourcelist.go)
// renders a sorted column's header as `<title> ▲`/`<title> ▼` and keeps the
// declared Width, and table.renderRow hard-cuts at that width, so a column that
// only fits its bare title loses the arrow. DefaultSort points at SEVERITY, so the
// queue would open in exactly that state.
func TestFixedWidthColumnsFitSortIndicator(t *testing.T) {
	// " ▲" as pluginColumnsToTableColumns appends it: a space plus one wide-ish rune.
	const indicator = " ▲"
	for _, c := range New().Columns() {
		if c.Flex {
			continue // content-sized; the indicator is measured into the width
		}
		if want := ansi.StringWidth(c.Title + indicator); c.Width < want {
			t.Errorf("column %q has Width %d, want >= %d so the sort indicator fits", c.Title, c.Width, want)
		}
	}
}

func TestRow(t *testing.T) {
	created := time.Now().Add(-3 * time.Hour).UTC().Format(time.RFC3339)
	row := synthRow("Deployment", "default", "api", "Error", "CrashLoopBackOff", created,
		withField("_count", int64(12)),
		withField("_message", `imagePullSecret "regcred" not found`))

	cells := New().Row(row)
	if len(cells) != 7 {
		t.Fatalf("Row() returned %d cells, want 7", len(cells))
	}
	want := []string{"Error", "Deployment", "api", "12", "CrashLoopBackOff", `imagePullSecret "regcred" not found`, "3h"}
	for i, w := range want {
		if cells[i] != w {
			t.Errorf("cell %d = %q, want %q", i, cells[i], w)
		}
	}
}

// COUNT is the fan-out — how many OTHER resources the row stands for — so zero
// means "just this one" and must render as an empty cell. A literal "0" in every
// unfolded row is noise in the column that exists to make the folded ones stand
// out.
func TestRowCountCellIsEmptyWhenZero(t *testing.T) {
	row := synthRow("Pod", "default", "api", "Error", "CrashLoopBackOff", "")
	if got := New().Row(row)[3]; got != "" {
		t.Errorf("COUNT cell = %q, want \"\" for a zero fan-out", got)
	}
}

// MESSAGE is empty on the health-synthesis path (REASON carries the whole signal
// there), and a missing `_message` key must render the same way as an empty one.
func TestRowMessageCellIsEmptyOnHealthSynthesisRows(t *testing.T) {
	row := synthRow("Pod", "default", "api", "Error", "CrashLoopBackOff", "",
		func(o map[string]any) { delete(o, "_message") })
	cells := New().Row(row)
	if len(cells) != 7 {
		t.Fatalf("Row() returned %d cells, want 7", len(cells))
	}
	if cells[5] != "" {
		t.Errorf("MESSAGE cell = %q, want \"\"", cells[5])
	}
}

// The NAME cell shows the bare resource name (_resource), not the composite
// <kind>.<ns>.<name> row name that drill-down resolution matches on.
func TestRowNameCellIsBareResourceName(t *testing.T) {
	row := synthRow("Deployment", "kube-system", "coredns", "Warning", "1/2 ready", "")
	cells := New().Row(row)
	if cells[2] != "coredns" {
		t.Errorf("NAME cell = %q, want %q", cells[2], "coredns")
	}
	if row.GetName() != "deployment.kube-system.coredns" {
		t.Errorf("row name = %q, want the composite name", row.GetName())
	}
}

func TestRowMissingCreationTimestamp(t *testing.T) {
	row := synthRow("Node", "", "node-1", "Error", "NotReady", "")
	cells := New().Row(row) // must not panic
	if len(cells) != 7 {
		t.Fatalf("Row() returned %d cells, want 7", len(cells))
	}
	if cells[6] != "?" {
		t.Errorf("AGE cell = %q, want %q for a missing creationTimestamp", cells[6], "?")
	}
}

func TestRowMissingFields(t *testing.T) {
	// A row with no `_`-prefixed fields at all must still render seven cells.
	row := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "bare"},
	}}
	cells := New().Row(row)
	if len(cells) != 7 {
		t.Fatalf("Row() returned %d cells, want 7", len(cells))
	}
}

// `_count` is the one non-string field on a row, so it is the one an accessor can
// panic or mis-render on. Every wrong shape must degrade to an empty cell, exactly
// as a missing string field does — Row runs on every repaint.
func TestRowMalformedCount(t *testing.T) {
	tests := []struct {
		name  string
		value any
	}{
		{"missing key", nil},
		{"string", "3"},
		{"float", 3.0},
		{"nil value", any(nil)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			row := synthRow("Pod", "default", "api", "Error", "CrashLoopBackOff", "", func(o map[string]any) {
				if tc.name == "missing key" {
					delete(o, "_count")
					return
				}
				o["_count"] = tc.value
			})
			cells := New().Row(row)
			if len(cells) != 7 {
				t.Fatalf("Row() returned %d cells, want 7", len(cells))
			}
			if cells[3] != "" {
				t.Errorf("COUNT cell = %q, want \"\" for a malformed _count", cells[3])
			}
		})
	}
}

func TestRowHealth(t *testing.T) {
	tests := []struct {
		name     string
		severity string
		want     plugin.Health
	}{
		{"error", "Error", plugin.Error},
		{"warning", "Warning", plugin.Warning},
		{"unknown severity", "Info", plugin.Healthy},
		{"empty severity", "", plugin.Healthy},
	}
	p := New()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			row := synthRow("Pod", "default", "api", tc.severity, "Whatever", "")
			if got := p.RowHealth(row); got != tc.want {
				t.Errorf("RowHealth(%q) = %v, want %v", tc.severity, got, tc.want)
			}
		})
	}
}

// A row missing the _severity key entirely (not merely empty) must also be
// Healthy rather than panicking.
func TestRowHealthMissingSeverityKey(t *testing.T) {
	row := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "bare"},
	}}
	if got := New().RowHealth(row); got != plugin.Healthy {
		t.Errorf("RowHealth() = %v, want Healthy", got)
	}
}

func TestSortValueSeverity(t *testing.T) {
	p := New()
	tests := []struct {
		severity string
		want     string
	}{
		{"Error", "0"},   // Errors sort above Warnings under DefaultSort (ascending)
		{"Warning", "1"}, //
	}
	for _, tc := range tests {
		row := synthRow("Pod", "default", "api", tc.severity, "R", "")
		if got := p.SortValue(row, "SEVERITY"); got != tc.want {
			t.Errorf("SortValue(%q, SEVERITY) = %q, want %q", tc.severity, got, tc.want)
		}
	}
}

// KIND/NAME/REASON/MESSAGE must return the *displayed* value. Returning "" would
// sort by the composite row name instead of the requested column either way: NAME
// falls through to sortValueFor's built-in NAME handling, while the others have no
// case there at all and would leave every row keyed on "", ordered only by
// sortObjects' GetName() tiebreak.
func TestSortValueDisplayedColumns(t *testing.T) {
	row := synthRow("StatefulSet", "prod", "kafka-0", "Warning", "1/3 ready", "",
		withField("_message", `ConfigMap "app-config" not found`))
	p := New()
	tests := map[string]string{
		"KIND":    "StatefulSet",
		"NAME":    "kafka-0",
		"REASON":  "1/3 ready",
		"MESSAGE": `ConfigMap "app-config" not found`,
	}
	for column, want := range tests {
		if got := p.SortValue(row, column); got != want {
			t.Errorf("SortValue(_, %s) = %q, want %q", column, got, want)
		}
	}
}

// COUNT is the one numeric column, so its key must be zero-padded: the displayed
// "10" sorts before "2" lexicographically, which is precisely the useless ordering
// a triage queue must not have on the column that says how big the fan-out is.
func TestSortValueCountIsNumericallyOrdered(t *testing.T) {
	p := New()
	counts := []int64{0, 2, 9, 10, 50, 1000}
	keys := make([]string, 0, len(counts))
	for _, n := range counts {
		row := synthRow("Deployment", "default", "web", "Error", "CrashLoopBackOff", "", withField("_count", n))
		key := p.SortValue(row, "COUNT")
		if key == "" {
			t.Fatalf("SortValue(count=%d, COUNT) = \"\", which falls through to the row name", n)
		}
		keys = append(keys, key)
	}
	if !slices.IsSorted(keys) {
		t.Errorf("COUNT sort keys for %v are not in ascending order: %v", counts, keys)
	}
}

// Every column the table actually displays must have a non-empty sort key, or
// sorting on it silently degrades to the row-name tiebreak. AGE is the one
// deliberate exception (see TestSortValueAgeFallsThrough) and NAMESPACE — which
// effectiveColumns prepends in All-Namespaces mode — is the other, reaching
// sortValueFor's built-in namespace handling.
func TestSortValueCoversEveryDisplayedColumn(t *testing.T) {
	row := synthRow("Deployment", "default", "web", "Error", "CrashLoopBackOff", "",
		withField("_count", int64(3)),
		withField("_message", "something is missing"))
	p := New()
	for _, c := range p.Columns() {
		if c.Title == "AGE" {
			continue
		}
		if got := p.SortValue(row, c.Title); got == "" {
			t.Errorf("SortValue(_, %s) = \"\", want a real key", c.Title)
		}
	}
}

// AGE deliberately returns "" so sortValueFor falls through to the built-in AGE
// handler (internal/ui/sort.go:96), which reads metadata.creationTimestamp —
// present on every row because task 8 copies it from the source object. This is
// intentional, not an omission: do not "fix" it by returning the formatted age,
// which would sort lexicographically ("10m" < "2h" < "3d").
func TestSortValueAgeFallsThrough(t *testing.T) {
	created := time.Now().Add(-90 * time.Minute).UTC().Format(time.RFC3339)
	row := synthRow("Pod", "default", "api", "Error", "CrashLoopBackOff", created)
	if got := New().SortValue(row, "AGE"); got != "" {
		t.Errorf("SortValue(_, AGE) = %q, want \"\" (fall through to the built-in handler)", got)
	}
	// The fall-through is only usable because the row carries a real timestamp.
	ts := row.GetCreationTimestamp()
	if ts.IsZero() {
		t.Error("row creationTimestamp is zero: the built-in AGE handler would have nothing to sort on")
	}
}

func TestSortValueUnknownColumn(t *testing.T) {
	row := synthRow("Pod", "default", "api", "Error", "R", "")
	if got := New().SortValue(row, "NAMESPACE"); got != "" {
		t.Errorf("SortValue(_, NAMESPACE) = %q, want \"\"", got)
	}
}

func TestDefaultSort(t *testing.T) {
	got := New().DefaultSort()
	want := plugin.SortPreference{Column: "SEVERITY", Ascending: true}
	if got != want {
		t.Errorf("DefaultSort() = %+v, want %+v", got, want)
	}
}

// drillSource is the live object a row's `_source` aliases. It carries
// managedFields so the YAML path can be checked for both stripping them and doing
// so on a copy — `_source` points into the informer cache and must never be
// mutated.
func drillSource() *unstructured.Unstructured {
	src := crashingPod("default", "api-7f9c8")
	if err := unstructured.SetNestedSlice(src.Object,
		[]any{map[string]any{"manager": "kubectl", "operation": "Update"}},
		"metadata", "managedFields"); err != nil {
		panic(err)
	}
	return src
}

// drillRow builds a row around drillSource() whose *display* fields all name a
// "decoy" resource that does not exist anywhere. Everything DrillDown and YAML
// return must therefore come from `_source`: an implementation that rebuilt the
// object out of `_kind`/`_resource`/`metadata` would surface the decoy instead of
// merely a differently-shaped pod, so these tests fail loudly rather than subtly.
func drillRow(mutate ...func(map[string]any)) *unstructured.Unstructured {
	obj := map[string]any{
		"metadata": map[string]any{
			"name":      "pod.decoy-ns.decoy",
			"namespace": "decoy-ns",
		},
		"_severity": "Error",
		"_category": "crashloop",
		"_kind":     "Decoy",
		"_resource": "decoy",
		"_reason":   "CrashLoopBackOff",
		"_gvr":      "/v1/pods",
		"_source":   drillSource().Object,
	}
	for _, m := range mutate {
		m(obj)
	}
	return &unstructured.Unstructured{Object: obj}
}

// memberEntry encodes one `_members` entry exactly as scan.go's memberList does:
// the three pinned fields and no `kind`, so a consumer that wants to name a
// member has to resolve it from the GVR rather than trust a display string.
func memberEntry(gvr schema.GroupVersionResource, ns, name string) map[string]any {
	return map[string]any{"gvr": encodeGVR(gvr), "namespace": ns, "name": name}
}

// podMembers builds n member refs named web-7d9c8-NN, in the (namespace, name)
// order the fold stores them in.
func podMembers(n int) []any {
	refs := make([]any, 0, n)
	for i := range n {
		refs = append(refs, memberEntry(testPodsGVR, "default", fmt.Sprintf("web-7d9c8-%02d", i)))
	}
	return refs
}

// foldedRow builds the grouped row shape ObjectsFor emits for a fan-out: a
// Deployment SUBJECT in `_source`, with the pods the finding was detected on
// carried as `_members` refs. Every display field names the subject, so anything
// a member-aware method returns has to come from the ref list plus the store.
func foldedRow(subject *unstructured.Unstructured, members []any, mutate ...func(map[string]any)) *unstructured.Unstructured {
	obj := map[string]any{
		"metadata": map[string]any{
			"name":      "deployment.default.web.crashloop",
			"namespace": "default",
		},
		"_severity": "Error",
		"_category": "crashloop",
		"_kind":     "Deployment",
		"_resource": "web",
		"_reason":   "CrashLoopBackOff",
		"_message":  `imagePullSecret "regcred" not found`,
		"_gvr":      encodeGVR(testDeploymentsGVR),
		"_count":    int64(len(members)),
		"_members":  members,
		"_source":   subject.Object,
	}
	for _, m := range mutate {
		m(obj)
	}
	return &unstructured.Unstructured{Object: obj}
}

// foldedFixture seeds a store with the subject Deployment and `present` of the
// `declared` pod members, returning the cluster and the row. present < declared
// is how a member that has since vanished from the cache is staged.
func foldedFixture(t *testing.T, declared, present int) (plugin.Cluster, *unstructured.Unstructured, *k8s.Store) {
	t.Helper()
	store := k8s.NewStore(nil, "test", nil)
	deploy := healthyDeployment("default", "web")
	store.CacheUpsert(testDeploymentsGVR, "default", deploy)
	for i := range present {
		name := fmt.Sprintf("web-7d9c8-%02d", i)
		pod := crashingPod("default", name)
		// A field only the STORE's copy carries: the row holds refs, never
		// objects, so a member that came back without this was not re-fetched.
		_ = unstructured.SetNestedField(pod.Object, "live", "metadata", "resourceVersion")
		store.CacheUpsert(testPodsGVR, "default", pod)
	}
	return plugintest.NewFakeCluster(store), foldedRow(deploy, podMembers(declared)), store
}

// withSource points the row's `_source` at a specific object so a test can compare
// the drilled-into result against the exact input.
func withSource(src *unstructured.Unstructured) func(map[string]any) {
	return func(o map[string]any) { o["_source"] = src.Object }
}

func TestDrillDownReturnsSourcePluginAndObject(t *testing.T) {
	registerKinds(t, allKinds()...)

	src := drillSource()
	p, objs := New().DrillDown(nil, drillRow(withSource(src)))

	want, ok := plugin.ByGVR(testPodsGVR)
	if !ok {
		t.Fatal("premise broken: no plugin registered for /v1/pods")
	}
	if p != want {
		t.Errorf("DrillDown returned plugin %v, want the registered pods plugin %v", p, want)
	}
	if len(objs) != 1 {
		t.Fatalf("DrillDown returned %d objects, want exactly 1 (the offending resource)", len(objs))
	}
	if !reflect.DeepEqual(objs[0], src) {
		t.Errorf("drilled object = %#v, want the source object %#v", objs[0].Object, src.Object)
	}
}

// The drilled-into object's identity must come from `_source` verbatim: it is what
// every downstream affordance (YAML, describe, logs, exec, further drills) resolves
// against, and resolveSnapSourceObject matches drill sources on name+kind+apiVersion.
func TestDrillDownIdentityComesFromSourceNotDisplayFields(t *testing.T) {
	registerKinds(t, allKinds()...)

	src := drillSource()
	_, objs := New().DrillDown(nil, drillRow(withSource(src)))
	if len(objs) != 1 {
		t.Fatalf("DrillDown returned %d objects, want 1", len(objs))
	}
	got := objs[0]
	for _, tc := range []struct{ field, got, want string }{
		{"GetName", got.GetName(), src.GetName()},
		{"GetNamespace", got.GetNamespace(), src.GetNamespace()},
		{"GetKind", got.GetKind(), src.GetKind()},
		{"GetAPIVersion", got.GetAPIVersion(), src.GetAPIVersion()},
	} {
		if tc.got != tc.want {
			t.Errorf("%s() = %q, want %q", tc.field, tc.got, tc.want)
		}
	}
	// Belt and braces: the decoy values must appear nowhere in the result.
	if got.GetName() == "decoy" || got.GetNamespace() == "decoy-ns" || got.GetKind() == "Decoy" {
		t.Errorf("drilled object was re-derived from the row's display fields: %+v", got.Object)
	}
}

// The `_gvr` encoder (scan.go's fmt.Sprintf) and this decoder are two halves of one
// contract, and neither side is meaningful alone. Feed real ObjectsFor output back
// into DrillDown for every scanned kind so a change to either format breaks here.
func TestDrillDownRoundTripsEveryScannedGVR(t *testing.T) {
	registerKinds(t, allKinds()...)

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "", crashingPod("default", "api"))
	store.CacheUpsert(testDeploymentsGVR, "", degradedDeployment("default", "web"))
	store.CacheUpsert(testStatefulSetsGVR, "", degradedStatefulSet("prod", "kafka"))
	store.CacheUpsert(testDaemonSetsGVR, "", degradedDaemonSet("kube-system", "fluentd"))
	store.CacheUpsert(testNodesGVR, "", notReadyNode("node-1"))
	store.CacheUpsert(testPVCsGVR, "", lostPVC("default", "data"))

	rows := New().ObjectsFor(plugintest.NewFakeCluster(store), "")
	if len(rows) != 6 {
		t.Fatalf("ObjectsFor() returned %d rows, want 6 (%v)", len(rows), sortedRowNames(rows))
	}

	wantGVR := map[string]schema.GroupVersionResource{
		"pod.default.api.crashloop":                       testPodsGVR,
		"deployment.default.web.workload_degraded":        testDeploymentsGVR,
		"statefulset.prod.kafka.workload_degraded":        testStatefulSetsGVR,
		"daemonset.kube-system.fluentd.workload_degraded": testDaemonSetsGVR,
		"node.node-1.node_not_ready":                      testNodesGVR,
		"persistentvolumeclaim.default.data.pvc_lost":     testPVCsGVR,
	}

	p := New()
	for _, row := range rows {
		t.Run(row.GetName(), func(t *testing.T) {
			want, ok := wantGVR[row.GetName()]
			if !ok {
				t.Fatalf("unexpected row %q", row.GetName())
			}
			target, objs := p.DrillDown(plugintest.NewFakeCluster(store), row)
			if target == nil {
				t.Fatalf("DrillDown returned no plugin for _gvr %q", field(row, "_gvr"))
			}
			if target.GVR() != want {
				t.Errorf("DrillDown resolved plugin for %v, want %v", target.GVR(), want)
			}
			if len(objs) != 1 {
				t.Fatalf("DrillDown returned %d objects, want 1", len(objs))
			}
			// The row's NAME cell is the bare resource name, so it doubles as the
			// check that the right object came back.
			if got := objs[0].GetName(); got != field(row, "_resource") {
				t.Errorf("drilled object name = %q, want %q", got, field(row, "_resource"))
			}
		})
	}
}

// A `_gvr` naming a kind with no registered plugin cannot be drilled into: the row
// is still worth showing (it names what is broken), but Enter has nowhere to go.
func TestDrillDownUnregisteredGVR(t *testing.T) {
	registerKinds(t, nodes.New()) // pods deliberately absent

	if p, objs := New().DrillDown(nil, drillRow()); p != nil || objs != nil {
		t.Errorf("DrillDown() = (%v, %v), want (nil, nil)", p, objs)
	}
}

// DrillDown re-runs on every informer tick via refreshDrillDownSplit, so a
// malformed row must degrade to "no drill" and never panic — a panic there would
// take the app down repeatedly rather than once.
func TestDrillDownMalformedGVR(t *testing.T) {
	registerKinds(t, allKinds()...)

	tests := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"missing key", func(o map[string]any) { delete(o, "_gvr") }},
		{"empty string", func(o map[string]any) { o["_gvr"] = "" }},
		{"one part", func(o map[string]any) { o["_gvr"] = "pods" }},
		{"two parts", func(o map[string]any) { o["_gvr"] = "v1/pods" }},
		{"four parts", func(o map[string]any) { o["_gvr"] = "apps/v1/deployments/extra" }},
		// Not a string at all: NestedString yields "" rather than an error the
		// caller could act on, so this lands in the same bucket as a missing key.
		{"wrong type", func(o map[string]any) { o["_gvr"] = int64(7) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, objs := New().DrillDown(nil, drillRow(tc.mutate))
			if p != nil || objs != nil {
				t.Errorf("DrillDown() = (%v, %v), want (nil, nil)", p, objs)
			}
		})
	}
}

// Without a `_source` there is no resource to show. Returning a plugin plus an
// empty object would push a nav frame onto a one-row view of nothing.
func TestDrillDownMissingSource(t *testing.T) {
	registerKinds(t, allKinds()...)

	tests := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"missing key", func(o map[string]any) { delete(o, "_source") }},
		{"wrong type", func(o map[string]any) { o["_source"] = "not-an-object" }},
		{"empty object", func(o map[string]any) { o["_source"] = map[string]any{} }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, objs := New().DrillDown(nil, drillRow(tc.mutate))
			if p != nil || objs != nil {
				t.Errorf("DrillDown() = (%v, %v), want (nil, nil)", p, objs)
			}
		})
	}
}

// assertSubjectDrill asserts a drill landed on the row's SUBJECT: the
// deployments plugin and the one Deployment in `_source`. Every fallback path
// converges here, so they all assert through one helper.
func assertSubjectDrill(t *testing.T, target plugin.ResourcePlugin, objs []*unstructured.Unstructured) {
	t.Helper()
	want, ok := plugin.ByGVR(testDeploymentsGVR)
	if !ok {
		t.Fatal("premise broken: no plugin registered for apps/v1/deployments")
	}
	if target != want {
		t.Errorf("DrillDown returned plugin %v, want the subject's deployments plugin %v", target, want)
	}
	if len(objs) != 1 {
		t.Fatalf("DrillDown returned %d objects, want exactly 1 (the subject)", len(objs))
	}
	if got := objs[0].GetName(); got != "web" {
		t.Errorf("drilled object = %q, want the subject Deployment %q", got, "web")
	}
}

// Enter on a folded row must reach the MEMBERS — the pods the finding was
// actually detected on — not the workload the row is a statement about. The
// objects come back live from the store, because `_members` holds refs only and
// refreshDrillDownSplit re-runs this on every informer tick.
func TestDrillDownReturnsMembersLiveFromTheStore(t *testing.T) {
	registerKinds(t, allKinds()...)

	cl, row, store := foldedFixture(t, 3, 3)
	target, objs := New().DrillDown(cl, row)

	want, ok := plugin.ByGVR(testPodsGVR)
	if !ok {
		t.Fatal("premise broken: no plugin registered for /v1/pods")
	}
	if target != want {
		t.Errorf("DrillDown returned plugin %v, want the members' pods plugin %v", target, want)
	}
	if len(objs) != 3 {
		t.Fatalf("DrillDown returned %d objects, want all 3 members", len(objs))
	}
	for _, obj := range objs {
		// The store's pointer, not a reconstruction: same object identity AND the
		// live-only field the row could not have carried.
		if live := store.Get(testPodsGVR, "default", obj.GetName()); obj != live {
			t.Errorf("member %q was not re-fetched from the store (%p vs %p)", obj.GetName(), obj, live)
		}
		if rv := obj.GetResourceVersion(); rv != "live" {
			t.Errorf("member %q resourceVersion = %q, want the store copy's %q", obj.GetName(), rv, "live")
		}
	}
	got := []string{objs[0].GetName(), objs[1].GetName(), objs[2].GetName()}
	want3 := []string{"web-7d9c8-00", "web-7d9c8-01", "web-7d9c8-02"}
	if !slices.Equal(got, want3) {
		t.Errorf("member names = %v, want %v in the stored order", got, want3)
	}
}

// The reason `_members` is uncapped: a 50-replica fan-out is exactly the case
// the fold exists for, and Enter has to reach every one of the fifty. A cap
// anywhere but Describe's printed list would silently hide members here.
func TestDrillDownReachesEveryMemberOfALargeFanOut(t *testing.T) {
	registerKinds(t, allKinds()...)

	cl, row, _ := foldedFixture(t, 50, 50)
	target, objs := New().DrillDown(cl, row)
	if target == nil {
		t.Fatal("DrillDown returned no plugin for a 50-member row")
	}
	if len(objs) != 50 {
		t.Fatalf("DrillDown returned %d objects, want all 50 members", len(objs))
	}
	seen := map[string]bool{}
	for _, obj := range objs {
		seen[obj.GetName()] = true
	}
	if len(seen) != 50 {
		t.Errorf("DrillDown returned %d distinct members, want 50", len(seen))
	}
}

// An unfolded row — a standalone pod, a workload reported degraded on its own —
// has no members, and Enter must open the subject exactly as it did before the
// fold existed.
func TestDrillDownUnfoldedRowReturnsTheSubject(t *testing.T) {
	registerKinds(t, allKinds()...)

	cl, row, _ := foldedFixture(t, 0, 0)
	if got := rowCount(t, row); got != 0 {
		t.Fatalf("premise broken: fixture _count = %d, want 0", got)
	}
	target, objs := New().DrillDown(cl, row)
	assertSubjectDrill(t, target, objs)
}

// Members of DIFFERENT kinds fold together whenever they resolve to the same
// subject and category (a StatefulSet's pod and its PVC, say) — group.go says so
// explicitly. There is no single child plugin to hand such a list to, so the
// drill falls back to the subject rather than picking one kind arbitrarily.
func TestDrillDownHeterogeneousMembersFallsBackToTheSubject(t *testing.T) {
	registerKinds(t, allKinds()...)

	store := k8s.NewStore(nil, "test", nil)
	deploy := healthyDeployment("default", "web")
	store.CacheUpsert(testDeploymentsGVR, "default", deploy)
	store.CacheUpsert(testPodsGVR, "default", crashingPod("default", "web-7d9c8-00"))
	store.CacheUpsert(testPVCsGVR, "default", lostPVC("default", "data"))

	row := foldedRow(deploy, []any{
		memberEntry(testPodsGVR, "default", "web-7d9c8-00"),
		memberEntry(testPVCsGVR, "default", "data"),
	})
	target, objs := New().DrillDown(plugintest.NewFakeCluster(store), row)
	assertSubjectDrill(t, target, objs)
}

// A member deleted between the scan that built the row and the Enter that reads
// it is simply absent from the child view — never a nil entry (which the child
// list would panic on) and never an empty object (which would render a blank row
// claiming the pod still exists).
func TestDrillDownSkipsVanishedMembers(t *testing.T) {
	registerKinds(t, allKinds()...)

	cl, row, _ := foldedFixture(t, 3, 2) // three declared, two still cached
	target, objs := New().DrillDown(cl, row)
	if target == nil {
		t.Fatal("DrillDown returned no plugin")
	}
	if len(objs) != 2 {
		t.Fatalf("DrillDown returned %d objects, want the 2 surviving members", len(objs))
	}
	for i, obj := range objs {
		if obj == nil {
			t.Fatalf("object %d is nil", i)
		}
		if len(obj.Object) == 0 {
			t.Errorf("object %d is empty, want a real cached pod", i)
		}
	}
}

// If every member has vanished the fold has nothing left to show, and an empty
// child view is strictly worse than no drill: the subject is still real and still
// broken.
func TestDrillDownAllMembersVanishedFallsBackToTheSubject(t *testing.T) {
	registerKinds(t, allKinds()...)

	cl, row, _ := foldedFixture(t, 3, 0)
	target, objs := New().DrillDown(cl, row)
	assertSubjectDrill(t, target, objs)
}

// refreshDrillDownSplit re-runs DrillDown on every informer tick, so every way a
// `_members` list can be wrong must degrade to the subject rather than panic or
// drill into a partial set.
func TestDrillDownMalformedMembersFallsBackToTheSubject(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"wrong type", func(o map[string]any) { o["_members"] = "not-a-list" }},
		{"entry is not a map", func(o map[string]any) { o["_members"] = []any{"web-7d9c8-00"} }},
		{"missing gvr key", func(o map[string]any) {
			o["_members"] = []any{map[string]any{"namespace": "default", "name": "web-7d9c8-00"}}
		}},
		{"unparseable gvr", func(o map[string]any) {
			o["_members"] = []any{map[string]any{"gvr": "v1/pods", "namespace": "default", "name": "web-7d9c8-00"}}
		}},
		{"gvr is not a string", func(o map[string]any) {
			o["_members"] = []any{map[string]any{"gvr": int64(7), "namespace": "default", "name": "web-7d9c8-00"}}
		}},
		{"missing name", func(o map[string]any) {
			o["_members"] = []any{map[string]any{"gvr": "/v1/pods", "namespace": "default"}}
		}},
		// One bad entry discards the whole list: drilling into the survivors would
		// silently present a subset as if it were everything.
		{"one bad entry among good ones", func(o map[string]any) {
			o["_members"] = []any{
				memberEntry(testPodsGVR, "default", "web-7d9c8-00"),
				map[string]any{"gvr": "nonsense"},
			}
		}},
		// A real ref to a kind aku has no plugin for: nothing to hand the child
		// view to.
		{"member kind has no plugin", func(o map[string]any) {
			o["_members"] = []any{memberEntry(
				schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "rollouts"},
				"default", "web")}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			registerKinds(t, allKinds()...)
			cl, _, _ := foldedFixture(t, 1, 1)
			deploy := healthyDeployment("default", "web")
			target, objs := New().DrillDown(cl, foldedRow(deploy, podMembers(1), tc.mutate))
			assertSubjectDrill(t, target, objs)
		})
	}
}

// Members are re-fetched from the store and nowhere else, so a drill with no
// store to read has to fall back to the subject — which is self-contained in
// `_source` and needs no cluster at all.
func TestDrillDownWithoutAStoreFallsBackToTheSubject(t *testing.T) {
	registerKinds(t, allKinds()...)

	deploy := healthyDeployment("default", "web")
	row := foldedRow(deploy, podMembers(3))
	for _, tc := range []struct {
		name string
		cl   plugin.Cluster
	}{
		{"nil cluster", nil},
		{"storeless cluster", plugintest.NewFakeCluster(nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, objs := New().DrillDown(tc.cl, row)
			assertSubjectDrill(t, target, objs)
		})
	}
}

// `y` on an issue row must show the offending resource, not the synthetic wrapper
// aku built to display it.
func TestYAMLRendersSourceNotWrapper(t *testing.T) {
	src := drillSource()
	content, err := New().YAML(drillRow(withSource(src)))
	if err != nil {
		t.Fatalf("YAML() error = %v", err)
	}
	for _, want := range []string{"name: api-7f9c8", "namespace: default", "kind: Pod", "containerStatuses"} {
		if !strings.Contains(content.Raw, want) {
			t.Errorf("YAML output is missing source content %q:\n%s", want, content.Raw)
		}
	}
	// None of the synthetic fields — nor the composite row name — may leak.
	for _, unwanted := range []string{"_source", "_severity", "_gvr", "_kind", "_resource", "_reason", "decoy"} {
		if strings.Contains(content.Raw, unwanted) {
			t.Errorf("YAML output contains synthetic field %q:\n%s", unwanted, content.Raw)
		}
	}
	// Routed through plugin.MarshalYAML, so managedFields is stripped...
	if strings.Contains(content.Raw, "managedFields") {
		t.Errorf("YAML output contains managedFields:\n%s", content.Raw)
	}
	// ...from a DeepCopy. `_source` aliases the informer cache, so stripping in
	// place would silently delete a field from the live cached object.
	if _, found, _ := unstructured.NestedSlice(src.Object, "metadata", "managedFields"); !found {
		t.Error("YAML() mutated the source object: managedFields was stripped in place")
	}
}

func TestYAMLMissingSource(t *testing.T) {
	content, err := New().YAML(drillRow(func(o map[string]any) { delete(o, "_source") }))
	if err == nil && content.Raw != "" {
		t.Errorf("YAML() = %q with no error, want an error or empty content", content.Raw)
	}
	if strings.Contains(content.Raw, "_severity") {
		t.Errorf("YAML() dumped the synthetic wrapper:\n%s", content.Raw)
	}
}

// On a FOLDED row `y` shows the subject — the workload the row is a statement
// about — and never a member: the members are refs, and picking one of fifty to
// serialise would be an arbitrary answer to "show me this row".
func TestYAMLRendersTheSubjectOfAFoldedRow(t *testing.T) {
	subject := healthyDeployment("default", "web")
	if err := unstructured.SetNestedSlice(subject.Object,
		[]any{map[string]any{"manager": "kubectl", "operation": "Update"}},
		"metadata", "managedFields"); err != nil {
		t.Fatalf("fixture setup: %v", err)
	}

	content, err := New().YAML(foldedRow(subject, podMembers(3)))
	if err != nil {
		t.Fatalf("YAML() error = %v", err)
	}
	for _, want := range []string{"name: web", "kind: Deployment", "namespace: default"} {
		if !strings.Contains(content.Raw, want) {
			t.Errorf("YAML output is missing subject content %q:\n%s", want, content.Raw)
		}
	}
	// No synthetic keys, and no member leaking in from the fold.
	for _, unwanted := range []string{"_source", "_members", "_count", "_category", "_severity", "web-7d9c8-00"} {
		if strings.Contains(content.Raw, unwanted) {
			t.Errorf("YAML output contains %q:\n%s", unwanted, content.Raw)
		}
	}
	if strings.Contains(content.Raw, "managedFields") {
		t.Errorf("YAML output contains managedFields:\n%s", content.Raw)
	}
	// `_source` aliases the informer cache, so the strip must have happened on a
	// DeepCopy — plugin.MarshalYAML's, not in place.
	if _, found, _ := unstructured.NestedSlice(subject.Object, "metadata", "managedFields"); !found {
		t.Error("YAML() mutated the cached subject: managedFields was stripped in place")
	}
}

// withRowCreated stamps a creationTimestamp on the ROW rather than on `_source`.
// That is where the header's Age comes from — the scan copies the source's
// timestamp across precisely so the row can be aged without unpacking `_source`.
func withRowCreated(ts string) func(map[string]any) {
	return func(o map[string]any) {
		o["metadata"].(map[string]any)["creationTimestamp"] = ts
	}
}

// headerField reads the value of the first "Key:" line in raw.
//
// First match is deliberate: the issue header comes first, and the delegated
// describe below it repeats keys of its own (a pod's describe has its own
// Namespace), so anything but first-match would read the wrong block.
func headerField(t *testing.T, raw, key string) string {
	t.Helper()
	for line := range strings.SplitSeq(raw, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if ok && strings.TrimSpace(k) == key {
			return strings.TrimSpace(v)
		}
	}
	t.Errorf("no %q line in describe output:\n%s", key, raw)
	return ""
}

// memberLines returns the member entries printed under the "Members:" section,
// stopping at the "showing N of M" line or at the blank line that separates the
// header block from the delegated body.
func memberLines(t *testing.T, raw string) []string {
	t.Helper()
	var out []string
	inSection := false
	for line := range strings.SplitSeq(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "Members:" {
			inSection = true
			continue
		}
		if !inSection {
			continue
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "showing ") {
			break
		}
		out = append(out, trimmed)
	}
	return out
}

// headerOnly asserts the output is the issue header and nothing else: no member
// list, no delegated body, and no dangling separator line before either.
//
// wantLines is a parameter because the header is variable-length: Namespace is
// emitted only for a namespaced row, and Category/Count/Message only when the row
// has one — so a namespaced health-synthesis finding has seven lines and a
// cluster-scoped one (a Node) has six.
func headerOnly(t *testing.T, content render.Content, wantLines int) {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(content.Raw, "\n"), "\n")
	if len(lines) != wantLines {
		t.Errorf("describe output has %d lines, want the %d header lines alone:\n%s", len(lines), wantLines, content.Raw)
	}
}

// The header describes the *issue*, so every field comes off the row — not out of
// `_source`. drillRow's display fields all name a decoy that exists nowhere, so an
// implementation reading through to the source object fails here.
func TestDescribeHeaderFields(t *testing.T) {
	registerKinds(t) // empty registry: no delegation, header alone

	created := time.Now().Add(-3 * time.Hour).UTC().Format(time.RFC3339)
	content, err := New().Describe(context.Background(), drillRow(withRowCreated(created)))
	if err != nil {
		t.Fatalf("Describe() error = %v", err)
	}
	for key, want := range map[string]string{
		"Severity":  "Error",
		"Category":  "crashloop",
		"Kind":      "Decoy",
		"Resource":  "decoy",
		"Namespace": "decoy-ns",
		"Reason":    "CrashLoopBackOff",
		"Age":       "3h",
	} {
		if got := headerField(t, content.Raw, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	headerOnly(t, content, 7)
	if strip := ansi.Strip(content.Display); strip != content.Raw {
		t.Errorf("strip invariant broken:\nstripped: %q\nraw:      %q", strip, content.Raw)
	}
}

// A cluster-scoped finding (a Node row, which carries no metadata.namespace) must
// omit the Namespace line entirely rather than render a bare "Namespace:" with
// nothing after it — render.Builder.KV always appends, so the guard is the only
// thing preventing that. The nodes plugin's own Describe emits no Namespace line
// either.
func TestDescribeClusterScopedRowOmitsNamespace(t *testing.T) {
	registerKinds(t) // empty registry: no delegation, header alone

	row := drillRow(func(o map[string]any) {
		o["metadata"] = map[string]any{"name": "node.node-1"}
		o["_kind"] = "Node"
		o["_resource"] = "node-1"
		o["_reason"] = "NotReady"
	})
	content, err := New().Describe(context.Background(), row)
	if err != nil {
		t.Fatalf("Describe() error = %v", err)
	}
	if strings.Contains(content.Raw, "Namespace") {
		t.Errorf("cluster-scoped header contains a Namespace line:\n%s", content.Raw)
	}
	// The rest of the header is unaffected.
	for key, want := range map[string]string{
		"Severity": "Error",
		"Category": "crashloop",
		"Kind":     "Node",
		"Resource": "node-1",
		"Reason":   "NotReady",
	} {
		if got := headerField(t, content.Raw, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	headerOnly(t, content, 6)
	if strip := ansi.Strip(content.Display); strip != content.Raw {
		t.Errorf("strip invariant broken:\nstripped: %q\nraw:      %q", strip, content.Raw)
	}
}

// The point of the whole method: `d` on an issue row must show the real resource's
// describe under the header, so a crashlooping pod's detail is one keypress away
// rather than a drill-down away.
func TestDescribeAppendsSourceDescribe(t *testing.T) {
	registerKinds(t, allKinds()...)

	src := drillSource()
	content, err := New().Describe(context.Background(), drillRow(withSource(src)))
	if err != nil {
		t.Fatalf("Describe() error = %v", err)
	}

	// The header is still first...
	if got := headerField(t, content.Raw, "Severity"); got != "Error" {
		t.Errorf("Severity = %q, want %q", got, "Error")
	}
	// ...and the delegated output is the pods plugin's own, verbatim.
	target, ok := plugin.ByGVR(testPodsGVR)
	if !ok {
		t.Fatal("premise broken: no plugin registered for /v1/pods")
	}
	want, err := target.Describe(context.Background(), src)
	if err != nil {
		t.Fatalf("pods Describe() error = %v", err)
	}
	if want.Raw == "" {
		t.Fatal("premise broken: pods Describe returned nothing to append")
	}
	if !strings.Contains(content.Raw, want.Raw) {
		t.Errorf("describe output does not contain the source describe:\n--- got ---\n%s\n--- want appended ---\n%s", content.Raw, want.Raw)
	}
	if strip := ansi.Strip(content.Display); strip != content.Raw {
		t.Errorf("strip invariant broken:\nstripped: %q\nraw:      %q", strip, content.Raw)
	}
}

// delegatingPlugin stands in for a source plugin whose describe succeeds, recording
// the context it was handed so the caller's deadline can be shown to reach it.
type delegatingPlugin struct {
	barePlugin
	gotCtx context.Context
}

func (d *delegatingPlugin) Describe(ctx context.Context, _ *unstructured.Unstructured) (render.Content, error) {
	d.gotCtx = ctx
	return render.NewBuilder().KV(render.LEVEL_0, "Delegated", "yes").Build(), nil
}

// The delegated call must run on the caller's context: the app describes under an
// APITimeout-bounded context, and a source plugin that reaches the API (or is
// cancelled when the panel closes) has to inherit it.
func TestDescribeThreadsContextToSource(t *testing.T) {
	target := &delegatingPlugin{barePlugin: barePlugin{gvr: testPodsGVR}}
	registerKinds(t, target)

	type ctxKey struct{}
	ctx := context.WithValue(context.Background(), ctxKey{}, "sentinel")
	content, err := New().Describe(ctx, drillRow())
	if err != nil {
		t.Fatalf("Describe() error = %v", err)
	}
	if target.gotCtx == nil {
		t.Fatal("source Describe was never called")
	}
	if got := target.gotCtx.Value(ctxKey{}); got != "sentinel" {
		t.Errorf("source Describe received ctx value %v, want %q", got, "sentinel")
	}
	if !strings.Contains(content.Raw, "Delegated") {
		t.Errorf("delegated content missing from output:\n%s", content.Raw)
	}
}

// A row aku cannot follow back to a plugin still deserves its header: a detail panel
// that renders nothing is strictly worse than one that renders what it knows.
func TestDescribeUnresolvableGVRYieldsHeaderOnly(t *testing.T) {
	tests := []struct {
		name     string
		register []plugin.ResourcePlugin
		mutate   []func(map[string]any)
	}{
		{"unregistered gvr", []plugin.ResourcePlugin{nodes.New()}, nil},
		{"missing key", allKinds(), []func(map[string]any){func(o map[string]any) { delete(o, "_gvr") }}},
		{"malformed gvr", allKinds(), []func(map[string]any){func(o map[string]any) { o["_gvr"] = "v1/pods" }}},
		{"wrong type", allKinds(), []func(map[string]any){func(o map[string]any) { o["_gvr"] = int64(7) }}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			registerKinds(t, tc.register...)
			content, err := New().Describe(context.Background(), drillRow(tc.mutate...))
			if err != nil {
				t.Fatalf("Describe() error = %v, want nil", err)
			}
			if got := headerField(t, content.Raw, "Reason"); got != "CrashLoopBackOff" {
				t.Errorf("Reason = %q, want %q", got, "CrashLoopBackOff")
			}
			headerOnly(t, content, 7)
		})
	}
}

// Same for a row with nothing behind it: header, no error, no attempt to describe an
// empty object (which would render a misleading skeleton of the real kind).
func TestDescribeMissingSourceYieldsHeaderOnly(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"missing key", func(o map[string]any) { delete(o, "_source") }},
		{"wrong type", func(o map[string]any) { o["_source"] = "not-an-object" }},
		{"empty object", func(o map[string]any) { o["_source"] = map[string]any{} }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			registerKinds(t, allKinds()...)
			content, err := New().Describe(context.Background(), drillRow(tc.mutate))
			if err != nil {
				t.Fatalf("Describe() error = %v, want nil", err)
			}
			headerOnly(t, content, 7)
		})
	}
}

// erroringPlugin is a source plugin whose describe always fails — a decode error on
// a malformed cached object, say.
type erroringPlugin struct {
	barePlugin
}

func (e *erroringPlugin) Describe(_ context.Context, _ *unstructured.Unstructured) (render.Content, error) {
	return render.Content{}, errors.New("source describe exploded")
}

// A failing source describe costs the delegated body, not the panel: the header is
// returned with a nil error rather than surfacing the source's failure as the issue
// view's own.
func TestDescribeSourceErrorYieldsHeaderOnly(t *testing.T) {
	registerKinds(t, &erroringPlugin{barePlugin{gvr: testPodsGVR}})

	content, err := New().Describe(context.Background(), drillRow())
	if err != nil {
		t.Fatalf("Describe() error = %v, want nil", err)
	}
	if strings.Contains(content.Raw, "exploded") {
		t.Errorf("source error leaked into the panel:\n%s", content.Raw)
	}
	headerOnly(t, content, 7)
}

// A source plugin that succeeds with nothing to say must not leave a dangling
// separator line under the header.
func TestDescribeEmptySourceDescribeYieldsHeaderOnly(t *testing.T) {
	registerKinds(t, &barePlugin{gvr: testPodsGVR}) // Describe returns empty content, nil error

	content, err := New().Describe(context.Background(), drillRow())
	if err != nil {
		t.Fatalf("Describe() error = %v, want nil", err)
	}
	headerOnly(t, content, 7)
}

// The header of a FOLDED row carries the three fields the fold adds: the
// Category the identity hashes over, the Message a detector finding uses to name
// what is missing, and the Count that says how many resources the one row stands
// for.
func TestDescribeFoldedHeaderIncludesCategoryCountAndMessage(t *testing.T) {
	registerKinds(t) // empty registry: no delegation, header plus member list

	subject := healthyDeployment("default", "web")
	content, err := New().Describe(context.Background(), foldedRow(subject, podMembers(3)))
	if err != nil {
		t.Fatalf("Describe() error = %v", err)
	}
	for key, want := range map[string]string{
		"Severity": "Error",
		"Category": "crashloop",
		"Kind":     "Deployment",
		"Resource": "web",
		"Count":    "3",
		"Reason":   "CrashLoopBackOff",
		"Message":  `imagePullSecret "regcred" not found`,
	} {
		if got := headerField(t, content.Raw, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if strip := ansi.Strip(content.Display); strip != content.Raw {
		t.Errorf("strip invariant broken:\nstripped: %q\nraw:      %q", strip, content.Raw)
	}
}

// The three folded fields are omitted rather than rendered blank when the row has
// none — the same rule the Namespace line already follows. A health-synthesis row
// has no message and no fan-out, and "Count: 0" plus a bare "Message:" would be
// two lines of noise on the common case.
func TestDescribeOmitsEmptyCategoryMessageAndZeroCount(t *testing.T) {
	registerKinds(t) // empty registry: header alone

	subject := healthyDeployment("default", "web")
	row := foldedRow(subject, nil,
		withField("_category", ""),
		withField("_message", ""))
	content, err := New().Describe(context.Background(), row)
	if err != nil {
		t.Fatalf("Describe() error = %v", err)
	}
	for _, unwanted := range []string{"Category", "Message", "Count", "Members"} {
		if strings.Contains(content.Raw, unwanted) {
			t.Errorf("header contains a %q line for an unfolded row:\n%s", unwanted, content.Raw)
		}
	}
	// Severity, Kind, Resource, Namespace, Reason, Age.
	headerOnly(t, content, 6)
}

// The member CAP lives here and only here: `_members` is uncapped so DrillDown can
// reach every one, and a detail panel is the one place a fifty-line list is worse
// than a summary.
func TestDescribeCapsThePrintedMemberList(t *testing.T) {
	registerKinds(t) // empty registry: names fall back to the GVR's resource

	subject := healthyDeployment("default", "web")
	content, err := New().Describe(context.Background(), foldedRow(subject, podMembers(50)))
	if err != nil {
		t.Fatalf("Describe() error = %v", err)
	}
	lines := memberLines(t, content.Raw)
	if len(lines) != 10 {
		t.Fatalf("printed %d members, want the cap of 10:\n%s", len(lines), content.Raw)
	}
	if !strings.Contains(content.Raw, "showing 10 of 50") {
		t.Errorf("truncated member list has no \"showing 10 of 50\" line:\n%s", content.Raw)
	}
	// The stored order is the fold's, and the printed prefix must preserve it.
	if got, want := lines[0], "pods/default/web-7d9c8-00"; got != want {
		t.Errorf("first member line = %q, want %q", got, want)
	}
	if got, want := lines[9], "pods/default/web-7d9c8-09"; got != want {
		t.Errorf("tenth member line = %q, want %q", got, want)
	}
	if strip := ansi.Strip(content.Display); strip != content.Raw {
		t.Errorf("strip invariant broken:\nstripped: %q\nraw:      %q", strip, content.Raw)
	}
}

// At or below the cap the list is complete, so the "showing" line would be a lie
// about truncation that did not happen.
func TestDescribeListsEveryMemberAtTheCap(t *testing.T) {
	registerKinds(t)

	subject := healthyDeployment("default", "web")
	content, err := New().Describe(context.Background(), foldedRow(subject, podMembers(10)))
	if err != nil {
		t.Fatalf("Describe() error = %v", err)
	}
	if got := len(memberLines(t, content.Raw)); got != 10 {
		t.Errorf("printed %d members, want all 10:\n%s", got, content.Raw)
	}
	if strings.Contains(content.Raw, "showing ") {
		t.Errorf("an untruncated list must not claim truncation:\n%s", content.Raw)
	}
}

// A member's kind is resolved from its GVR — through the registry, else through the
// GVR's own resource — because `_members` stores {gvr, namespace, name} and no kind
// at all. A cluster-scoped member drops the namespace segment rather than printing
// an empty one.
func TestDescribeMemberLabelsResolveKindFromTheGVR(t *testing.T) {
	registerKinds(t, allKinds()...)

	subject := healthyDeployment("default", "web")
	row := foldedRow(subject, []any{
		memberEntry(testPodsGVR, "default", "api"),
		memberEntry(testNodesGVR, "", "node-1"),
		// No plugin registered for this kind: the resource name is the fallback.
		memberEntry(schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "rollouts"},
			"default", "web"),
	})
	content, err := New().Describe(context.Background(), row)
	if err != nil {
		t.Fatalf("Describe() error = %v", err)
	}
	want := []string{"pods/default/api", "nodes/node-1", "rollouts/default/web"}
	if got := memberLines(t, content.Raw); !slices.Equal(got, want) {
		t.Errorf("member lines = %v, want %v", got, want)
	}
}

// A malformed `_members` costs the section, not the panel: Describe runs on a row
// that may not have come from ObjectsFor at all.
func TestDescribeMalformedMembersOmitsTheSection(t *testing.T) {
	registerKinds(t)

	subject := healthyDeployment("default", "web")
	row := foldedRow(subject, nil, withField("_members", "not-a-list"), withField("_count", int64(3)))
	content, err := New().Describe(context.Background(), row)
	if err != nil {
		t.Fatalf("Describe() error = %v, want nil", err)
	}
	if strings.Contains(content.Raw, "Members") {
		t.Errorf("malformed _members produced a section:\n%s", content.Raw)
	}
}

// The events the app appends under the delegated describe are matched by
// (Kind, name, namespace), so the subject must be the SOURCE object's GVR and its
// bare name. drillRow's display fields all name a decoy and its row name is the
// composite, so an implementation reading either fails here rather than merely
// matching the wrong events.
//
// No registry lookup is involved: unlike DrillDown, this resolves an identity
// rather than a plugin, so an unregistered kind still has events worth showing.
func TestEventSubjectReturnsSourceGVRAndBareName(t *testing.T) {
	registerKinds(t) // empty registry: resolution must not depend on it

	gvr, name, ok := New().EventSubject(drillRow())
	if !ok {
		t.Fatal("EventSubject() ok = false, want true for a well-formed row")
	}
	if gvr != testPodsGVR {
		t.Errorf("EventSubject() gvr = %v, want %v", gvr, testPodsGVR)
	}
	if name != "api-7f9c8" {
		t.Errorf("EventSubject() name = %q, want the source object's bare name %q", name, "api-7f9c8")
	}
	// Explicitly: neither the composite row name nor a display cell.
	if name == "pod.decoy-ns.decoy" || name == "decoy" {
		t.Errorf("EventSubject() name came from the row, not `_source`: %q", name)
	}
}

// On a folded row the events worth showing are the SUBJECT's — the row is a
// statement about the workload, and the panel above them describes the workload.
// Nothing here may reach into `_members`: fifty pods have fifty event streams and
// no single one of them is the row's.
func TestEventSubjectNamesTheSubjectNotAMember(t *testing.T) {
	registerKinds(t) // empty registry: resolution must not depend on it

	subject := healthyDeployment("default", "web")
	gvr, name, ok := New().EventSubject(foldedRow(subject, podMembers(3)))
	if !ok {
		t.Fatal("EventSubject() ok = false, want true for a well-formed folded row")
	}
	if gvr != testDeploymentsGVR {
		t.Errorf("EventSubject() gvr = %v, want the subject's %v", gvr, testDeploymentsGVR)
	}
	if name != "web" {
		t.Errorf("EventSubject() name = %q, want the subject's bare name %q", name, "web")
	}
}

// A row whose subject cannot be determined reports false, leaving the app on its
// existing path (the row's own GVR/name, which for the queue resolves no Kind and
// so appends nothing) rather than matching events against a half-decoded identity.
func TestEventSubjectUnresolvableRow(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"gvr missing key", func(o map[string]any) { delete(o, "_gvr") }},
		{"gvr empty string", func(o map[string]any) { o["_gvr"] = "" }},
		{"gvr two parts", func(o map[string]any) { o["_gvr"] = "v1/pods" }},
		{"gvr wrong type", func(o map[string]any) { o["_gvr"] = int64(7) }},
		{"source missing key", func(o map[string]any) { delete(o, "_source") }},
		{"source wrong type", func(o map[string]any) { o["_source"] = "not-an-object" }},
		{"source empty object", func(o map[string]any) { o["_source"] = map[string]any{} }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gvr, name, ok := New().EventSubject(drillRow(tc.mutate))
			if ok {
				t.Fatalf("EventSubject() ok = true, want false (got %v, %q)", gvr, name)
			}
			if gvr != (schema.GroupVersionResource{}) || name != "" {
				t.Errorf("EventSubject() returned (%v, %q) alongside ok=false, want zero values", gvr, name)
			}
		})
	}
}
