package issues

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aohoyd/aku/internal/k8s"
	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugin/plugintest"
	"github.com/aohoyd/aku/internal/plugins/daemonsets"
	"github.com/aohoyd/aku/internal/plugins/deployments"
	"github.com/aohoyd/aku/internal/plugins/nodes"
	"github.com/aohoyd/aku/internal/plugins/persistentvolumeclaims"
	"github.com/aohoyd/aku/internal/plugins/pods"
	"github.com/aohoyd/aku/internal/plugins/services"
	"github.com/aohoyd/aku/internal/plugins/statefulsets"
	"github.com/aohoyd/aku/internal/render"
	// The visible order is a property of ui.ResourceList.SetObjects, not of
	// ObjectsFor, so one test drives the real list. internal/ui imports no plugin
	// package, so this cannot cycle.
	"github.com/aohoyd/aku/internal/ui"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// The scanned GVRs, restated as literals rather than read off the scan table, so
// a typo in the table is a test failure and not an invisible agreement: these are
// both the cache-bucket keys the fixtures are stored under AND (via each kind
// plugin's own GVR) the registry keys plugin.ByGVR resolves.
var (
	testPodsGVR         = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
	testDeploymentsGVR  = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	testStatefulSetsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
	testDaemonSetsGVR   = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "daemonsets"}
	testServicesGVR     = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "services"}
	testNodesGVR        = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "nodes"}
	testPVCsGVR         = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "persistentvolumeclaims"}
)

// The scan resolves every classification through the global plugin registry, so
// each test declares exactly which plugins exist. Reset before AND after (via
// Cleanup) keeps the shared registry deterministic per test, matching
// internal/plugin/registry_test.go.
func registerKinds(t *testing.T, plugins ...plugin.ResourcePlugin) {
	t.Helper()
	plugin.Reset()
	t.Cleanup(plugin.Reset)
	for _, p := range plugins {
		plugin.Register(p)
	}
}

// allKinds is the real seven — the registry state the scan sees in production.
func allKinds() []plugin.ResourcePlugin {
	return []plugin.ResourcePlugin{
		pods.New(), deployments.New(), statefulsets.New(),
		daemonsets.New(), services.New(), nodes.New(), persistentvolumeclaims.New(),
	}
}

const testCreated = "2026-08-17T10:00:00Z"

// objMeta builds a metadata map, omitting namespace for cluster-scoped fixtures
// the way a real API object does.
func objMeta(ns, name string) map[string]any {
	m := map[string]any{"name": name, "creationTimestamp": testCreated}
	if ns != "" {
		m["namespace"] = ns
	}
	return m
}

// crashingPod is Error/CrashLoopBackOff: a Running pod whose only container is
// waiting in CrashLoopBackOff, which is what computePodStatus reports on.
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

func healthyPod(ns, name string) *unstructured.Unstructured {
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

// degradedDeployment is Warning "1/3 ready" — a replica shortfall with no
// explicit failure condition.
func degradedDeployment(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   objMeta(ns, name),
		"spec":       map[string]any{"replicas": int64(3)},
		"status":     map[string]any{"readyReplicas": int64(1)},
	}}
}

func healthyDeployment(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   objMeta(ns, name),
		"spec":       map[string]any{"replicas": int64(2)},
		"status":     map[string]any{"readyReplicas": int64(2)},
	}}
}

// degradedStatefulSet is Warning "2/3 ready".
func degradedStatefulSet(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "StatefulSet",
		"metadata":   objMeta(ns, name),
		"spec":       map[string]any{"replicas": int64(3)},
		"status":     map[string]any{"readyReplicas": int64(2)},
	}}
}

// degradedDaemonSet is Warning "1/4 ready" (DaemonSets count via status, not spec).
func degradedDaemonSet(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "DaemonSet",
		"metadata":   objMeta(ns, name),
		"status": map[string]any{
			"desiredNumberScheduled": int64(4),
			"numberReady":            int64(1),
		},
	}}
}

// notReadyNode is Error/NotReady.
func notReadyNode(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   objMeta("", name),
		"status": map[string]any{
			"conditions": []any{map[string]any{"type": "Ready", "status": "False"}},
		},
	}}
}

// pressuredNode is Ready but under memory pressure: Warning/MemoryPressure, and
// the SAME category as notReadyNode (nodes fold both verdicts into
// node_not_ready). It is the one fixture pair in the package whose severity and
// reason both change while identity holds.
func pressuredNode(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   objMeta("", name),
		"status": map[string]any{
			"conditions": []any{
				map[string]any{"type": "Ready", "status": "True"},
				map[string]any{"type": "MemoryPressure", "status": "True"},
			},
		},
	}}
}

func healthyNode(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   objMeta("", name),
		"status": map[string]any{
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
		},
	}}
}

// selectorService is a ClusterIP Service selecting the given labels — the shape
// the services plugin's Detector reports on when nothing ready backs it.
func selectorService(ns, name string, selector map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata":   objMeta(ns, name),
		"spec":       map[string]any{"type": "ClusterIP", "clusterIP": "10.0.0.1", "selector": selector},
	}}
}

// unreadyLabelledPod is a pod whose containers are all up and ready while the
// POD's own Ready condition is False — the shape an unsatisfied readinessGate
// produces. The pods plugin calls it perfectly healthy, so it contributes no
// health finding of its own and the only row it can produce is the services
// detector's: the fixture isolates the Detector-only path rather than testing it
// through a pod that is visibly broken anyway.
func unreadyLabelledPod(ns, name string, podLabels map[string]any) *unstructured.Unstructured {
	pod := healthyPod(ns, name)
	meta, _, _ := unstructured.NestedMap(pod.Object, "metadata")
	meta["labels"] = podLabels
	pod.Object["metadata"] = meta
	status, _, _ := unstructured.NestedMap(pod.Object, "status")
	status["conditions"] = []any{map[string]any{"type": "Ready", "status": "False"}}
	pod.Object["status"] = status
	return pod
}

// lostPVC is Error/Lost.
func lostPVC(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "PersistentVolumeClaim",
		"metadata":   objMeta(ns, name),
		"status":     map[string]any{"phase": "Lost"},
	}}
}

func healthyPVC(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "PersistentVolumeClaim",
		"metadata":   objMeta(ns, name),
		"status":     map[string]any{"phase": "Bound"},
	}}
}

// rowIndex keys rows by their (stable, derived) row name.
func rowIndex(rows []*unstructured.Unstructured) map[string]*unstructured.Unstructured {
	out := make(map[string]*unstructured.Unstructured, len(rows))
	for _, r := range rows {
		out[r.GetName()] = r
	}
	return out
}

// sortedRowNames returns the row names in a deterministic order. Order itself is
// NOT part of ObjectsFor's contract — k8s.Store.List iterates a map, and the view
// is ordered by internal/ui/sort.go — so tests compare name *sets*.
func sortedRowNames(rows []*unstructured.Unstructured) []string {
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		names = append(names, r.GetName())
	}
	slices.Sort(names)
	return names
}

// The scan table is a contract, and its PVC row looks wrong at a glance —
// namespaced yet read from the "" bucket — so pin it against a well-meaning
// "fix". Adding a kind should fail here and be added deliberately.
func TestScanTable(t *testing.T) {
	want := []scanEntry{
		{gvr: testPodsGVR, kind: "Pod"},
		{gvr: testDeploymentsGVR, kind: "Deployment"},
		{gvr: testStatefulSetsGVR, kind: "StatefulSet"},
		{gvr: testDaemonSetsGVR, kind: "DaemonSet"},
		// No health pair at all — scanned purely for its plugin.Detector, which is
		// what the "health pair OR Detector" gate exists for.
		{gvr: testServicesGVR, kind: "Service"},
		{gvr: testNodesGVR, kind: "Node", clusterScoped: true, allNamespacesOnly: true},
		// Namespaced (clusterScoped: false) but All-Namespaces-only. NOT a mistake:
		// see scanEntry's doc comment.
		{gvr: testPVCsGVR, kind: "PersistentVolumeClaim", allNamespacesOnly: true},
		// Watched but never classified: these exist so RefExists can tell "the
		// object is missing" from "aku cannot see this kind". PVCs appear twice
		// deliberately — the entry above produces their rows and is skipped in a
		// namespaced pane, this one keeps the bucket watched there so claimName
		// references stay verifiable.
		{gvr: testPVCsGVR, kind: "PersistentVolumeClaim", subscribeOnly: true},
		// The two payload-bearing reference targets: watched for names and keys
		// only, so their informer blanks the values before the cache sees them. A
		// PVC and a ServiceAccount carry nothing worth stripping.
		{gvr: testConfigMapsGVR, kind: "ConfigMap", subscribeOnly: true, stripPayload: true},
		{gvr: testSecretsGVR, kind: "Secret", subscribeOnly: true, stripPayload: true},
		{gvr: testServiceAccountsGVR, kind: "ServiceAccount", subscribeOnly: true},
	}
	if !reflect.DeepEqual(scanned, want) {
		t.Errorf("scan table =\n%+v\nwant\n%+v", scanned, want)
	}
}

