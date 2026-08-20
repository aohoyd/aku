package nodes

import (
	"context"
	"strings"
	"testing"

	"github.com/aohoyd/aku/internal/k8s"
	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugin/plugintest"
	"github.com/aohoyd/aku/internal/plugins/workload"
	"github.com/aohoyd/aku/internal/render"
	"github.com/charmbracelet/x/ansi"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// mockPlugin implements plugin.ResourcePlugin for testing.
type mockPlugin struct {
	name string
}

func (m *mockPlugin) Name() string      { return m.name }
func (m *mockPlugin) ShortName() string { return m.name[:2] }
func (m *mockPlugin) GVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{}
}
func (m *mockPlugin) IsClusterScoped() bool                     { return false }
func (m *mockPlugin) Columns() []plugin.Column                  { return nil }
func (m *mockPlugin) Row(_ *unstructured.Unstructured) []string { return nil }
func (m *mockPlugin) YAML(_ *unstructured.Unstructured) (render.Content, error) {
	return render.Content{}, nil
}
func (m *mockPlugin) Describe(_ context.Context, _ *unstructured.Unstructured) (render.Content, error) {
	return render.Content{}, nil
}

func TestNodePluginColumns(t *testing.T) {
	p := New()
	cols := p.Columns()
	if len(cols) != 6 {
		t.Fatalf("expected 6 columns, got %d", len(cols))
	}
}

func TestNodePluginRow(t *testing.T) {
	p := New()
	obj := makeNode("node-1", "True", "v1.28.3")
	row := p.Row(obj)
	if row[0] != "node-1" {
		t.Fatalf("expected 'node-1', got '%s'", row[0])
	}
	if row[1] != "Ready" {
		t.Fatalf("expected 'Ready', got '%s'", row[1])
	}
	if row[3] != "v1.28.3" {
		t.Fatalf("expected 'v1.28.3', got '%s'", row[3])
	}
	if row[4] != "10.0.0.1" {
		t.Fatalf("expected '10.0.0.1', got '%s'", row[4])
	}
}

func TestNodePluginRowRoles(t *testing.T) {
	p := New()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Node",
			"metadata": map[string]any{
				"name":              "master-1",
				"creationTimestamp": "2024-01-01T00:00:00Z",
				"labels": map[string]any{
					"node-role.kubernetes.io/control-plane": "",
					"node-role.kubernetes.io/master":        "",
				},
			},
			"status": map[string]any{
				"conditions": []any{
					map[string]any{"type": "Ready", "status": "True"},
				},
				"nodeInfo": map[string]any{
					"kubeletVersion": "v1.28.3",
				},
			},
		},
	}
	row := p.Row(obj)
	roles := row[2]
	if !strings.Contains(roles, "control-plane") {
		t.Fatalf("expected roles to contain 'control-plane', got '%s'", roles)
	}
	if !strings.Contains(roles, "master") {
		t.Fatalf("expected roles to contain 'master', got '%s'", roles)
	}
}

func TestNodePluginRowMissingIP(t *testing.T) {
	p := New()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Node",
			"metadata": map[string]any{
				"name":              "node-no-ip",
				"creationTimestamp": "2024-01-01T00:00:00Z",
			},
			"status": map[string]any{
				"conditions": []any{
					map[string]any{"type": "Ready", "status": "True"},
				},
				"nodeInfo": map[string]any{
					"kubeletVersion": "v1.28.3",
				},
			},
		},
	}
	row := p.Row(obj)
	if row[4] != "<none>" {
		t.Fatalf("expected '<none>', got '%s'", row[4])
	}
}

func TestNodePluginDescribe(t *testing.T) {
	p := New()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Node",
			"metadata": map[string]any{
				"name":              "node-1",
				"creationTimestamp": "2024-01-01T00:00:00Z",
				"labels":            map[string]any{"beta.kubernetes.io/os": "linux"},
			},
			"status": map[string]any{
				"conditions": []any{
					map[string]any{"type": "Ready", "status": "True", "reason": "KubeletReady", "message": "kubelet is posting ready status"},
				},
				"addresses": []any{
					map[string]any{"type": "InternalIP", "address": "10.0.0.1"},
				},
				"capacity": map[string]any{
					"cpu":    "4",
					"memory": "8Gi",
				},
				"allocatable": map[string]any{
					"cpu":    "3800m",
					"memory": "7Gi",
				},
				"nodeInfo": map[string]any{
					"operatingSystem":         "linux",
					"architecture":            "amd64",
					"kernelVersion":           "5.15.0",
					"containerRuntimeVersion": "containerd://1.6.0",
					"kubeletVersion":          "v1.28.3",
				},
			},
			"spec": map[string]any{
				"taints": []any{
					map[string]any{"key": "node-role.kubernetes.io/master", "effect": "NoSchedule"},
				},
			},
		},
	}

	c, err := p.Describe(t.Context(), obj)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.Display == "" {
		t.Fatal("display output should not be empty")
	}
	if stripped := ansi.Strip(c.Display); stripped != c.Raw {
		t.Errorf("strip invariant violated: ansi.Strip(c.Display) != raw\nstripped: %q\nraw:      %q", stripped, c.Raw)
	}

	checks := []string{
		"node-1",
		"Ready", "True", "KubeletReady",
		"10.0.0.1",
		"cpu", "memory",
		"linux", "amd64", "5.15.0",
		"v1.28.3",
		"NoSchedule",
	}
	for _, want := range checks {
		if !strings.Contains(c.Raw, want) {
			t.Errorf("describe output should contain %q\n\nFull output:\n%s", want, c.Raw)
		}
	}
}

