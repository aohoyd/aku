package daemonsets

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

func TestPluginName(t *testing.T) {
	p := New()
	if p.Name() != "daemonsets" {
		t.Fatalf("expected 'daemonsets', got '%s'", p.Name())
	}
	if p.ShortName() != "ds" {
		t.Fatalf("expected 'ds', got '%s'", p.ShortName())
	}
	if p.GVR().Resource != "daemonsets" {
		t.Fatalf("expected GVR resource 'daemonsets', got '%s'", p.GVR().Resource)
	}
}

func TestPluginColumns(t *testing.T) {
	p := New()
	cols := p.Columns()
	if len(cols) != 7 {
		t.Fatalf("expected 7 columns, got %d", len(cols))
	}
	if cols[0].Title != "NAME" {
		t.Fatalf("expected first column 'NAME', got '%s'", cols[0].Title)
	}
}

func TestPluginRow(t *testing.T) {
	p := New()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "DaemonSet",
			"metadata": map[string]any{
				"name":              "my-ds",
				"namespace":         "default",
				"creationTimestamp": "2024-01-01T00:00:00Z",
			},
			"status": map[string]any{
				"desiredNumberScheduled": int64(3),
				"currentNumberScheduled": int64(3),
				"numberReady":            int64(3),
				"updatedNumberScheduled": int64(3),
				"numberAvailable":        int64(3),
			},
		},
	}
	row := p.Row(obj)
	if row[0] != "my-ds" {
		t.Fatalf("expected 'my-ds', got '%s'", row[0])
	}
	if row[1] != "3" {
		t.Fatalf("expected desired '3', got '%s'", row[1])
	}
	if row[2] != "3" {
		t.Fatalf("expected current '3', got '%s'", row[2])
	}
	if row[3] != "3" {
		t.Fatalf("expected ready '3', got '%s'", row[3])
	}
	if row[4] != "3" {
		t.Fatalf("expected up-to-date '3', got '%s'", row[4])
	}
	if row[5] != "3" {
		t.Fatalf("expected available '3', got '%s'", row[5])
	}
}

func TestPluginRowPartial(t *testing.T) {
	p := New()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "DaemonSet",
			"metadata": map[string]any{
				"name":              "web",
				"namespace":         "default",
				"creationTimestamp": "2024-01-01T00:00:00Z",
			},
			"status": map[string]any{
				"desiredNumberScheduled": int64(5),
				"currentNumberScheduled": int64(4),
				"numberReady":            int64(3),
				"updatedNumberScheduled": int64(2),
				"numberAvailable":        int64(3),
			},
		},
	}
	row := p.Row(obj)
	if row[0] != "web" {
		t.Fatalf("expected 'web', got '%s'", row[0])
	}
	if row[1] != "5" {
		t.Fatalf("expected desired '5', got '%s'", row[1])
	}
	if row[3] != "3" {
		t.Fatalf("expected ready '3', got '%s'", row[3])
	}
}

func TestPluginRowHealth(t *testing.T) {
	p := New()
	tests := []struct {
		name   string
		status map[string]any
		want   plugin.Health
	}{
		{
			name: "all ready",
			status: map[string]any{
				"desiredNumberScheduled": int64(3),
				"numberReady":            int64(3),
			},
			want: plugin.Healthy,
		},
		{
			name: "short of ready",
			status: map[string]any{
				"desiredNumberScheduled": int64(3),
				"numberReady":            int64(1),
			},
			want: plugin.Warning,
		},
		{
			name: "no nodes scheduled",
			status: map[string]any{
				"desiredNumberScheduled": int64(0),
				"numberReady":            int64(0),
			},
			want: plugin.Healthy,
		},
		{
			// desiredNumberScheduled absent -> 0 -> Healthy.
			name:   "missing status",
			status: nil,
			want:   plugin.Healthy,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := &unstructured.Unstructured{Object: map[string]any{
				"metadata": map[string]any{"name": "ds", "namespace": "default"},
			}}
			if tt.status != nil {
				obj.Object["status"] = tt.status
			}
			if got := p.(plugin.HealthReporter).RowHealth(obj); got != tt.want {
				t.Fatalf("RowHealth() = %v, want %v", got, tt.want)
			}
		})
	}
}

// dsHealthFixture is one row of the RowHealth/HealthReason/HealthCategory truth
// table. There is no wantCategory field: every non-Healthy DaemonSet is
// CategoryWorkloadDegraded, so wantHealth alone determines it.
type dsHealthFixture struct {
	name       string
	obj        *unstructured.Unstructured
	wantHealth plugin.Health
	wantReason string
}