// The two flags must stay independent: clusterScoped alone picks the bucket, and
// allNamespacesOnly must not leak into that choice. Includes the combination the
// real table does not exercise (cluster-scoped but scanned in every mode), which is
// where a collapse of the two flags into one bool would show up.
func TestScanEntryBucket(t *testing.T) {
	tests := []struct {
		name   string
		entry  scanEntry
		paneNS string
		want   string
	}{
		{"namespaced pane", scanEntry{}, "default", "default"},
		{"namespaced kind, all-namespaces pane", scanEntry{}, "", ""},
		// A PVC's rows must keep their real namespace, so it is NOT clusterScoped;
		// it reaches the scan only with an empty pane namespace anyway.
		{"namespaced but all-namespaces-only", scanEntry{allNamespacesOnly: true}, "", ""},
		{"cluster-scoped reads the \"\" bucket", scanEntry{clusterScoped: true}, "", ""},
		// The case the current table cannot exercise: a cluster-scoped kind must
		// read "" even from a namespaced pane, whatever allNamespacesOnly says.
		{"cluster-scoped ignores the pane namespace", scanEntry{clusterScoped: true}, "default", ""},
		{"cluster-scoped and all-namespaces-only", scanEntry{clusterScoped: true, allNamespacesOnly: true}, "kube-system", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.entry.bucket(tc.paneNS); got != tc.want {
				t.Errorf("bucket(%q) = %q, want %q", tc.paneNS, got, tc.want)
			}
		})
	}
}

// severityOf is the row's severity floor. Its Healthy branch is unreachable from
// ObjectsFor — collect gates on plugin.Finding.Valid, which already rejects
// Healthy — so it is exercised directly here rather than left to rot: the "" it
// returns for an unknown level is what keeps a future plugin.Health value out of
// the queue instead of rendering as a blank SEVERITY cell.
func TestSeverityOf(t *testing.T) {
	for _, tc := range []struct {
		health plugin.Health
		want   string
	}{
		{plugin.Error, severityError},
		{plugin.Warning, severityWarning},
		{plugin.Healthy, ""},
		{plugin.Health(99), ""},
	} {
		if got := severityOf(tc.health); got != tc.want {
			t.Errorf("severityOf(%v) = %q, want %q", tc.health, got, tc.want)
		}
	}
}

// rowCount reads a row's `_count` cell as the int64 the row builder writes.
func rowCount(t *testing.T, row *unstructured.Unstructured) int64 {
	t.Helper()
	n, found, err := unstructured.NestedInt64(row.Object, "_count")
	if err != nil || !found {
		t.Fatalf("row %q has no int64 _count (found=%v err=%v)", row.GetName(), found, err)
	}
	return n
}

// rowMembers flattens a row's `_members` into "<gvr>|<ns>/<name>" strings, in the
// stored order — which is part of the contract, so the tests compare slices and
// never sets.
func rowMembers(t *testing.T, row *unstructured.Unstructured) []string {
	t.Helper()
	raw, found, err := unstructured.NestedSlice(row.Object, "_members")
	if err != nil || !found {
		t.Fatalf("row %q has no _members slice (found=%v err=%v)", row.GetName(), found, err)
	}
	out := make([]string, 0, len(raw))
	for _, m := range raw {
		ref, ok := m.(map[string]any)
		if !ok {
			t.Fatalf("member %#v is %T, want map[string]any", m, m)
		}
		gvr, _ := ref["gvr"].(string)
		ns, _ := ref["namespace"].(string)
		name, _ := ref["name"].(string)
		out = append(out, gvr+"|"+ns+"/"+name)
	}
	return out
}

// One unhealthy object per scanned kind, in All-Namespaces mode (the only mode in
// which nodes and PVCs are scanned at all), asserting the whole row shape.
//
// Nothing here fans out — each object is its own subject — so every row is the
// degenerate group: COUNT 0 and no members. That is the common case and it must
// stay indistinguishable from the pre-fold behaviour apart from the row name's
// category segment.
func TestObjectsForOneRowPerKind(t *testing.T) {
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

	tests := []struct {
		rowName   string
		severity  string
		kind      string
		resource  string
		category  string
		reason    string
		gvr       string
		namespace string
	}{
		{"pod.default.api.crashloop", "Error", "Pod", "api", "crashloop", "CrashLoopBackOff", "/v1/pods", "default"},
		{"deployment.default.web.workload_degraded", "Warning", "Deployment", "web", "workload_degraded", "1/3 ready", "apps/v1/deployments", "default"},
		{"statefulset.prod.kafka.workload_degraded", "Warning", "StatefulSet", "kafka", "workload_degraded", "2/3 ready", "apps/v1/statefulsets", "prod"},
		{"daemonset.kube-system.fluentd.workload_degraded", "Warning", "DaemonSet", "fluentd", "workload_degraded", "1/4 ready", "apps/v1/daemonsets", "kube-system"},
		// Cluster-scoped: no namespace segment in the row name, empty NAMESPACE cell.
		{"node.node-1.node_not_ready", "Error", "Node", "node-1", "node_not_ready", "NotReady", "/v1/nodes", ""},
		// Namespaced yet read from the "" bucket: the row must still carry its
		// real namespace (the two-flag trap).
		{"persistentvolumeclaim.default.data.pvc_lost", "Error", "PersistentVolumeClaim", "data", "pvc_lost", "Lost", "/v1/persistentvolumeclaims", "default"},
	}

	byName := rowIndex(rows)
	for _, tc := range tests {
		t.Run(tc.kind, func(t *testing.T) {
			row, ok := byName[tc.rowName]
			if !ok {
				t.Fatalf("no row named %q; got %v", tc.rowName, sortedRowNames(rows))
			}
			for key, want := range map[string]string{
				"_severity": tc.severity,
				"_kind":     tc.kind,
				"_resource": tc.resource,
				"_category": tc.category,
				"_reason":   tc.reason,
				"_gvr":      tc.gvr,
				// Empty on the health-synthesis path: REASON carries the signal
				// there, and MESSAGE exists for detector findings that name a
				// missing object.
				"_message": "",
			} {
				if got := field(row, key); got != want {
					t.Errorf("%s = %q, want %q", key, got, want)
				}
			}
			if got := row.GetNamespace(); got != tc.namespace {
				t.Errorf("namespace = %q, want %q", got, tc.namespace)
			}
			if got := rowCount(t, row); got != 0 {
				t.Errorf("_count = %d, want 0 (the subject is not a member of its own fan-out)", got)
			}
			if got := rowMembers(t, row); len(got) != 0 {
				t.Errorf("_members = %v, want empty", got)
			}
		})
	}
}

// The Detector-only kind, end to end. Services carry no health pair at all, so
// this row exists purely because the scan gate accepts "health pair OR Detector"
// — and it is the one row in the queue whose subject is not something the pods
// path could have produced.
//
// It also pins the two things the wiring can silently get wrong: the pods bucket
// must be reachable from the services entry's own bucket (both are "" in
// All-Namespaces mode), and MESSAGE must be non-empty here, unlike every
// health-synthesised row.
func TestObjectsForReportsAServiceWithNoReadyEndpoints(t *testing.T) {
	registerKinds(t, allKinds()...)

	store := k8s.NewStore(nil, "test", nil)
	store.MarkSyncedForTest(testPodsGVR, "")
	store.CacheUpsert(testServicesGVR, "", selectorService("default", "api", map[string]any{"app": "api"}))
	store.CacheUpsert(testPodsGVR, "", unreadyLabelledPod("default", "api-1", map[string]any{"app": "api"}))

	rows := New().ObjectsFor(plugintest.NewFakeCluster(store), "")
	if len(rows) != 1 {
		t.Fatalf("ObjectsFor() returned %d rows, want 1 (%v)", len(rows), sortedRowNames(rows))
	}
	row := rows[0]

	// The name carries a fingerprint segment, and the fingerprint identifies the
	// SERVICE rather than the cause — so all three no-endpoints causes fold onto
	// this one row name (a Service moving between them keeps its drill-down
	// anchor) while two Services under one owner stay two rows.
	const wantPrefix = "service.default.api.service_no_endpoints."
	if name := row.GetName(); !strings.HasPrefix(name, wantPrefix) || name == wantPrefix {
		t.Errorf("row name = %q, want %q plus a fingerprint segment", name, wantPrefix)
	}
	for key, want := range map[string]string{
		"_severity": "Error",
		"_kind":     "Service",
		"_resource": "api",
		"_category": "service_no_endpoints",
		"_reason":   "0/1 selected pods ready",
		"_message":  "no ready pods match selector app=api",
		"_gvr":      "/v1/services",
	} {
		if got := field(row, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	// The Service is its own subject: nothing owns it, so there is no fan-out.
	if got := rowCount(t, row); got != 0 {
		t.Errorf("_count = %d, want 0", got)
	}
}

// Two Services owned by ONE object — the `-rw`/`-ro` pair CNPG creates, and the
// same shape Prometheus Operator, ECK and Strimzi produce — must stay two rows.
//
// This is what an empty fingerprint cost. collect owner-collapses every scanned
// kind, so both Services resolve to the same subject; with the same category and
// no fingerprint they shared one ID and folded, and the survivor showed ONE
// Service's selector in MESSAGE on behalf of a Service with a different selector
// (a Warning cause could likewise hide behind an Error one). The fingerprint
// identifies the Service, so the fold key does too.
func TestObjectsForTwoServicesUnderOneOwnerStayTwoRows(t *testing.T) {
	registerKinds(t, allKinds()...)

	// One owner for both Services, exactly as an operator's ownerReference would
	// resolve. stubOwner stands in for the CR so the test needs no discovery index
	// or registered CRD plugin.
	owner := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "metadata": objMeta("default", "db"),
	}}
	stubOwner(t, &barePlugin{gvr: testDeploymentsGVR}, owner)

	store := k8s.NewStore(nil, "test", nil)
	store.MarkSyncedForTest(testPodsGVR, "")
	store.CacheUpsert(testServicesGVR, "", selectorService("default", "db-rw", map[string]any{"role": "primary"}))
	store.CacheUpsert(testServicesGVR, "", selectorService("default", "db-ro", map[string]any{"role": "replica"}))

	rows := New().ObjectsFor(plugintest.NewFakeCluster(store), "")
	if len(rows) != 2 {
		t.Fatalf("ObjectsFor() returned %d rows, want 2 (%v)", len(rows), sortedRowNames(rows))
	}

	// Both rows are about the shared subject, and each carries its OWN Service's
	// message — which is the half a fold would have destroyed.
	messages := map[string]bool{}
	for _, row := range rows {
		if got := field(row, "_kind"); got != "Cluster" {
			t.Errorf("_kind = %q, want the owning Cluster", got)
		}
		if got := field(row, "_resource"); got != "db" {
			t.Errorf("_resource = %q, want the owning Cluster %q", got, "db")
		}
		messages[field(row, "_message")] = true
	}
	want := map[string]bool{
		"no pods match selector role=primary": true,
		"no pods match selector role=replica": true,
	}
	if !maps.Equal(messages, want) {
		t.Errorf("messages = %v, want %v", messages, want)
	}
}