func TestNodeDrillDown(t *testing.T) {
	store := k8s.NewStore(nil, "", nil)

	plugin.Reset()
	mockPods := &mockPlugin{name: "pods"}
	plugin.Register(mockPods)

	pod1 := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{
			"name": "nginx-pod-1", "namespace": "default",
		},
		"spec": map[string]any{
			"nodeName": "node-1",
		},
	}}
	store.CacheUpsert(workload.PodsGVR, "", pod1)

	p := &Plugin{}
	node := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{
			"name": "node-1",
		},
	}}

	childPlugin, children := p.DrillDown(plugintest.NewFakeCluster(store), node)
	if childPlugin == nil {
		t.Fatal("expected child plugin, got nil")
	}
	if childPlugin.Name() != "pods" {
		t.Fatalf("expected child plugin 'pods', got %q", childPlugin.Name())
	}
	if len(children) != 1 {
		t.Fatalf("expected 1 child pod, got %d", len(children))
	}
}

func TestNodeDrillDownNilStore(t *testing.T) {
	p := &Plugin{}
	node := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "node-1"},
	}}
	childPlugin, children := p.DrillDown(plugintest.NewFakeCluster(nil), node)
	if childPlugin != nil || children != nil {
		t.Fatal("expected nil, nil for nil store")
	}
}

// nodeCond is a condition fixture: a type and its status string.
type nodeCond struct{ typ, status string }

// healthFixture is one row of the RowHealth/HealthReason/HealthCategory truth
// table. There is no wantCategory field: both of RowHealth's non-Healthy
// verdicts — the Ready check and the pressure check — are node_not_ready, so
// wantHealth alone determines it. See HealthCategory for why pressure shares
// the category rather than getting one of its own.
type healthFixture struct {
	name          string
	conds         []nodeCond // nil means the node carries no status at all
	unschedulable bool
	wantHealth    plugin.Health
	wantReason    string
}

// healthFixtures is shared by the health, reason and biconditional tests so all
// three provably run over the same inputs.
var healthFixtures = []healthFixture{
	{
		name:       "ready no pressure",
		conds:      []nodeCond{{"Ready", "True"}, {"MemoryPressure", "False"}, {"DiskPressure", "False"}, {"PIDPressure", "False"}},
		wantHealth: plugin.Healthy,
		wantReason: "",
	},
	{
		name:       "ready false",
		conds:      []nodeCond{{"Ready", "False"}},
		wantHealth: plugin.Error,
		wantReason: "NotReady",
	},
	{
		name:       "ready unknown",
		conds:      []nodeCond{{"Ready", "Unknown"}},
		wantHealth: plugin.Error,
		wantReason: "Unknown",
	},
	{
		name:       "no ready condition",
		conds:      []nodeCond{{"MemoryPressure", "False"}},
		wantHealth: plugin.Error,
		wantReason: "Unknown",
	},
	{
		name:       "memory pressure",
		conds:      []nodeCond{{"Ready", "True"}, {"MemoryPressure", "True"}},
		wantHealth: plugin.Warning,
		wantReason: "MemoryPressure",
	},
	{
		name:       "disk pressure",
		conds:      []nodeCond{{"Ready", "True"}, {"DiskPressure", "True"}},
		wantHealth: plugin.Warning,
		wantReason: "DiskPressure",
	},
	{
		name:       "pid pressure",
		conds:      []nodeCond{{"Ready", "True"}, {"PIDPressure", "True"}},
		wantHealth: plugin.Warning,
		wantReason: "PIDPressure",
	},
	{
		// Ready wins: a NotReady node under pressure is broken, not transitional.
		name:       "not ready and memory pressure",
		conds:      []nodeCond{{"Ready", "False"}, {"MemoryPressure", "True"}},
		wantHealth: plugin.Error,
		wantReason: "NotReady",
	},
	{
		// Cordoning is a deliberate admin action, not a failure.
		name:          "cordoned and ready",
		conds:         []nodeCond{{"Ready", "True"}},
		unschedulable: true,
		wantHealth:    plugin.Healthy,
		wantReason:    "",
	},
	{
		name:          "cordoned and not ready",
		conds:         []nodeCond{{"Ready", "False"}},
		unschedulable: true,
		wantHealth:    plugin.Error,
		wantReason:    "NotReady",
	},
	{
		name:       "missing status",
		conds:      nil,
		wantHealth: plugin.Error,
		wantReason: "Unknown",
	},
}

