package all

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/aohoyd/aku/internal/k8s"
	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugin/plugintest"
	"github.com/aohoyd/aku/internal/plugins/deployments"
	"github.com/aohoyd/aku/internal/plugins/jobs"
	"github.com/aohoyd/aku/internal/plugins/pods"
	"github.com/aohoyd/aku/internal/plugins/services"
	"github.com/charmbracelet/x/ansi"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Restated as literals rather than read off the kinds table, so a typo in the
// table is a test failure and not an invisible agreement.
var (
	testPodsGVR        = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
	testServicesGVR    = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "services"}
	testDeploymentsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	testReplicaSetsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	testJobsGVR        = schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
)

const testCreated = "2026-08-17T10:00:00Z"

// The view resolves every cell through the global plugin registry, so each test
// declares exactly which plugins exist. Reset before AND after keeps the shared
// registry deterministic per test.
func registerKinds(t *testing.T, plugins ...plugin.ResourcePlugin) {
	t.Helper()
	plugin.Reset()
	t.Cleanup(plugin.Reset)
	for _, p := range plugins {
		plugin.Register(p)
	}
}

func objMeta(ns, name string) map[string]any {
	return map[string]any{"name": name, "namespace": ns, "creationTimestamp": testCreated, "uid": "uid-" + ns + "-" + name}
}

func runningPod(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   objMeta(ns, name),
		"spec":       map[string]any{"containers": []any{map[string]any{"name": "main"}}},
		"status": map[string]any{
			"phase": "Running",
			"containerStatuses": []any{map[string]any{
				"name":  "main",
				"ready": true,
				"state": map[string]any{"running": map[string]any{}},
			}},
		},
	}}
}

func crashingPod(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   objMeta(ns, name),
		"spec":       map[string]any{"containers": []any{map[string]any{"name": "main"}}},
		"status": map[string]any{
			"phase": "Running",
			"containerStatuses": []any{map[string]any{
				"name":  "main",
				"ready": false,
				"state": map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}},
			}},
		},
	}}
}

func deployment(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   objMeta(ns, name),
		"spec":       map[string]any{"replicas": int64(3)},
		"status":     map[string]any{"readyReplicas": int64(3)},
	}}
}

func service(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata":   objMeta(ns, name),
		"spec":       map[string]any{"type": "ClusterIP", "clusterIP": "10.0.0.1"},
	}}
}

func job(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata":   objMeta(ns, name),
		"spec":       map[string]any{"completions": int64(1)},
		"status":     map[string]any{"succeeded": int64(1)},
	}}
}

func rowNames(rows []*unstructured.Unstructured) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.GetName())
	}
	slices.Sort(out)
	return out
}

func findRow(t *testing.T, rows []*unstructured.Unstructured, name string) *unstructured.Unstructured {
	t.Helper()
	for _, r := range rows {
		if r.GetName() == name {
			return r
		}
	}
	t.Fatalf("no row named %q in %v", name, rowNames(rows))
	return nil
}

func TestObjectsForListsEveryRegisteredKind(t *testing.T) {
	registerKinds(t, pods.New(), services.New(), deployments.New(), jobs.New())

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "", runningPod("default", "api"))
	store.CacheUpsert(testServicesGVR, "", service("default", "api"))
	store.CacheUpsert(testDeploymentsGVR, "", deployment("prod", "web"))
	store.CacheUpsert(testJobsGVR, "", job("default", "migrate"))

	rows := New().ObjectsFor(plugintest.NewFakeCluster(store), "")
	want := []string{
		"deployment.prod.web",
		"job.default.migrate",
		"pod.default.api",
		"service.default.api",
	}
	if got := rowNames(rows); !slices.Equal(got, want) {
		t.Fatalf("row names = %v, want %v", got, want)
	}

	// Whole row shape, on one row.
	r := findRow(t, rows, "pod.default.api")
	if r.GetNamespace() != "default" {
		t.Errorf("namespace = %q, want default", r.GetNamespace())
	}
	if ts := r.GetCreationTimestamp(); ts.IsZero() {
		t.Error("creationTimestamp not copied onto row")
	}
	// Multi-selection is keyed by uid; a row without one can never be selected.
	if got := string(r.GetUID()); got != "uid-default-api" {
		t.Errorf("uid = %q, want the source's uid copied onto the row", got)
	}
	if got := field(r, "_gvr"); got != "/v1/pods" {
		t.Errorf("_gvr = %q, want /v1/pods", got)
	}
	cells := New().Row(r)
	cells[2] = ansi.Strip(cells[2]) // pods colour their STATUS cell
	if want := []string{"Pod", "api", "Running"}; !slices.Equal(cells[:3], want) {
		t.Errorf("Row() = %v, want prefix %v", cells, want)
	}
}