// The misattribution repro, end to end and through the real pods classifier: a
// pod that both names a deleted imagePullSecret (Warning, missing_config_ref)
// and is Running-but-not-Ready (Error, readiness_failed).
//
// While the ready shortfall shared container_waiting with the genuinely-waiting
// states, structuralRootOverSymptom folded it into the reference row and
// promoted that row to Error — so the queue deleted the probe failure and
// labelled the incident "MissingImagePullSecret". A missing reference cannot
// cause a ready shortfall (the containers are built and running), so both rows
// must survive and the reference row must keep its own severity.
func TestObjectsForKeepsReadinessAndReferenceRowsApart(t *testing.T) {
	registerKinds(t, allKinds()...)

	pod := healthyPod("default", "api")
	_ = unstructured.SetNestedSlice(pod.Object,
		[]any{map[string]any{"name": "regcred"}}, "spec", "imagePullSecrets")
	// Two containers, one ready: a Running pod with a ready shortfall, which is
	// the ONLY way computePodStatus produces "NotReady (n/m)".
	_ = unstructured.SetNestedSlice(pod.Object,
		[]any{map[string]any{"name": "main"}, map[string]any{"name": "sidecar"}}, "spec", "containers")
	_ = unstructured.SetNestedSlice(pod.Object, []any{
		map[string]any{"name": "main", "ready": true, "state": map[string]any{"running": map[string]any{}}},
		map[string]any{"name": "sidecar", "ready": false, "state": map[string]any{"running": map[string]any{}}},
	}, "status", "containerStatuses")

	store := k8s.NewStore(nil, "test", nil)
	// Covered and empty: the secret is genuinely gone, which is the only state
	// RefExists reports as a dangling reference.
	store.MarkSyncedForTest(testSecretsGVR, "default")
	store.CacheUpsert(testPodsGVR, "default", pod)

	rows := New().ObjectsFor(plugintest.NewFakeCluster(store), "default")
	if len(rows) != 2 {
		t.Fatalf("ObjectsFor() returned %d rows, want 2 — the probe failure AND the missing "+
			"pull secret (%v)", len(rows), sortedRowNames(rows))
	}
	byName := rowIndex(rows)

	probe, ok := byName["pod.default.api.readiness_failed"]
	if !ok {
		t.Fatalf("the readiness row was folded away; rows: %v", sortedRowNames(rows))
	}
	if got := field(probe, "_reason"); got != "NotReady (1/2)" {
		t.Errorf("readiness row reason = %q, want %q", got, "NotReady (1/2)")
	}
	if got := field(probe, "_severity"); got != severityError {
		t.Errorf("readiness row severity = %q, want %q", got, severityError)
	}

	for name, row := range byName {
		if name == probe.GetName() {
			continue
		}
		if got := field(row, "_category"); got != "missing_config_ref" {
			t.Fatalf("second row %q has category %q, want missing_config_ref", name, got)
		}
		if got := field(row, "_severity"); got != severityWarning {
			t.Errorf("reference row severity = %q, want the unpromoted %q — it absorbed a "+
				"symptom it cannot explain", got, severityWarning)
		}
		if got := field(row, "_reason"); got != "MissingImagePullSecret" {
			t.Errorf("reference row reason = %q, want %q", got, "MissingImagePullSecret")
		}
	}
}

// The whole point of the rebuild: fifty crashlooping pods of one Deployment are
// ONE row about the Deployment, with the fan-out in COUNT and every pod reachable
// through `_members`. `_source` is the SUBJECT — the Deployment — because that is
// what the row is a statement about, and what Enter opens.
func TestObjectsForFoldsSiblingsOntoTheOwningWorkload(t *testing.T) {
	registerKinds(t, allKinds()...) // no replicasets plugin: the RS is an intermediate hop

	deploy := withUID(healthyDeployment("default", "web"), "deploy-uid")
	rs := withOwner(withUID(replicaSet("default", "web-7d9c8"), "rs-uid"),
		"apps/v1", "Deployment", "web", "deploy-uid")

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testDeploymentsGVR, "default", deploy)
	store.CacheUpsert(testReplicaSetsGVR, "default", rs)
	for i := range 50 {
		store.CacheUpsert(testPodsGVR, "default", withOwner(
			withUID(crashingPod("default", fmt.Sprintf("web-7d9c8-%02d", i)), fmt.Sprintf("pod-uid-%02d", i)),
			"apps/v1", "ReplicaSet", "web-7d9c8", "rs-uid"))
	}

	rows := New().ObjectsFor(ownerAwareCluster(store), "default")
	if len(rows) != 1 {
		t.Fatalf("ObjectsFor() returned %d rows, want 1 (%v)", len(rows), sortedRowNames(rows))
	}
	row := rows[0]
	if got := row.GetName(); got != "deployment.default.web.crashloop" {
		t.Errorf("row name = %q, want the subject-derived %q", got, "deployment.default.web.crashloop")
	}
	for key, want := range map[string]string{
		"_kind":     "Deployment",
		"_resource": "web",
		"_gvr":      "apps/v1/deployments",
		"_category": "crashloop",
		"_reason":   "CrashLoopBackOff",
		"_severity": severityError,
	} {
		if got := field(row, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if got := rowCount(t, row); got != 50 {
		t.Errorf("_count = %d, want 50", got)
	}
	// Uncapped: DrillDown has to reach every member, so truncation belongs in
	// Describe's printed list and nowhere else.
	members := rowMembers(t, row)
	if len(members) != 50 {
		t.Fatalf("_members holds %d refs, want all 50 (uncapped)", len(members))
	}
	if got, want := members[0], "/v1/pods|default/web-7d9c8-00"; got != want {
		t.Errorf("first member = %q, want %q (sorted by namespace, name, kind)", got, want)
	}
	if got, want := members[49], "/v1/pods|default/web-7d9c8-49"; got != want {
		t.Errorf("last member = %q, want %q", got, want)
	}
	// `_source` is the subject now, not the member the finding was detected on.
	src, ok := sourceOf(row)
	if !ok {
		t.Fatal("row has no _source")
	}
	if got := src.GetName(); got != "web" {
		t.Errorf("_source names %q, want the subject Deployment %q", got, "web")
	}
}

// The headline acceptance scenario of the whole rebuild, composed rather than in
// pieces: a DETECTOR finding (not a health one) on N replicas, folded through the
// owner walk onto their Deployment as ONE row carrying COUNT N and a fingerprint
// segment in its name.
//
// Every part is covered separately elsewhere — the fold by
// TestObjectsForFoldsSiblingsOntoTheOwningWorkload (health findings), the
// detector by the MissingRefs suite, the fingerprint by group_test.go — and the
// composition by nothing, which is the one thing the rebuild was for. Three
// things can only break here: that a Detector finding reaches the owner collapse
// at all (the health path is a different branch of collect), that the detector's
// fingerprint is replica-invariant so the N findings share one identity, and that
// the fingerprint reaches the row NAME as its <fp8> tail.
func TestObjectsForFoldsADetectorFindingAcrossReplicas(t *testing.T) {
	registerKinds(t, allKinds()...)

	deploy := withUID(healthyDeployment("default", "web"), "deploy-uid")
	rs := withOwner(withUID(replicaSet("default", "web-7d9c8"), "rs-uid"),
		"apps/v1", "Deployment", "web", "deploy-uid")

	store := k8s.NewStore(nil, "test", nil)
	// Covered and empty: the pull secret is genuinely gone, which is the only
	// state RefExists reports as a dangling reference.
	store.MarkSyncedForTest(testSecretsGVR, "default")
	store.CacheUpsert(testDeploymentsGVR, "default", deploy)
	store.CacheUpsert(testReplicaSetsGVR, "default", rs)
	const replicas = 5
	for i := range replicas {
		// Perfectly healthy pods: their ONLY finding can be the dangling
		// reference, so nothing here can be a health row in disguise.
		pod := withOwner(withUID(healthyPod("default", fmt.Sprintf("web-7d9c8-%02d", i)), fmt.Sprintf("pod-uid-%02d", i)),
			"apps/v1", "ReplicaSet", "web-7d9c8", "rs-uid")
		_ = unstructured.SetNestedSlice(pod.Object,
			[]any{map[string]any{"name": "regcred"}}, "spec", "imagePullSecrets")
		store.CacheUpsert(testPodsGVR, "default", pod)
	}

	rows := New().ObjectsFor(ownerAwareCluster(store), "default")
	if len(rows) != 1 {
		t.Fatalf("ObjectsFor() returned %d rows, want 1 — %d replicas of one missing pull secret "+
			"are one incident (%v)", len(rows), replicas, sortedRowNames(rows))
	}
	row := rows[0]

	// The name carries a fingerprint segment, which is what keeps a second
	// dangling reference on the same Deployment at a second row.
	wantName := regexp.MustCompile(`^deployment\.default\.web\.missing_config_ref\.[0-9a-f]{8}$`)
	if !wantName.MatchString(row.GetName()) {
		t.Errorf("row name = %q, want %v", row.GetName(), wantName)
	}
	for key, want := range map[string]string{
		"_kind":     "Deployment",
		"_resource": "web",
		"_gvr":      "apps/v1/deployments",
		"_category": "missing_config_ref",
		"_reason":   "MissingImagePullSecret",
		"_message":  `imagePullSecret "regcred" not found`,
		// Warning, not Error: the containers are running and only cannot pull
		// again.
		"_severity": severityWarning,
	} {
		if got := field(row, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if got := rowCount(t, row); got != replicas {
		t.Errorf("_count = %d, want %d", got, replicas)
	}
	if got := rowMembers(t, row); len(got) != replicas {
		t.Errorf("_members holds %d refs, want all %d pods", len(got), replicas)
	}
	// The subject is the Deployment, not the pod the reference was detected on.
	src, ok := sourceOf(row)
	if !ok {
		t.Fatal("row has no _source")
	}
	if got := src.GetName(); got != "web" {
		t.Errorf("_source names %q, want the subject Deployment %q", got, "web")
	}
}

// The screenshot bug, end to end: one crashlooping pod under a DaemonSet at
// "0/1 ready" is ONE incident, and today's queue renders it as two rows. The
// pipeline's parent rollup pass is what removes the second.
func TestObjectsForDedupesParentRollupOverChild(t *testing.T) {
	registerKinds(t, allKinds()...)

	ds := withUID(&unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "DaemonSet",
		"metadata":   objMeta("kube-system", "fluentd"),
		"status":     map[string]any{"desiredNumberScheduled": int64(1), "numberReady": int64(0)},
	}}, "ds-uid")
	pod := withOwner(withUID(crashingPod("kube-system", "fluentd-abcde"), "pod-uid"),
		"apps/v1", "DaemonSet", "fluentd", "ds-uid")

	disc := k8s.NewDiscovery()
	disc.Populate([]k8s.APIResource{
		{Name: "pods", APIVersion: "v1", Version: "v1", Kind: "Pod", Namespaced: true, GVR: testPodsGVR},
		{Name: "daemonsets", APIVersion: "apps/v1", Group: "apps", Version: "v1", Kind: "DaemonSet", Namespaced: true, GVR: testDaemonSetsGVR},
	})

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testDaemonSetsGVR, "kube-system", ds)
	store.CacheUpsert(testPodsGVR, "kube-system", pod)

	rows := New().ObjectsFor(plugintest.NewFakeClusterWithDiscovery(store, disc), "kube-system")
	if len(rows) != 1 {
		t.Fatalf("ObjectsFor() returned %d rows, want 1 — the crashloop, not also the \"0/1 ready\" rollup (%v)",
			len(rows), sortedRowNames(rows))
	}
	if got := field(rows[0], "_category"); got != "crashloop" {
		t.Errorf("surviving row category = %q, want crashloop (the explanation, not the replica arithmetic)", got)
	}
	if got := rowCount(t, rows[0]); got != 1 {
		t.Errorf("_count = %d, want 1 (the pod under the DaemonSet subject)", got)
	}
}