// dsHealthFixtures is shared by the health, reason and biconditional tests so
// all three provably run over the same inputs — the biconditional is only
// meaningful over fixtures whose health *and* reason are independently asserted.
var dsHealthFixtures = []dsHealthFixture{
	{
		name: "ready below desired",
		obj: healthDaemonSet(map[string]any{
			"desiredNumberScheduled": int64(5),
			"numberReady":            int64(2),
		}),
		wantHealth: plugin.Warning,
		wantReason: "2/5 ready",
	},
	{
		name: "fully ready",
		obj: healthDaemonSet(map[string]any{
			"desiredNumberScheduled": int64(3),
			"numberReady":            int64(3),
		}),
		wantHealth: plugin.Healthy,
		wantReason: "",
	},
	{
		// No node matches the selector, so nothing is expected to run — that is
		// not a failure and must stay reasonless.
		name: "desired zero",
		obj: healthDaemonSet(map[string]any{
			"desiredNumberScheduled": int64(0),
			"numberReady":            int64(0),
		}),
		wantHealth: plugin.Healthy,
		wantReason: "",
	},
	{
		// status.numberReady is omitted entirely, not zeroed — the shape a
		// DaemonSet reports before its first pod becomes ready. An explicit 0 is
		// a different object shape, and this is the one GetInt64 must survive.
		name:       "number ready absent",
		obj:        healthDaemonSet(map[string]any{"desiredNumberScheduled": int64(3)}),
		wantHealth: plugin.Warning,
		wantReason: "0/3 ready",
	},
	{
		// No status at all: desired reads 0, so this is Healthy and must stay
		// reasonless rather than panicking on the missing fields.
		name:       "missing status",
		obj:        healthDaemonSet(nil),
		wantHealth: plugin.Healthy,
		wantReason: "",
	},
}

func TestDaemonSetRowHealthFixtures(t *testing.T) {
	p := New().(*Plugin)
	for _, tc := range dsHealthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			if got := p.RowHealth(tc.obj); got != tc.wantHealth {
				t.Errorf("RowHealth = %v, want %v", got, tc.wantHealth)
			}
		})
	}
}

func TestDaemonSetHealthReason(t *testing.T) {
	p := New().(*Plugin)
	for _, tc := range dsHealthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			if got := p.HealthReason(tc.obj); got != tc.wantReason {
				t.Errorf("HealthReason = %q, want %q", got, tc.wantReason)
			}
		})
	}
}

// TestDaemonSetHealthBiconditional pins the contract the issues queue rests on:
// RowHealth != Healthy exactly when HealthReason != "". A drift here ships as a
// blank REASON cell or a broken DaemonSet silently missing from the queue.
func TestDaemonSetHealthBiconditional(t *testing.T) {
	p := New().(*Plugin)
	for _, tc := range dsHealthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			unhealthy := p.RowHealth(tc.obj) != plugin.Healthy
			hasReason := p.HealthReason(tc.obj) != ""
			if unhealthy != hasReason {
				t.Errorf("biconditional violated: RowHealth != Healthy is %v but HealthReason != \"\" is %v",
					unhealthy, hasReason)
			}
		})
	}
}

// TestDaemonSetHealthCategory asserts the classification over the very same
// fixtures RowHealth and HealthReason run on, so the three provably agree on
// identical inputs. RowHealth's only verdict is a ready shortfall, so the only
// category a DaemonSet can carry is the degraded-workload one.
func TestDaemonSetHealthCategory(t *testing.T) {
	p := New().(*Plugin)
	for _, tc := range dsHealthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			want := plugin.CategoryWorkloadDegraded
			if tc.wantHealth == plugin.Healthy {
				want = ""
			}
			if got := p.HealthCategory(tc.obj); got != want {
				t.Errorf("HealthCategory = %q, want %q", got, want)
			}
		})
	}
}

// TestDaemonSetHealthCategoryBiconditional pins the second half of the triple's
// contract: RowHealth != Healthy exactly when HealthCategory != "". "" means
// healthy, so a degraded DaemonSet returning it would vanish from the issues
// queue rather than land under CategoryUnknown.
func TestDaemonSetHealthCategoryBiconditional(t *testing.T) {
	p := New().(*Plugin)
	for _, tc := range dsHealthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			unhealthy := p.RowHealth(tc.obj) != plugin.Healthy
			hasCategory := p.HealthCategory(tc.obj) != ""
			if unhealthy != hasCategory {
				t.Errorf("biconditional violated: RowHealth != Healthy is %v but HealthCategory != \"\" is %v",
					unhealthy, hasCategory)
			}
		})
	}
}

// healthDaemonSet builds a DaemonSet fixture whose status map is attached
// verbatim, so each fixture controls exactly which fields exist. A nil map omits
// status entirely — an absent field is a different object shape from an explicit
// 0, and only the absent case exercises GetInt64's miss path.
func healthDaemonSet(status map[string]any) *unstructured.Unstructured {
	obj := map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "DaemonSet",
		"metadata":   map[string]any{"name": "agent", "namespace": "default"},
	}
	if status != nil {
		obj["status"] = status
	}
	return &unstructured.Unstructured{Object: obj}
}

