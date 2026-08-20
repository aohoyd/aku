package persistentvolumeclaims

import (
	"context"
	"strings"
	"testing"

	"github.com/aohoyd/aku/internal/k8s"
	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugin/plugintest"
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

func TestPVCPluginColumns(t *testing.T) {
	p := New()
	cols := p.Columns()
	if len(cols) != 7 {
		t.Fatalf("expected 7 columns, got %d", len(cols))
	}
}

func TestPVCPluginRow(t *testing.T) {
	p := New()
	obj := makePVC("data-pvc", "Bound", "pv-001", "10Gi", []string{"ReadWriteOnce"}, "standard")
	row := p.Row(obj)
	if row[0] != "data-pvc" {
		t.Fatalf("expected name 'data-pvc', got '%s'", row[0])
	}
	if row[1] != "Bound" {
		t.Fatalf("expected status 'Bound', got '%s'", row[1])
	}
	if row[4] != "RWO" {
		t.Fatalf("expected access modes 'RWO', got '%s'", row[4])
	}
}

func TestPVCPluginDescribe(t *testing.T) {
	p := New()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{
				"name":              "data-pvc",
				"namespace":         "default",
				"creationTimestamp": "2026-02-24T10:00:00Z",
				"labels":            map[string]any{"app": "db"},
			},
			"spec": map[string]any{
				"accessModes":      []any{"ReadWriteOnce"},
				"storageClassName": "standard",
				"volumeName":       "pv-001",
				"volumeMode":       "Filesystem",
			},
			"status": map[string]any{
				"phase": "Bound",
				"capacity": map[string]any{
					"storage": "10Gi",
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
		"data-pvc", "default", "Bound", "pv-001", "10Gi",
		"ReadWriteOnce", "standard", "Filesystem",
	}
	for _, want := range checks {
		if !strings.Contains(c.Raw, want) {
			t.Errorf("describe output should contain %q\n\nFull output:\n%s", want, c.Raw)
		}
	}
}

func TestPVCDrillDown(t *testing.T) {
	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	store := k8s.NewStore(nil, "", nil)

	plugin.Reset()
	mockPods := &mockPlugin{name: "pods"}
	plugin.Register(mockPods)

	pod := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{
			"name": "web-pod-1", "namespace": "default",
		},
		"spec": map[string]any{
			"volumes": []any{
				map[string]any{
					"name": "data",
					"persistentVolumeClaim": map[string]any{
						"claimName": "data-pvc",
					},
				},
			},
		},
	}}
	store.CacheUpsert(podsGVR, "default", pod)

	p := &Plugin{}
	pvc := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{
			"name": "data-pvc", "namespace": "default",
		},
	}}

	childPlugin, children := p.DrillDown(plugintest.NewFakeCluster(store), pvc)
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

func TestPVCDrillDownNilStore(t *testing.T) {
	p := &Plugin{}
	pvc := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "data-pvc", "namespace": "default"},
	}}
	childPlugin, children := p.DrillDown(plugintest.NewFakeCluster(nil), pvc)
	if childPlugin != nil || children != nil {
		t.Fatal("expected nil, nil for nil store")
	}
}

// healthFixture is one row of the RowHealth/HealthReason/HealthCategory truth
// table. An empty phase means the PVC carries no status.phase at all.
type healthFixture struct {
	name         string
	phase        string
	wantHealth   plugin.Health
	wantReason   string
	wantCategory plugin.Category
}

// healthFixtures is shared by the health, reason and biconditional tests so all
// three provably run over the same inputs.
var healthFixtures = []healthFixture{
	{
		name:         "bound",
		phase:        "Bound",
		wantHealth:   plugin.Healthy,
		wantReason:   "",
		wantCategory: "",
	},
	{
		name:         "pending",
		phase:        "Pending",
		wantHealth:   plugin.Warning,
		wantReason:   "Pending",
		wantCategory: plugin.CategoryPVCPending,
	},
	{
		name:         "lost",
		phase:        "Lost",
		wantHealth:   plugin.Error,
		wantReason:   "Lost",
		wantCategory: plugin.CategoryPVCLost,
	},
	{
		// Do not tint what cannot be classified.
		name:         "missing phase",
		phase:        "",
		wantHealth:   plugin.Healthy,
		wantReason:   "",
		wantCategory: "",
	},
	{
		// A phase this build has never heard of is not evidence of failure.
		name:         "unknown future phase",
		phase:        "Reconstructing",
		wantHealth:   plugin.Healthy,
		wantReason:   "",
		wantCategory: "",
	},
}