// The same screenshot bug, sustained across ONE incident instead of caught at one
// instant. A crashlooping container does not sit still on "CrashLoopBackOff": the
// kubelet oscillates it across the whole termination family as it restarts, and
// each of those ticks is a fresh scan. Two things must survive every tick — the
// row COUNT (still one, never the parent duplicate again) and the row NAME (which
// embeds the category and is the entire drill-down contract).
//
// This is the regression test for the task-14a defect: "Error" and "Failed" used
// to fall through to CategoryUnknown, which is not in childCategories, so on those
// ticks parentRollupOverChild stopped suppressing the DaemonSet's "0/1 ready"
// rollup and the duplicate came back — while the row name flipped
// `...crashloop` → `...unknown` and re-anchored any pane drilled into it.
func TestObjectsForDedupeSurvivesTheCrashReasonOscillation(t *testing.T) {
	registerKinds(t, allKinds()...)

	// The four states one dying container really cycles through between scans.
	ticks := []struct {
		name  string
		state map[string]any
	}{
		{"waiting out the back-off", map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}},
		{"just died, labelled", map[string]any{"terminated": map[string]any{"reason": "Error", "exitCode": int64(1)}}},
		{"just died, unlabelled", map[string]any{"terminated": map[string]any{"exitCode": int64(137)}}},
		{"back off again", map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}},
	}

	disc := k8s.NewDiscovery()
	disc.Populate([]k8s.APIResource{
		{Name: "pods", APIVersion: "v1", Version: "v1", Kind: "Pod", Namespaced: true, GVR: testPodsGVR},
		{Name: "daemonsets", APIVersion: "apps/v1", Group: "apps", Version: "v1", Kind: "DaemonSet", Namespaced: true, GVR: testDaemonSetsGVR},
	})

	var firstName string
	for i, tick := range ticks {
		ds := withUID(&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "DaemonSet",
			"metadata":   objMeta("kube-system", "fluentd"),
			"status":     map[string]any{"desiredNumberScheduled": int64(1), "numberReady": int64(0)},
		}}, "ds-uid")
		pod := withOwner(withUID(crashingPod("kube-system", "fluentd-abcde"), "pod-uid"),
			"apps/v1", "DaemonSet", "fluentd", "ds-uid")
		_ = unstructured.SetNestedSlice(pod.Object,
			[]any{map[string]any{"name": "main", "ready": false, "state": tick.state}},
			"status", "containerStatuses")

		store := k8s.NewStore(nil, "test", nil)
		store.CacheUpsert(testDaemonSetsGVR, "kube-system", ds)
		store.CacheUpsert(testPodsGVR, "kube-system", pod)

		rows := New().ObjectsFor(plugintest.NewFakeClusterWithDiscovery(store, disc), "kube-system")
		if len(rows) != 1 {
			t.Fatalf("%s: ObjectsFor() returned %d rows, want 1 — the crashloop, not also the "+
				"%q rollup (%v)", tick.name, len(rows), "0/1 ready", sortedRowNames(rows))
		}
		if got := field(rows[0], "_category"); got != "crashloop" {
			t.Errorf("%s: row category = %q, want crashloop", tick.name, got)
		}
		if i == 0 {
			firstName = rows[0].GetName()
			continue
		}
		if got := rows[0].GetName(); got != firstName {
			t.Errorf("%s: row name = %q, want %q — the reason flapping within one incident "+
				"re-anchored the drill-down", tick.name, got, firstName)
		}
	}
}

// The same property for the OOM family, which oscillates across exactly two
// reasons rather than four: "OOMKilled" the instant the kernel kills the
// container (computePodStatus copies a terminated container's reason into the
// phase) and "CrashLoopBackOff" while it waits out the back-off — with the OOM
// death preserved in lastState, which is the only thing that tells the two
// spellings apart.
//
// Classified from the reason string alone the ticks answer two categories, and
// since the row NAME embeds the category the row flips
// `daemonset.kube-system.fluentd.oom_killed` ↔ `...crashloop` mid-incident:
// resolveSnapSourceObject matches on name alone, so the drilled pane silently
// stops updating and the row is destroyed and re-created under the cursor. One
// category across all three ticks, one row name.
func TestObjectsForDedupeSurvivesTheOOMReasonOscillation(t *testing.T) {
	registerKinds(t, allKinds()...)

	oomKill := func() map[string]any {
		return map[string]any{"terminated": map[string]any{"reason": "OOMKilled", "exitCode": int64(137)}}
	}
	ticks := []struct {
		name      string
		state     map[string]any
		lastState map[string]any
	}{
		{"killed", oomKill(), nil},
		// The tick that used to read as an ordinary crash loop.
		{"backing off after the kill", map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}, oomKill()},
		{"killed again", oomKill(), nil},
	}

	disc := k8s.NewDiscovery()
	disc.Populate([]k8s.APIResource{
		{Name: "pods", APIVersion: "v1", Version: "v1", Kind: "Pod", Namespaced: true, GVR: testPodsGVR},
		{Name: "daemonsets", APIVersion: "apps/v1", Group: "apps", Version: "v1", Kind: "DaemonSet", Namespaced: true, GVR: testDaemonSetsGVR},
	})

	var firstName string
	for i, tick := range ticks {
		ds := withUID(&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "DaemonSet",
			"metadata":   objMeta("kube-system", "fluentd"),
			"status":     map[string]any{"desiredNumberScheduled": int64(1), "numberReady": int64(0)},
		}}, "ds-uid")
		pod := withOwner(withUID(crashingPod("kube-system", "fluentd-abcde"), "pod-uid"),
			"apps/v1", "DaemonSet", "fluentd", "ds-uid")
		status := map[string]any{"name": "main", "ready": false, "state": tick.state}
		if tick.lastState != nil {
			status["lastState"] = tick.lastState
		}
		_ = unstructured.SetNestedSlice(pod.Object, []any{status}, "status", "containerStatuses")

		store := k8s.NewStore(nil, "test", nil)
		store.CacheUpsert(testDaemonSetsGVR, "kube-system", ds)
		store.CacheUpsert(testPodsGVR, "kube-system", pod)

		rows := New().ObjectsFor(plugintest.NewFakeClusterWithDiscovery(store, disc), "kube-system")
		if len(rows) != 1 {
			t.Fatalf("%s: ObjectsFor() returned %d rows, want 1 — the OOM kill, not also the "+
				"%q rollup (%v)", tick.name, len(rows), "0/1 ready", sortedRowNames(rows))
		}
		if got := field(rows[0], "_category"); got != "oom_killed" {
			t.Errorf("%s: row category = %q, want oom_killed", tick.name, got)
		}
		if i == 0 {
			firstName = rows[0].GetName()
			continue
		}
		if got := rows[0].GetName(); got != firstName {
			t.Errorf("%s: row name = %q, want %q — the OOM/back-off oscillation re-anchored "+
				"the drill-down", tick.name, got, firstName)
		}
	}
}