// A pod and a service may share a name in one namespace, and two namespaces may
// each hold a pod of one name — every row name must stay distinct, since
// drill-down resolution matches on it alone.
func TestRowNamesDistinctAcrossKindsAndNamespaces(t *testing.T) {
	registerKinds(t, pods.New(), services.New())

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "", runningPod("a", "api"))
	store.CacheUpsert(testPodsGVR, "", runningPod("b", "api"))
	store.CacheUpsert(testServicesGVR, "", service("a", "api"))

	rows := New().ObjectsFor(plugintest.NewFakeCluster(store), "")
	names := rowNames(rows)
	if len(names) != 3 || len(slices.Compact(slices.Clone(names))) != 3 {
		t.Fatalf("row names not distinct: %v", names)
	}
}

// STATUS is the owning plugin's STATUS cell, else READY, else COMPLETIONS, else
// blank — read through Columns()/Row(), not through any per-kind knowledge.
func TestStatusCellPerKind(t *testing.T) {
	registerKinds(t, pods.New(), services.New(), deployments.New(), jobs.New())

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "", crashingPod("default", "api"))
	store.CacheUpsert(testServicesGVR, "", service("default", "api"))
	store.CacheUpsert(testDeploymentsGVR, "", deployment("default", "web"))
	store.CacheUpsert(testJobsGVR, "", job("default", "migrate"))

	rows := New().ObjectsFor(plugintest.NewFakeCluster(store), "")
	for row, want := range map[string]string{
		"pod.default.api":        "CrashLoopBackOff",
		"deployment.default.web": "3/3",
		"job.default.migrate":    "1/1",
		"service.default.api":    "",
	} {
		if got := ansi.Strip(field(findRow(t, rows, row), "_status")); got != want {
			t.Errorf("%s: _status = %q, want %q", row, got, want)
		}
	}
}

// A kind with no registered plugin is skipped before Subscribe: no row (nothing
// could render or drill into it) and no watch.
//
// On a nil-client store Subscribe registers no informer (so IsSubscribed is
// useless here) but it does create the cache bucket, and List returns nil for a
// bucket that was never created versus a non-nil empty slice for one that was —
// that is the observable difference between "subscribed" and "skipped".
func TestObjectsForSkipsUnregisteredKinds(t *testing.T) {
	registerKinds(t, pods.New())

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testDeploymentsGVR, "", deployment("default", "web"))

	rows := New().ObjectsFor(plugintest.NewFakeCluster(store), "")
	if len(rows) != 0 {
		t.Fatalf("rows = %v, want none (deployments has no registered plugin)", rowNames(rows))
	}
	if store.List(testPodsGVR, "") == nil {
		t.Error("pods bucket not subscribed (registered kind)")
	}
	if store.List(testServicesGVR, "") != nil {
		t.Error("services bucket subscribed despite no registered plugin")
	}
}

// A namespaced pane reads its own bucket, not the all-namespaces one.
func TestObjectsForNamespacedPane(t *testing.T) {
	registerKinds(t, pods.New())

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", runningPod("default", "api"))
	store.CacheUpsert(testPodsGVR, "", runningPod("other", "api"))

	rows := New().ObjectsFor(plugintest.NewFakeCluster(store), "default")
	if got := rowNames(rows); !slices.Equal(got, []string{"pod.default.api"}) {
		t.Fatalf("row names = %v, want only the default-namespace pod", got)
	}
}

// nil (no store) vs. non-nil empty (nothing there) is the contract
// refreshClusterPopulatingSplits branches on.
func TestObjectsForNilVersusEmpty(t *testing.T) {
	registerKinds(t, pods.New())

	if rows := New().ObjectsFor(nil, ""); rows != nil {
		t.Errorf("nil cluster: got %v, want nil", rows)
	}
	if rows := New().ObjectsFor(plugintest.NewFakeCluster(nil), ""); rows != nil {
		t.Errorf("nil store: got %v, want nil", rows)
	}
	rows := New().ObjectsFor(plugintest.NewFakeCluster(k8s.NewStore(nil, "test", nil)), "")
	if rows == nil || len(rows) != 0 {
		t.Errorf("empty store: got %v, want non-nil empty", rows)
	}
}

func TestRowHealthDelegatesToOwningKind(t *testing.T) {
	registerKinds(t, pods.New(), services.New())

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "", crashingPod("default", "bad"))
	store.CacheUpsert(testPodsGVR, "", runningPod("default", "good"))
	store.CacheUpsert(testServicesGVR, "", service("default", "svc"))

	p := New()
	rows := p.ObjectsFor(plugintest.NewFakeCluster(store), "")
	if got := p.RowHealth(findRow(t, rows, "pod.default.bad")); got != plugin.Error {
		t.Errorf("crashing pod health = %v, want Error", got)
	}
	if got := p.RowHealth(findRow(t, rows, "pod.default.good")); got != plugin.Healthy {
		t.Errorf("running pod health = %v, want Healthy", got)
	}
	// services has no HealthReporter: untinted, never red.
	if got := p.RowHealth(findRow(t, rows, "service.default.svc")); got != plugin.Healthy {
		t.Errorf("service health = %v, want Healthy", got)
	}
	if got := p.RowHealth(&unstructured.Unstructured{Object: map[string]any{}}); got != plugin.Healthy {
		t.Errorf("malformed row health = %v, want Healthy", got)
	}
}