func TestPluginDescribeDocument(t *testing.T) {
	p := New()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{
				"name":              "my-ds",
				"namespace":         "default",
				"creationTimestamp": "2026-02-24T10:00:00Z",
				"labels":            map[string]any{"app": "fluentd"},
			},
			"spec": map[string]any{
				"selector": map[string]any{
					"matchLabels": map[string]any{"app": "fluentd"},
				},
				"updateStrategy": map[string]any{
					"type": "RollingUpdate",
					"rollingUpdate": map[string]any{
						"maxUnavailable": 1,
						"maxSurge":       0,
					},
				},
				"template": map[string]any{
					"spec": map[string]any{
						"containers": []any{
							map[string]any{
								"name":  "fluentd",
								"image": "fluentd:v1.16",
							},
						},
					},
				},
			},
			"status": map[string]any{
				"desiredNumberScheduled": int64(3),
				"currentNumberScheduled": int64(3),
				"numberReady":            int64(3),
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
		"my-ds", "default",
		"app=fluentd",
		"RollingUpdate",
		"Pod Template:", "fluentd:", "fluentd:v1.16",
	}
	for _, want := range checks {
		if !strings.Contains(c.Raw, want) {
			t.Errorf("describe output should contain %q\n\nFull output:\n%s", want, c.Raw)
		}
	}
}

func TestPluginDescribeUncovered(t *testing.T) {
	store := k8s.NewStore(nil, "", nil)
	cmGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	secGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}

	store.CacheUpsert(cmGVR, "default", &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{"name": "app-config", "namespace": "default"},
			"data":     map[string]any{"DB_HOST": "postgres.svc"},
		},
	})
	store.CacheUpsert(secGVR, "default", &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{"name": "my-secret", "namespace": "default"},
			"data":     map[string]any{"api-key": "c2VjcmV0"},
		},
	})

	p := New()

	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{
				"name":              "fluentd",
				"namespace":         "default",
				"creationTimestamp": "2026-02-24T10:00:00Z",
			},
			"spec": map[string]any{
				"selector": map[string]any{"matchLabels": map[string]any{"app": "fluentd"}},
				"template": map[string]any{
					"spec": map[string]any{
						"containers": []any{
							map[string]any{
								"name":  "fluentd",
								"image": "fluentd:v1.16",
								"envFrom": []any{
									map[string]any{
										"configMapRef": map[string]any{"name": "app-config"},
									},
								},
								"env": []any{
									map[string]any{
										"name": "API_KEY",
										"valueFrom": map[string]any{
											"secretKeyRef": map[string]any{"name": "my-secret", "key": "api-key"},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	unc, ok := p.(plugin.Uncoverable)
	if !ok {
		t.Fatal("Plugin should implement Uncoverable")
	}

	c, err := unc.DescribeUncovered(t.Context(), plugintest.NewFakeCluster(store), obj)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.Display == "" {
		t.Fatal("display output should not be empty")
	}
	if stripped := ansi.Strip(c.Display); stripped != c.Raw {
		t.Errorf("strip invariant violated: ansi.Strip(c.Display) != raw\nstripped: %q\nraw:      %q",
			stripped, c.Raw)
	}
	if !strings.Contains(c.Raw, "app-config") {
		t.Errorf("expected 'app-config' source in uncovered output\n%s", c.Raw)
	}
	if !strings.Contains(c.Raw, "postgres.svc") {
		t.Errorf("expected resolved configmap value 'postgres.svc' in output\n%s", c.Raw)
	}
	if !strings.Contains(c.Raw, "secret") {
		t.Errorf("expected resolved secret value in output\n%s", c.Raw)
	}
	if strings.Contains(c.Raw, "<key api-key in Secret my-secret>") {
		t.Errorf("should not contain unresolved reference\n%s", c.Raw)
	}
}

func TestPluginDescribeUncoveredNilStore(t *testing.T) {
	p := &Plugin{}
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{"name": "x", "namespace": "default"},
			"spec":     map[string]any{"template": map[string]any{"spec": map[string]any{}}},
		},
	}
	unc := plugin.ResourcePlugin(p).(plugin.Uncoverable)
	if _, err := unc.DescribeUncovered(t.Context(), plugintest.NewFakeCluster(nil), obj); err != nil {
		t.Fatalf("unexpected error with nil store: %v", err)
	}
}

func TestDaemonSetDrillDown(t *testing.T) {
	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	store := k8s.NewStore(nil, "", nil)

	plugin.Reset()
	mockPods := &mockPlugin{name: "pods"}
	plugin.Register(mockPods)

	pod := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{
			"name": "my-ds-abc", "namespace": "default",
			"ownerReferences": []any{map[string]any{"uid": "ds-uid-1"}},
		},
	}}
	store.CacheUpsert(podsGVR, "default", pod)

	p := &Plugin{}
	ds := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{
			"name": "my-ds", "namespace": "default", "uid": "ds-uid-1",
		},
	}}

	childPlugin, children := p.DrillDown(plugintest.NewFakeCluster(store), ds)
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

func TestDaemonSetDrillDownNilStore(t *testing.T) {
	p := &Plugin{}
	ds := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "my-ds", "namespace": "default", "uid": "ds-uid-1"},
	}}
	childPlugin, children := p.DrillDown(plugintest.NewFakeCluster(nil), ds)
	if childPlugin != nil || children != nil {
		t.Fatal("expected nil, nil for nil store")
	}
}