// The visible order is asserted THROUGH ui.ResourceList.SetObjects, not against
// SortValue in isolation: SetObjects re-sorts every row set unconditionally with
// sortObjects, which reads SortValue and then always tiebreaks on GetName(). So
// severity ↓ then row name is not a property of ObjectsFor at all — it is what the
// plugin's DefaultSort plus that tiebreak produce, and only an end-to-end assertion
// can catch a SortValue that quietly stops discriminating.
func TestObjectsForVisibleOrderIsSeverityThenRowName(t *testing.T) {
	registerKinds(t, allKinds()...)

	pendingPVC := healthyPVC("default", "slow")
	_ = unstructured.SetNestedField(pendingPVC.Object, "Pending", "status", "phase")

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testNodesGVR, "", notReadyNode("node-1"))                     // Error
	store.CacheUpsert(testPodsGVR, "", crashingPod("default", "api"))               // Error
	store.CacheUpsert(testPVCsGVR, "", lostPVC("default", "data"))                  // Error
	store.CacheUpsert(testDeploymentsGVR, "", degradedDeployment("default", "web")) // Warning
	store.CacheUpsert(testPVCsGVR, "", pendingPVC)                                  // Warning

	p := New()
	rows := p.ObjectsFor(plugintest.NewFakeCluster(store), "")
	if len(rows) != 5 {
		t.Fatalf("ObjectsFor() returned %d rows, want 5 (%v)", len(rows), sortedRowNames(rows))
	}

	list := ui.NewResourceList(p, 200, 40)
	list.SetObjects(rows)

	got := make([]string, 0, list.Len())
	for i := range list.Len() {
		list.SetCursor(i)
		got = append(got, list.Selected().GetName())
	}
	want := []string{
		// Errors first, then by row name within each severity.
		"node.node-1.node_not_ready",
		"persistentvolumeclaim.default.data.pvc_lost",
		"pod.default.api.crashloop",
		// Warnings after them.
		"deployment.default.web.workload_degraded",
		"persistentvolumeclaim.default.slow.pvc_pending",
	}
	if !slices.Equal(got, want) {
		t.Errorf("visible order =\n %v\nwant\n %v", got, want)
	}
}

// Healthy objects of every scanned kind must produce nothing at all: the queue is
// only as trustworthy as its emptiness on a healthy cluster.
func TestObjectsForHealthyObjectsProduceNoRows(t *testing.T) {
	registerKinds(t, allKinds()...)

	// A fully-ready StatefulSet (ready == desired).
	sts := degradedStatefulSet("prod", "kafka")
	_ = unstructured.SetNestedField(sts.Object, int64(3), "status", "readyReplicas")
	// A DaemonSet with every pod ready.
	ds := degradedDaemonSet("kube-system", "fluentd")
	_ = unstructured.SetNestedField(ds.Object, int64(4), "status", "numberReady")

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "", healthyPod("default", "api"))
	store.CacheUpsert(testDeploymentsGVR, "", healthyDeployment("default", "web"))
	store.CacheUpsert(testStatefulSetsGVR, "", sts)
	store.CacheUpsert(testDaemonSetsGVR, "", ds)
	store.CacheUpsert(testNodesGVR, "", healthyNode("node-1"))
	store.CacheUpsert(testPVCsGVR, "", healthyPVC("default", "data"))

	rows := New().ObjectsFor(plugintest.NewFakeCluster(store), "")
	if len(rows) != 0 {
		t.Fatalf("ObjectsFor() returned %d rows for a healthy cluster, want 0 (%v)", len(rows), sortedRowNames(rows))
	}
	// Empty but NOT nil: refreshClusterPopulatingSplits reads nil as "could not
	// scan" and leaves the pane alone, so a nil here would strand a stale finding
	// on screen after the cluster recovers.
	if rows == nil {
		t.Error("ObjectsFor() returned nil for a healthy cluster, want an empty non-nil slice (nil means \"could not scan\")")
	}
}

// The single most important test in the scan: resolveSnapSourceObject
// (internal/app/app.go) re-resolves a drill-down's source by matching the row's
// name — and an issues row carries no top-level kind/apiVersion, so the name is
// matched ALONE, with no corroborating signal. A name derived from anything that
// varies between scans would break Enter on the very next informer tick.
//
// Two back-to-back scans of an unchanged store would only catch a global counter or
// a timestamp. So the store is MUTATED between the scans in ways that do not change
// any object's identity — resourceVersion bumps, a node flipping Error/NotReady to
// Warning/MemoryPressure, an extra unrelated object to reshuffle map iteration
// order — and each surviving object's row name is then compared byte for byte. That
// is the realistic drift mode: a name keyed on a mutable field (resourceVersion, a
// status hash, a severity suffix) rather than on identity.
//
// The severity flip is the node's rather than the PVC's now, and that is forced by
// the grouped row name: the name carries the CATEGORY, so Pending→Lost
// (pvc_pending→pvc_lost) legitimately re-anchors the row (plan-review correction 5).
// Nodes fold both non-Healthy verdicts into node_not_ready precisely so a node
// oscillating between MemoryPressure and NotReady keeps one row — which makes them
// the kind that can change severity AND reason while holding its identity.
func TestObjectsForRowNamesStableAcrossCalls(t *testing.T) {
	registerKinds(t, allKinds()...)

	// resourceVersion is the field a "unique enough" row name is most likely to
	// reach for, so every fixture carries one and every one of them changes below.
	withRV := func(obj *unstructured.Unstructured, rv string) *unstructured.Unstructured {
		_ = unstructured.SetNestedField(obj.Object, rv, "metadata", "resourceVersion")
		return obj
	}

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "", withRV(crashingPod("default", "api"), "100"))
	store.CacheUpsert(testPodsGVR, "", withRV(crashingPod("other", "api"), "101")) // same name, other ns
	store.CacheUpsert(testDeploymentsGVR, "", withRV(degradedDeployment("default", "web"), "102"))
	store.CacheUpsert(testNodesGVR, "", withRV(notReadyNode("node-1"), "103"))
	store.CacheUpsert(testPVCsGVR, "", withRV(lostPVC("default", "data"), "104"))

	p := New()
	cl := plugintest.NewFakeCluster(store)
	firstRows := p.ObjectsFor(cl, "")
	first := sortedRowNames(firstRows)
	if len(first) != 5 {
		t.Fatalf("got %d rows, want 5 (%v)", len(first), first)
	}
	// Two pods share a name in different namespaces; the namespace segment is what
	// keeps their rows distinct.
	if !slices.Contains(first, "pod.default.api.crashloop") || !slices.Contains(first, "pod.other.api.crashloop") {
		t.Errorf("row names = %v, want both pod.default.api.crashloop and pod.other.api.crashloop", first)
	}

	// Identity-preserving churn: new resourceVersions for every object, a changed
	// severity and reason for the node (Error/NotReady → Warning/MemoryPressure,
	// same category), and two extra objects to perturb map iteration order (one
	// broken, one healthy).
	store.CacheUpsert(testPodsGVR, "", withRV(crashingPod("default", "api"), "200"))
	store.CacheUpsert(testPodsGVR, "", withRV(crashingPod("other", "api"), "201"))
	store.CacheUpsert(testDeploymentsGVR, "", withRV(degradedDeployment("default", "web"), "202"))
	store.CacheUpsert(testNodesGVR, "", withRV(pressuredNode("node-1"), "203"))
	store.CacheUpsert(testPVCsGVR, "", withRV(lostPVC("default", "data"), "204"))
	store.CacheUpsert(testPodsGVR, "", withRV(crashingPod("default", "zzz-extra"), "205"))
	store.CacheUpsert(testPodsGVR, "", withRV(healthyPod("default", "aaa-healthy"), "206"))

	secondRows := p.ObjectsFor(cl, "")
	second := sortedRowNames(secondRows)
	// The one new finding is the only difference in the name set.
	want := append(slices.Clone(first), "pod.default.zzz-extra.crashloop")
	slices.Sort(want)
	if !slices.Equal(second, want) {
		t.Fatalf("row names after identity-preserving churn:\n got  = %v\n want = %v", second, want)
	}

	// And the load-bearing assertion: for each object present in both scans, the row
	// name is byte-identical despite the changed resourceVersion (and, for the PVC,
	// the changed severity and reason).
	firstByRes, secondByRes := map[string]string{}, map[string]string{}
	for _, r := range firstRows {
		firstByRes[field(r, "_kind")+"/"+r.GetNamespace()+"/"+field(r, "_resource")] = r.GetName()
	}
	for _, r := range secondRows {
		secondByRes[field(r, "_kind")+"/"+r.GetNamespace()+"/"+field(r, "_resource")] = r.GetName()
	}
	for id, name := range firstByRes {
		got, ok := secondByRes[id]
		if !ok {
			t.Errorf("%s vanished from the second scan", id)
			continue
		}
		if got != name {
			t.Errorf("%s: row name changed across scans: %q → %q", id, name, got)
		}
	}
	// The node really did change severity and reason in between, so the check above
	// is not vacuous.
	node, ok := rowIndex(secondRows)["node.node-1.node_not_ready"]
	if !ok {
		t.Fatalf("no node row in the second scan: %v", second)
	}
	if got := field(node, "_severity"); got != severityWarning {
		t.Errorf("node severity after the flip = %q, want %q (the churn did not take)", got, severityWarning)
	}
	if got := field(node, "_reason"); got != "MemoryPressure" {
		t.Errorf("node reason after the flip = %q, want %q (the churn did not take)", got, "MemoryPressure")
	}
}