func TestPVCRowHealth(t *testing.T) {
	p := &Plugin{}
	for _, tc := range healthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			obj := makeHealthPVC(tc.phase)
			if got := p.RowHealth(obj); got != tc.wantHealth {
				t.Errorf("RowHealth = %v, want %v", got, tc.wantHealth)
			}
		})
	}
}

func TestPVCHealthReason(t *testing.T) {
	p := &Plugin{}
	for _, tc := range healthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			obj := makeHealthPVC(tc.phase)
			if got := p.HealthReason(obj); got != tc.wantReason {
				t.Errorf("HealthReason = %q, want %q", got, tc.wantReason)
			}
		})
	}
}

// TestPVCHealthBiconditional pins the contract the issues queue rests on:
// RowHealth != Healthy exactly when HealthReason != "". A drift here ships as a
// blank REASON cell or a broken PVC silently missing from the queue.
func TestPVCHealthBiconditional(t *testing.T) {
	p := &Plugin{}
	for _, tc := range healthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			obj := makeHealthPVC(tc.phase)
			unhealthy := p.RowHealth(obj) != plugin.Healthy
			hasReason := p.HealthReason(obj) != ""
			if unhealthy != hasReason {
				t.Errorf("biconditional violated: RowHealth != Healthy is %v but HealthReason != \"\" is %v", unhealthy, hasReason)
			}
		})
	}
}

// TestPVCHealthCategory asserts the classification over the very same fixtures
// RowHealth and HealthReason run on, so the three provably agree on identical
// inputs. Unlike the workload kinds, a PVC's two failure phases are genuinely
// different problems — unbound versus lost volume — so each gets its own
// category and the fixture table carries the expectation per row.
func TestPVCHealthCategory(t *testing.T) {
	p := &Plugin{}
	for _, tc := range healthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			obj := makeHealthPVC(tc.phase)
			if got := p.HealthCategory(obj); got != tc.wantCategory {
				t.Errorf("HealthCategory = %q, want %q", got, tc.wantCategory)
			}
		})
	}
}

// TestPVCHealthCategoryBiconditional pins the second half of the triple's
// contract: RowHealth != Healthy exactly when HealthCategory != "". "" means
// healthy, so a broken claim returning it would vanish from the issues queue
// rather than land under CategoryUnknown.
func TestPVCHealthCategoryBiconditional(t *testing.T) {
	p := &Plugin{}
	for _, tc := range healthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			obj := makeHealthPVC(tc.phase)
			unhealthy := p.RowHealth(obj) != plugin.Healthy
			hasCategory := p.HealthCategory(obj) != ""
			if unhealthy != hasCategory {
				t.Errorf("biconditional violated: RowHealth != Healthy is %v but HealthCategory != \"\" is %v", unhealthy, hasCategory)
			}
		})
	}
}

// TestPVCHealthCategoryUnrecognizedBrokenPhase pins the fallback: if RowHealth
// ever learns a new broken phase and this switch is not updated with it, the
// claim must land under CategoryUnknown rather than "" — "" means healthy and
// would drop a genuinely broken claim out of the queue silently. Asserted
// against the mapping helper because no fixture can produce the state while
// RowHealth and this switch agree on the phase list.
func TestPVCHealthCategoryUnrecognizedBrokenPhase(t *testing.T) {
	if got := pvcCategory("SomeFuturePhase"); got != plugin.CategoryUnknown {
		t.Errorf("pvcCategory(unrecognized) = %q, want %q", got, plugin.CategoryUnknown)
	}
}

// makeHealthPVC builds a PVC fixture with the given status.phase. An empty phase
// omits status entirely, exercising the missing-field path.
func makeHealthPVC(phase string) *unstructured.Unstructured {
	obj := map[string]any{
		"apiVersion": "v1",
		"kind":       "PersistentVolumeClaim",
		"metadata":   map[string]any{"name": "data-pvc", "namespace": "default"},
	}
	if phase != "" {
		obj["status"] = map[string]any{"phase": phase}
	}
	return &unstructured.Unstructured{Object: obj}
}

func makePVC(name, phase, volumeName, capacity string, accessModes []string, storageClass string) *unstructured.Unstructured {
	modes := make([]any, len(accessModes))
	for i, m := range accessModes {
		modes[i] = m
	}
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "PersistentVolumeClaim",
			"metadata": map[string]any{
				"name":              name,
				"namespace":         "default",
				"creationTimestamp": "2024-01-01T00:00:00Z",
			},
			"spec": map[string]any{
				"accessModes":      modes,
				"storageClassName": storageClass,
				"volumeName":       volumeName,
			},
			"status": map[string]any{
				"phase": phase,
				"capacity": map[string]any{
					"storage": capacity,
				},
			},
		},
	}
}