func TestNodeRowHealth(t *testing.T) {
	p := &Plugin{}
	for _, tc := range healthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			obj := makeHealthNode(tc.conds, tc.unschedulable)
			if got := p.RowHealth(obj); got != tc.wantHealth {
				t.Errorf("RowHealth = %v, want %v", got, tc.wantHealth)
			}
		})
	}
}

func TestNodeHealthReason(t *testing.T) {
	p := &Plugin{}
	for _, tc := range healthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			obj := makeHealthNode(tc.conds, tc.unschedulable)
			if got := p.HealthReason(obj); got != tc.wantReason {
				t.Errorf("HealthReason = %q, want %q", got, tc.wantReason)
			}
		})
	}
}

// TestNodeHealthBiconditional pins the contract the issues queue rests on:
// RowHealth != Healthy exactly when HealthReason != "". A drift here ships as a
// blank REASON cell or a broken node silently missing from the queue.
func TestNodeHealthBiconditional(t *testing.T) {
	p := &Plugin{}
	for _, tc := range healthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			obj := makeHealthNode(tc.conds, tc.unschedulable)
			unhealthy := p.RowHealth(obj) != plugin.Healthy
			hasReason := p.HealthReason(obj) != ""
			if unhealthy != hasReason {
				t.Errorf("biconditional violated: RowHealth != Healthy is %v but HealthReason != \"\" is %v", unhealthy, hasReason)
			}
		})
	}
}

// TestNodeHealthCategory asserts the classification over the very same fixtures
// RowHealth and HealthReason run on, so the three provably agree on identical
// inputs — including the pressure fixtures, which are Warning yet still fold
// under the single node category.
func TestNodeHealthCategory(t *testing.T) {
	p := &Plugin{}
	for _, tc := range healthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			obj := makeHealthNode(tc.conds, tc.unschedulable)
			want := plugin.CategoryNodeNotReady
			if tc.wantHealth == plugin.Healthy {
				want = ""
			}
			if got := p.HealthCategory(obj); got != want {
				t.Errorf("HealthCategory = %q, want %q", got, want)
			}
		})
	}
}

// TestNodeHealthCategoryBiconditional pins the second half of the triple's
// contract: RowHealth != Healthy exactly when HealthCategory != "". "" means
// healthy, so a broken node returning it would vanish from the issues queue
// rather than land under CategoryUnknown.
func TestNodeHealthCategoryBiconditional(t *testing.T) {
	p := &Plugin{}
	for _, tc := range healthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			obj := makeHealthNode(tc.conds, tc.unschedulable)
			unhealthy := p.RowHealth(obj) != plugin.Healthy
			hasCategory := p.HealthCategory(obj) != ""
			if unhealthy != hasCategory {
				t.Errorf("biconditional violated: RowHealth != Healthy is %v but HealthCategory != \"\" is %v", unhealthy, hasCategory)
			}
		})
	}
}

// makeHealthNode builds a Node fixture from an ordered condition list. A nil
// conds slice omits status entirely, exercising the missing-field paths.
func makeHealthNode(conds []nodeCond, unschedulable bool) *unstructured.Unstructured {
	obj := map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": "node-1"},
	}
	if conds != nil {
		items := make([]any, 0, len(conds))
		for _, c := range conds {
			items = append(items, map[string]any{"type": c.typ, "status": c.status})
		}
		obj["status"] = map[string]any{"conditions": items}
	}
	if unschedulable {
		obj["spec"] = map[string]any{"unschedulable": true}
	}
	return &unstructured.Unstructured{Object: obj}
}

func makeNode(name, readyStatus, version string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Node",
			"metadata": map[string]any{
				"name":              name,
				"creationTimestamp": "2024-01-01T00:00:00Z",
			},
			"status": map[string]any{
				"conditions": []any{
					map[string]any{"type": "Ready", "status": readyStatus},
				},
				"addresses": []any{
					map[string]any{"type": "InternalIP", "address": "10.0.0.1"},
				},
				"nodeInfo": map[string]any{
					"kubeletVersion": version,
				},
			},
		},
	}
}