// _source must round-trip the live object verbatim: DrillDown, YAML and Describe
// all act on the reconstructed source, not on the row's display fields.
func TestObjectsForSourceRoundTrips(t *testing.T) {
	registerKinds(t, allKinds()...)

	src := crashingPod("default", "api")
	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", src)

	rows := New().ObjectsFor(plugintest.NewFakeCluster(store), "default")
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	raw, ok := rows[0].Object["_source"].(map[string]any)
	if !ok {
		t.Fatalf("_source is %T, want map[string]any", rows[0].Object["_source"])
	}
	if got := (&unstructured.Unstructured{Object: raw}); !reflect.DeepEqual(got, src) {
		t.Errorf("_source = %#v, want %#v", got.Object, src.Object)
	}
}

// AGE (and its sort fall-through to the built-in creationTimestamp handler) works
// only because the scan copies the timestamp onto the row.
func TestObjectsForCopiesCreationTimestamp(t *testing.T) {
	registerKinds(t, allKinds()...)

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", crashingPod("default", "api"))

	rows := New().ObjectsFor(plugintest.NewFakeCluster(store), "default")
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	got, found, err := unstructured.NestedString(rows[0].Object, "metadata", "creationTimestamp")
	if err != nil || !found {
		t.Fatalf("row has no metadata.creationTimestamp (found=%v err=%v)", found, err)
	}
	if got != testCreated {
		t.Errorf("creationTimestamp = %q, want %q", got, testCreated)
	}
	if ts := rows[0].GetCreationTimestamp(); ts.IsZero() {
		t.Error("GetCreationTimestamp() is zero: the built-in AGE sort would have nothing to compare")
	}
}

// A row must survive a source object with no creationTimestamp at all rather than
// inventing one.
func TestObjectsForMissingCreationTimestamp(t *testing.T) {
	registerKinds(t, allKinds()...)

	src := crashingPod("default", "api")
	unstructured.RemoveNestedField(src.Object, "metadata", "creationTimestamp")
	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", src)

	rows := New().ObjectsFor(plugintest.NewFakeCluster(store), "default")
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	if _, found, _ := unstructured.NestedString(rows[0].Object, "metadata", "creationTimestamp"); found {
		t.Error("row carries a creationTimestamp the source did not have")
	}
	if got := New().Row(rows[0]); got[6] != "?" {
		t.Errorf("AGE cell = %q, want %q", got[6], "?")
	}
}

// The one deliberate divergence from RowHealth: a terminating pod is Error with
// reason "Terminating" (IsFailedPhase covers it) and must still be excluded, or
// every rollout and scale-down floods the queue.
func TestObjectsForSkipsTerminatingPod(t *testing.T) {
	registerKinds(t, allKinds()...)

	pod := crashingPod("default", "api")
	_ = unstructured.SetNestedField(pod.Object, "2026-08-17T11:00:00Z", "metadata", "deletionTimestamp")

	// Pin the premise: the pods plugin really does call this pod broken.
	pp, _ := plugin.ByGVR(testPodsGVR)
	if got := pp.(plugin.HealthReporter).RowHealth(pod); got != plugin.Error {
		t.Fatalf("premise broken: pods RowHealth = %v, want Error", got)
	}
	if got := pp.(plugin.HealthReasoner).HealthReason(pod); got != "Terminating" {
		t.Fatalf("premise broken: pods HealthReason = %q, want %q", got, "Terminating")
	}

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", pod)

	if rows := New().ObjectsFor(plugintest.NewFakeCluster(store), "default"); len(rows) != 0 {
		t.Fatalf("terminating pod produced %d rows, want 0 (%v)", len(rows), sortedRowNames(rows))
	}
}

// A namespaced pane reads the pane's bucket for the four namespaced kinds and
// scans nodes/PVCs not at all — even though both are sitting in the "" bucket.
func TestObjectsForNamespacedPaneSkipsNodesAndPVCs(t *testing.T) {
	registerKinds(t, allKinds()...)

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", crashingPod("default", "api"))
	store.CacheUpsert(testDeploymentsGVR, "default", degradedDeployment("default", "web"))
	store.CacheUpsert(testStatefulSetsGVR, "default", degradedStatefulSet("default", "kafka"))
	store.CacheUpsert(testDaemonSetsGVR, "default", degradedDaemonSet("default", "fluentd"))
	store.CacheUpsert(testNodesGVR, "", notReadyNode("node-1"))
	store.CacheUpsert(testPVCsGVR, "", lostPVC("default", "data"))

	got := sortedRowNames(New().ObjectsFor(plugintest.NewFakeCluster(store), "default"))
	want := []string{
		"daemonset.default.fluentd.workload_degraded",
		"deployment.default.web.workload_degraded",
		"pod.default.api.crashloop",
		"statefulset.default.kafka.workload_degraded",
	}
	if !slices.Equal(got, want) {
		t.Errorf("rows = %v, want %v", got, want)
	}
}

// All-Namespaces mode is the only mode in which nodes and PVCs are scanned.
func TestObjectsForAllNamespacesIncludesNodesAndPVCs(t *testing.T) {
	registerKinds(t, allKinds()...)

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testNodesGVR, "", notReadyNode("node-1"))
	store.CacheUpsert(testPVCsGVR, "", lostPVC("default", "data"))

	got := sortedRowNames(New().ObjectsFor(plugintest.NewFakeCluster(store), ""))
	want := []string{"node.node-1.node_not_ready", "persistentvolumeclaim.default.data.pvc_lost"}
	if !slices.Equal(got, want) {
		t.Errorf("rows = %v, want %v", got, want)
	}
}

// Scoping is done by the bucket the scan reads, not by a post-filter on
// metadata.namespace: an object in another namespace's bucket is invisible, and an
// object that happens to carry a foreign namespace inside the pane's bucket is
// still listed (which is what makes the "" all-namespaces bucket work at all).
func TestObjectsForScopesByBucketNotByPostFilter(t *testing.T) {
	registerKinds(t, allKinds()...)

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "other", crashingPod("other", "elsewhere"))

	if rows := New().ObjectsFor(plugintest.NewFakeCluster(store), "default"); len(rows) != 0 {
		t.Fatalf("a pod in the \"other\" bucket produced %d rows for the \"default\" pane, want 0 (%v)",
			len(rows), sortedRowNames(rows))
	}

	// Same object, now in the pane's bucket: listed, with its own namespace.
	store.CacheUpsert(testPodsGVR, "default", crashingPod("other", "elsewhere"))
	got := sortedRowNames(New().ObjectsFor(plugintest.NewFakeCluster(store), "default"))
	if !slices.Equal(got, []string{"pod.other.elsewhere.crashloop"}) {
		t.Errorf("rows = %v, want [pod.other.elsewhere.crashloop]", got)
	}
}

// _kind comes from the static scan table, never obj.GetKind(): a store-cached
// object is not guaranteed to carry a kind, and an empty one would corrupt the row
// name — the single value drill-down resolution matches on.
func TestObjectsForKindComesFromScanTable(t *testing.T) {
	registerKinds(t, allKinds()...)

	src := crashingPod("default", "api")
	delete(src.Object, "kind")
	delete(src.Object, "apiVersion")
	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", src)

	rows := New().ObjectsFor(plugintest.NewFakeCluster(store), "default")
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	if got := rows[0].GetName(); got != "pod.default.api.crashloop" {
		t.Errorf("row name = %q, want %q", got, "pod.default.api.crashloop")
	}
	if got := field(rows[0], "_kind"); got != "Pod" {
		t.Errorf("_kind = %q, want %q", got, "Pod")
	}
}

// barePlugin is a ResourcePlugin and nothing else — no HealthReporter, no
// HealthReasoner — registered at the pods GVR to prove the scan skips a kind it
// cannot classify.
type barePlugin struct {
	plugin.Base
	gvr schema.GroupVersionResource
}

func (b *barePlugin) Name() string                              { return "bare-" + b.gvr.Resource }
func (b *barePlugin) ShortName() string                         { return "" }
func (b *barePlugin) GVR() schema.GroupVersionResource          { return b.gvr }
func (b *barePlugin) IsClusterScoped() bool                     { return false }
func (b *barePlugin) Columns() []plugin.Column                  { return nil }
func (b *barePlugin) Row(_ *unstructured.Unstructured) []string { return nil }
func (b *barePlugin) Describe(_ context.Context, _ *unstructured.Unstructured) (render.Content, error) {
	return render.Content{}, nil
}

// reporterOnlyPlugin has RowHealth but no HealthReason: it can say a row is broken
// but not why, so it must be skipped too rather than emitting blank REASON cells.
type reporterOnlyPlugin struct {
	barePlugin
}