func TestDrillDownOpensSourceInOwningPlugin(t *testing.T) {
	registerKinds(t, pods.New())

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "", runningPod("default", "api"))
	cl := plugintest.NewFakeCluster(store)

	p := New()
	rows := p.ObjectsFor(cl, "")
	target, objs := p.DrillDown(cl, findRow(t, rows, "pod.default.api"))
	if target == nil || target.GVR() != testPodsGVR {
		t.Fatalf("DrillDown target = %v, want pods plugin", target)
	}
	if len(objs) != 1 || objs[0].GetName() != "api" || objs[0].GetKind() != "Pod" {
		t.Fatalf("DrillDown objs = %v, want the one pod", objs)
	}

	if target, objs := p.DrillDown(cl, &unstructured.Unstructured{Object: map[string]any{}}); target != nil || objs != nil {
		t.Errorf("malformed row: DrillDown = (%v, %v), want (nil, nil)", target, objs)
	}
}

func TestYAMLDescribeAndEventSubjectProxyTheSource(t *testing.T) {
	registerKinds(t, pods.New())

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "", runningPod("default", "api"))

	p := New()
	row := findRow(t, p.ObjectsFor(plugintest.NewFakeCluster(store), ""), "pod.default.api")

	y, err := p.YAML(row)
	if err != nil {
		t.Fatalf("YAML: %v", err)
	}
	if !strings.Contains(y.Raw, "kind: Pod") || strings.Contains(y.Raw, "_source") {
		t.Errorf("YAML should render the source pod, not the wrapper:\n%s", y.Raw)
	}

	d, err := p.Describe(context.Background(), row)
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	if !strings.Contains(d.Raw, "api") {
		t.Errorf("Describe should be the pod's describe, got:\n%s", d.Raw)
	}

	gvr, name, ok := p.EventSubject(row)
	if !ok || gvr != testPodsGVR || name != "api" {
		t.Errorf("EventSubject = (%v, %q, %v), want (pods, api, true)", gvr, name, ok)
	}
	if _, _, ok := p.EventSubject(&unstructured.Unstructured{Object: map[string]any{}}); ok {
		t.Error("malformed row: EventSubject reported ok")
	}
}

// Source hands delete/edit the real object and its own kind's plugin.
func TestSourceResolvesOwningPluginAndObject(t *testing.T) {
	registerKinds(t, pods.New())

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "", runningPod("default", "api"))
	p := New()
	row := findRow(t, p.ObjectsFor(plugintest.NewFakeCluster(store), ""), "pod.default.api")

	src, obj, ok := p.Source(row)
	if !ok || src.GVR() != testPodsGVR || obj.GetName() != "api" || obj.GetNamespace() != "default" {
		t.Fatalf("Source = (%v, %v, %v), want the pods plugin and pod api", src, obj, ok)
	}
	if _, _, ok := p.Source(&unstructured.Unstructured{Object: map[string]any{}}); ok {
		t.Error("malformed row: Source reported ok")
	}
}

func TestSortValues(t *testing.T) {
	registerKinds(t, pods.New())

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "", runningPod("default", "api"))
	p := New()
	row := findRow(t, p.ObjectsFor(plugintest.NewFakeCluster(store), ""), "pod.default.api")

	for col, want := range map[string]string{
		"KIND":   "Pod",
		"NAME":   "api",
		"STATUS": "Running", // ANSI-stripped
		"AGE":    "",        // built-in creationTimestamp handler
	} {
		if got := p.SortValue(row, col); got != want {
			t.Errorf("SortValue(%s) = %q, want %q", col, got, want)
		}
	}
	if ds := p.DefaultSort(); ds.Column != "KIND" || !ds.Ascending {
		t.Errorf("DefaultSort = %+v, want KIND ascending", ds)
	}
}

// Every GVR in the kinds table must be one the registry can hold a plugin for,
// and the table must be exactly the `kubectl get all` set.
func TestKindsTableIsKubectlGetAll(t *testing.T) {
	want := []string{"pods", "services", "daemonsets", "deployments", "replicasets",
		"statefulsets", "horizontalpodautoscalers", "cronjobs", "jobs"}
	got := make([]string, 0, len(kinds))
	for _, e := range kinds {
		got = append(got, e.gvr.Resource)
		if e.kind == "" {
			t.Errorf("%v has an empty kind", e.gvr)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("kinds = %v, want %v", got, want)
	}
	if !slices.ContainsFunc(kinds, func(e kindEntry) bool { return e.gvr == testReplicaSetsGVR }) {
		t.Error("replicasets GVR literal does not match the table")
	}
}