func (r *reporterOnlyPlugin) RowHealth(_ *unstructured.Unstructured) plugin.Health {
	return plugin.Error
}

func TestObjectsForSkipsKindsMissingHealthInterfaces(t *testing.T) {
	registerKinds(t,
		&barePlugin{gvr: testPodsGVR},
		&reporterOnlyPlugin{barePlugin{gvr: testDeploymentsGVR}},
		nodes.New(),
	)

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "", crashingPod("default", "api"))
	store.CacheUpsert(testDeploymentsGVR, "", degradedDeployment("default", "web"))
	store.CacheUpsert(testNodesGVR, "", notReadyNode("node-1"))

	// The classifiable kind still reports; the other two are silently skipped.
	got := sortedRowNames(New().ObjectsFor(plugintest.NewFakeCluster(store), ""))
	if !slices.Equal(got, []string{"node.node-1.node_not_ready"}) {
		t.Errorf("rows = %v, want [node.node-1.node_not_ready]", got)
	}
}

// A GVR with no plugin at all (plugin.ByGVR miss) is skipped without panicking.
func TestObjectsForSkipsUnregisteredKinds(t *testing.T) {
	registerKinds(t, nodes.New())

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "", crashingPod("default", "api"))
	store.CacheUpsert(testPVCsGVR, "", lostPVC("default", "data"))
	store.CacheUpsert(testNodesGVR, "", notReadyNode("node-1"))

	got := sortedRowNames(New().ObjectsFor(plugintest.NewFakeCluster(store), ""))
	if !slices.Equal(got, []string{"node.node-1.node_not_ready"}) {
		t.Errorf("rows = %v, want [node.node-1.node_not_ready]", got)
	}
}

// A degraded connection supplies no cluster (or a cluster with no store); the
// queue must degrade to empty, never panic.
func TestObjectsForNilClusterAndStore(t *testing.T) {
	registerKinds(t, allKinds()...)
	p := New()

	if rows := p.ObjectsFor(nil, ""); rows != nil {
		t.Errorf("ObjectsFor(nil, \"\") = %v, want nil", sortedRowNames(rows))
	}
	if rows := p.ObjectsFor(plugintest.NewFakeCluster(nil), "default"); rows != nil {
		t.Errorf("ObjectsFor(storeless cluster) = %v, want nil", sortedRowNames(rows))
	}
}

// Both severity levels are in scope, and RowHealth round-trips them back off the
// row for tinting.
func TestObjectsForIncludesBothSeverities(t *testing.T) {
	registerKinds(t, allKinds()...)

	pending := healthyPVC("default", "slow")
	_ = unstructured.SetNestedField(pending.Object, "Pending", "status", "phase")

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPVCsGVR, "", lostPVC("default", "gone"))
	store.CacheUpsert(testPVCsGVR, "", pending)

	rows := New().ObjectsFor(plugintest.NewFakeCluster(store), "")
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2 (%v)", len(rows), sortedRowNames(rows))
	}
	p := New()
	byName := rowIndex(rows)
	for name, want := range map[string]plugin.Health{
		"persistentvolumeclaim.default.gone.pvc_lost":    plugin.Error,
		"persistentvolumeclaim.default.slow.pvc_pending": plugin.Warning,
	} {
		row, ok := byName[name]
		if !ok {
			t.Fatalf("no row named %q; got %v", name, sortedRowNames(rows))
		}
		if got := p.RowHealth(row); got != want {
			t.Errorf("%s: RowHealth = %v, want %v", name, got, want)
		}
	}
}

// fakeDynamicStore builds a Store over a dynamicfake dynamic client, which is
// what makes store.Subscribe observable at all: on the nil-client store the rest
// of this file uses, Store.Subscribe returns at its nil-client guard BEFORE
// registering the informer, so IsSubscribed reads false whether or not Subscribe
// ran (and List serves the pre-seeded cache regardless). Every scanned GVR gets a
// list kind so the informers the scan starts can actually list against the fake.
func fakeDynamicStore(t *testing.T) *k8s.Store {
	t.Helper()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			testPodsGVR:         "PodList",
			testDeploymentsGVR:  "DeploymentList",
			testStatefulSetsGVR: "StatefulSetList",
			testDaemonSetsGVR:   "DaemonSetList",
			testServicesGVR:     "ServiceList",
			testNodesGVR:        "NodeList",
			testPVCsGVR:         "PersistentVolumeClaimList",
			// The subscribe-only kinds: never listed for rows, but their
			// informers are started all the same.
			testConfigMapsGVR:      "ConfigMapList",
			testSecretsGVR:         "SecretList",
			testServiceAccountsGVR: "ServiceAccountList",
		},
	)
	store := k8s.NewStore(dyn, "test", nil)
	// Real informer goroutines run against the fake; stop them with the test so
	// the package stays hermetic.
	t.Cleanup(store.UnsubscribeAll)
	return store
}

// wantSubscribed asserts the exact set of informer keys the scan registered:
// every (gvr, bucket) in want is subscribed, and every one in notWant is not.
func wantSubscribed(t *testing.T, store *k8s.Store, want, notWant map[schema.GroupVersionResource]string) {
	t.Helper()
	for gvr, bucket := range want {
		if !store.IsSubscribed(gvr, bucket) {
			t.Errorf("%s@%q not subscribed; subscriptions: %v", gvr.Resource, bucket, store.SubscriptionKeys())
		}
	}
	for gvr, bucket := range notWant {
		if store.IsSubscribed(gvr, bucket) {
			t.Errorf("%s@%q was subscribed but must not be; subscriptions: %v", gvr.Resource, bucket, store.SubscriptionKeys())
		}
	}
}

// The subscribe call inside ObjectsFor is the load-bearing side effect of the
// whole queue: nothing else ever starts these informers, so without it the pane
// populates only from caches some other pane happens to have warmed. In
// All-Namespaces mode every entry in the scan table is subscribed — the row
// sources AND the subscribe-only reference targets — each at the bucket
// scanEntry.bucket picks (here "" for every kind).
//
// The subscribe-only kinds belong in this assertion as much as the scanned ones:
// they produce no rows, so nothing else in the file would notice them going
// unwatched, and an unwatched target bucket silently deletes the whole
// dangling-reference family from the queue rather than failing.
func TestObjectsForSubscribesAllScannedKindsAllNamespaces(t *testing.T) {
	registerKinds(t, allKinds()...)
	store := fakeDynamicStore(t)

	// The caches are empty and syncing, so the first scan reports nothing — the
	// subscriptions are the entire point of this call.
	if rows := New().ObjectsFor(plugintest.NewFakeCluster(store), ""); len(rows) != 0 {
		t.Fatalf("first scan of an empty store returned %v, want no rows", sortedRowNames(rows))
	}

	wantSubscribed(t, store, map[schema.GroupVersionResource]string{
		testPodsGVR:         "",
		testDeploymentsGVR:  "",
		testStatefulSetsGVR: "",
		testDaemonSetsGVR:   "",
		testServicesGVR:     "",
		testNodesGVR:        "",
		testPVCsGVR:         "",
		// Subscribe-only: watched, never classified.
		testConfigMapsGVR:      "",
		testSecretsGVR:         "",
		testServiceAccountsGVR: "",
	}, nil)
}

// A namespaced pane subscribes the namespaced kinds, and only at its own bucket.
//
// Nodes are the one kind it must not touch at all: they are cluster-scoped, so
// the allNamespacesOnly `continue` — which precedes Subscribe — is what stops a
// namespaced pane from buying a cluster-wide watch a namespace-scoped user would
// be 403'd for.
//
// PVCs are the deliberate opposite, and this expectation was WRONG when it was
// written: it read "nor a PVC watch it would never read", which was true of PVC
// ROWS (their scanned entry is allNamespacesOnly and produces none here) and
// false of PVC references. A claimName is a reference target, RefExists reads an
// unwatched bucket as "cannot verify" and stays silent, so the unwatched bucket
// deleted the entire MissingPVC family from every namespaced pane — the common
// startup state. A second, subscribe-only PVC entry now watches the pane bucket,
// which is namespace-scoped and therefore costs nothing a pods watch does not.
func TestObjectsForNamespacedPaneSubscribesTheNamespacedKindsAndPVCRefs(t *testing.T) {
	registerKinds(t, allKinds()...)
	store := fakeDynamicStore(t)

	New().ObjectsFor(plugintest.NewFakeCluster(store), "default")

	wantSubscribed(t, store, map[schema.GroupVersionResource]string{
		testPodsGVR:         "default",
		testDeploymentsGVR:  "default",
		testStatefulSetsGVR: "default",
		testDaemonSetsGVR:   "default",
		testServicesGVR:     "default",
		// The reference targets, at the pane bucket: without these every
		// dangling-reference check in the pane is unverifiable and silent.
		testPVCsGVR:            "default",
		testConfigMapsGVR:      "default",
		testSecretsGVR:         "default",
		testServiceAccountsGVR: "default",
	}, map[schema.GroupVersionResource]string{
		// The pane's bucket is "default", so the "" (All-Namespaces) buckets of the
		// namespaced kinds must stay untouched.
		testPodsGVR:        "",
		testDeploymentsGVR: "",
		testPVCsGVR:        "",
		// The cluster-scoped All-Namespaces-only kind: skipped before Subscribe,
		// at either bucket.
		testNodesGVR: "",
	})
	if store.IsSubscribed(testNodesGVR, "default") {
		t.Errorf("nodes@\"default\" was subscribed; subscriptions: %v", store.SubscriptionKeys())
	}
}

// The reference-target subscriptions must be STRIPPED ones. Opening the queue in
// All-Namespaces mode starts `secrets@""` and `configmaps@""`, and those buckets
// are never rendered — only asked "does this exist" and "does it have this key" —
// so caching whole objects means holding every `helm.sh/release.v1` blob in the
// cluster (100 KB–1 MB per release revision) for the rest of the session, since
// unsubscribeGuarded refuses teardown while a ClusterPopulating pane is open.
//
// Asserted on the CACHE rather than on the call, because swapping
// SubscribeStripped back for Subscribe changes no row and no subscription key: it
// is invisible to every other test in this file.
func TestObjectsForStripsReferenceTargetPayloads(t *testing.T) {
	registerKinds(t, allKinds()...)

	secret := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "metadata": objMeta("default", "sh.helm.release.v1.app.v3"),
		"data": map[string]any{"release": "H4sIAAAA-a-very-large-blob"},
	}}
	cm := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": objMeta("default", "app-config"),
		"data": map[string]any{"app.yaml": "server:\n  port: 8080\n"},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			testPodsGVR: "PodList", testDeploymentsGVR: "DeploymentList",
			testStatefulSetsGVR: "StatefulSetList", testDaemonSetsGVR: "DaemonSetList",
			testServicesGVR: "ServiceList", testPVCsGVR: "PersistentVolumeClaimList",
			testConfigMapsGVR: "ConfigMapList", testSecretsGVR: "SecretList",
			testServiceAccountsGVR: "ServiceAccountList",
		},
		secret, cm,
	)
	store := k8s.NewStore(dyn, "test", nil)
	t.Cleanup(store.UnsubscribeAll)

	New().ObjectsFor(plugintest.NewFakeCluster(store), "default")
	waitForSync(t, store, testSecretsGVR, "default")
	waitForSync(t, store, testConfigMapsGVR, "default")

	for _, tc := range []struct {
		gvr  schema.GroupVersionResource
		name string
		key  string
	}{
		{testSecretsGVR, "sh.helm.release.v1.app.v3", "release"},
		{testConfigMapsGVR, "app-config", "app.yaml"},
	} {
		cached := store.Get(tc.gvr, "default", tc.name)
		if cached == nil {
			t.Fatalf("%s %q was not cached; existence checks need it", tc.gvr.Resource, tc.name)
		}
		data, found, _ := unstructured.NestedStringMap(cached.Object, "data")
		if !found {
			t.Fatalf("%s %q lost .data entirely; every key reference into it would read as missing", tc.gvr.Resource, tc.name)
		}
		value, ok := data[tc.key]
		if !ok {
			t.Errorf("%s %q data = %v, want the %q key retained for configMapKeyRef/secretKeyRef checks", tc.gvr.Resource, tc.name, data, tc.key)
		}
		if value != "" {
			t.Errorf("%s %q still carries its payload (%d bytes); the subscription must be stripped", tc.gvr.Resource, tc.name, len(value))
		}
	}
}

// The subscription above is only half the fix; this is the half a user sees. A
// namespaced pane — the common startup state, since defaultNs comes from the
// kubeconfig context — must report a pod's dangling claimName.
//
// It runs against a fake dynamic client rather than hand-marking the PVC bucket
// synced, deliberately: coverage here has to come from the scan's OWN
// subscription, or the test would pass with the subscription deleted and pin
// nothing. The first scan starts the informers and reports nothing (the caches
// are still syncing) — which is production behaviour too — and the row appears on
// the scan after the bucket syncs.
func TestObjectsForNamespacedPaneReportsAMissingPVC(t *testing.T) {
	registerKinds(t, allKinds()...)
	store := fakeDynamicStore(t)

	// A perfectly healthy pod: its only finding can be the dangling reference.
	pod := healthyPod("default", "api")
	_ = unstructured.SetNestedSlice(pod.Object, []any{map[string]any{
		"name":                  "data",
		"persistentVolumeClaim": map[string]any{"claimName": "data"},
	}}, "spec", "volumes")
	store.CacheUpsert(testPodsGVR, "default", pod)

	cl := plugintest.NewFakeCluster(store)
	p := New()
	if rows := p.ObjectsFor(cl, "default"); len(rows) != 0 {
		t.Fatalf("first scan (caches still syncing) returned %v, want no rows", sortedRowNames(rows))
	}
	waitForSync(t, store, testPVCsGVR, "default")

	rows := p.ObjectsFor(cl, "default")
	if len(rows) != 1 {
		t.Fatalf("ObjectsFor() returned %d rows, want 1 MissingPVC row (%v)", len(rows), sortedRowNames(rows))
	}
	for key, want := range map[string]string{
		"_severity": severityWarning,
		"_kind":     "Pod",
		"_resource": "api",
		"_category": "missing_config_ref",
		"_reason":   "MissingPVC",
		"_message":  `persistentVolumeClaim "data" not found (volume "data")`,
	} {
		if got := field(rows[0], key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

// The replica-invariance rule, at the one reference whose NAME is per-replica: a
// StatefulSet's volumeClaimTemplate claim is `<template>-<sts>-<ordinal>`, so
// three replicas name three different PVCs for one authoring problem.
//
// While the fingerprint hashed the message — which names the concrete claim —
// those three findings held three identities and the queue showed three
// `COUNT 1` rows for one incident, exactly the fan-out the fold exists to
// collapse. Fingerprinting on the VOLUME name (template-derived, identical across
// replicas) makes it one row with COUNT 3, while MESSAGE still names a real claim
// the user can go and look at.
func TestObjectsForFoldsStatefulSetPVCRefsAcrossReplicas(t *testing.T) {
	registerKinds(t, allKinds()...)

	sts := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "StatefulSet", "metadata": objMeta("default", "web"),
	}}
	stubOwner(t, &barePlugin{gvr: testStatefulSetsGVR}, sts)

	store := k8s.NewStore(nil, "test", nil)
	// A synced but empty PVC bucket: every claim below is genuinely absent.
	store.MarkSyncedForTest(testPVCsGVR, "default")
	for i := range 3 {
		pod := healthyPod("default", fmt.Sprintf("web-%d", i))
		_ = unstructured.SetNestedSlice(pod.Object, []any{map[string]any{
			"name":                  "data",
			"persistentVolumeClaim": map[string]any{"claimName": fmt.Sprintf("data-web-%d", i)},
		}}, "spec", "volumes")
		store.CacheUpsert(testPodsGVR, "default", pod)
	}

	rows := New().ObjectsFor(plugintest.NewFakeCluster(store), "default")
	if len(rows) != 1 {
		t.Fatalf("ObjectsFor() returned %d rows, want 1 folded MissingPVC row (%v)", len(rows), sortedRowNames(rows))
	}
	row := rows[0]
	if got := rowCount(t, row); got != 3 {
		t.Errorf("_count = %d, want 3 (one row for the three replicas)", got)
	}
	if got := len(rowMembers(t, row)); got != 3 {
		t.Errorf("_members holds %d entries, want the three pods", got)
	}
	for key, want := range map[string]string{
		"_kind":     "StatefulSet",
		"_resource": "web",
		"_category": "missing_config_ref",
		"_reason":   "MissingPVC",
	} {
		if got := field(row, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	// The message names ONE replica's concrete claim on behalf of all three —
	// deliberate: an abstract "the volume data" would name nothing the user can
	// look up. Only the fingerprint is replica-invariant.
	msg := field(row, "_message")
	if !strings.HasPrefix(msg, `persistentVolumeClaim "data-web-`) || !strings.HasSuffix(msg, `(volume "data")`) {
		t.Errorf("_message = %q, want it to name one concrete claim of volume %q", msg, "data")
	}
}

// waitForSync blocks until the bucket's informer has completed its initial list,
// which is what makes a reference into it verifiable.
func waitForSync(t *testing.T, store *k8s.Store, gvr schema.GroupVersionResource, namespace string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !store.HasSynced(gvr, namespace) {
		if time.Now().After(deadline) {
			t.Fatalf("%s@%q never synced; subscriptions: %v", gvr.Resource, namespace, store.SubscriptionKeys())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The classifier resolution deliberately runs BEFORE Subscribe: a kind aku cannot
// classify can contribute no rows, so it must not buy a session-long watch. That
// ordering is invisible in row assertions (an unclassifiable kind yields no rows
// either way) and only shows up here.
func TestObjectsForDoesNotSubscribeUnclassifiableKinds(t *testing.T) {
	registerKinds(t,
		&barePlugin{gvr: testPodsGVR},                            // no health interfaces at all
		&reporterOnlyPlugin{barePlugin{gvr: testDeploymentsGVR}}, // RowHealth but no HealthReason
		nodes.New(), // fully classifiable
	)
	store := fakeDynamicStore(t)

	New().ObjectsFor(plugintest.NewFakeCluster(store), "")

	wantSubscribed(t, store, map[schema.GroupVersionResource]string{
		testNodesGVR: "",
		// PVCs ARE subscribed despite having no plugin: their subscribe-only entry
		// is honoured before classifier resolution, exactly like configmaps and
		// secrets, because a reference target must be watched whether or not aku
		// can classify it.
		testPVCsGVR: "",
	}, map[schema.GroupVersionResource]string{
		testPodsGVR:        "",
		testDeploymentsGVR: "",
		// statefulsets/daemonsets have no registered plugin here at all
		// (plugin.ByGVR miss), which is the other pre-Subscribe skip.
		testStatefulSetsGVR: "",
		testDaemonSetsGVR:   "",
	})
}
