package statefulsets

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
	if p.Name() != "statefulsets" {
		t.Fatalf("expected 'statefulsets', got '%s'", p.Name())
	}
	if p.ShortName() != "sts" {
		t.Fatalf("expected 'sts', got '%s'", p.ShortName())
	}
	if p.GVR().Resource != "statefulsets" {
		t.Fatalf("expected GVR resource 'statefulsets', got '%s'", p.GVR().Resource)
	}
}

func TestPluginColumns(t *testing.T) {
	p := New()
	cols := p.Columns()
	if len(cols) != 3 {
		t.Fatalf("expected 3 columns, got %d", len(cols))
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
			"kind":       "StatefulSet",
			"metadata": map[string]any{
				"name":              "my-sts",
				"namespace":         "default",
				"creationTimestamp": "2024-01-01T00:00:00Z",
			},
			"spec": map[string]any{
				"replicas": int64(3),
			},
			"status": map[string]any{
				"readyReplicas": int64(3),
			},
		},
	}
	row := p.Row(obj)
	if row[0] != "my-sts" {
		t.Fatalf("expected 'my-sts', got '%s'", row[0])
	}
	if row[1] != "3/3" {
		t.Fatalf("expected ready '3/3', got '%s'", row[1])
	}
}

func TestPluginRowPartial(t *testing.T) {
	p := New()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "StatefulSet",
			"metadata": map[string]any{
				"name":              "web",
				"namespace":         "default",
				"creationTimestamp": "2024-01-01T00:00:00Z",
			},
			"spec": map[string]any{
				"replicas": int64(3),
			},
			"status": map[string]any{
				"readyReplicas": int64(1),
			},
		},
	}
	row := p.Row(obj)
	if row[0] != "web" {
		t.Fatalf("expected 'web', got '%s'", row[0])
	}
	if row[1] != "1/3" {
		t.Fatalf("expected ready '1/3', got '%s'", row[1])
	}
}

func TestPluginRowHealth(t *testing.T) {
	p := New()
	tests := []struct {
		name   string
		status map[string]any
		spec   map[string]any
		want   plugin.Health
	}{
		{
			name:   "all ready",
			spec:   map[string]any{"replicas": int64(3)},
			status: map[string]any{"readyReplicas": int64(3)},
			want:   plugin.Healthy,
		},
		{
			name:   "short of replicas",
			spec:   map[string]any{"replicas": int64(3)},
			status: map[string]any{"readyReplicas": int64(1)},
			want:   plugin.Warning,
		},
		{
			name:   "scaled to zero",
			spec:   map[string]any{"replicas": int64(0)},
			status: map[string]any{"readyReplicas": int64(0)},
			want:   plugin.Healthy,
		},
		{
			name: "missing status with desired",
			spec: map[string]any{"replicas": int64(2)},
			want: plugin.Warning,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := &unstructured.Unstructured{Object: map[string]any{
				"metadata": map[string]any{"name": "sts", "namespace": "default"},
			}}
			if tt.spec != nil {
				obj.Object["spec"] = tt.spec
			}
			if tt.status != nil {
				obj.Object["status"] = tt.status
			}
			if got := p.(plugin.HealthReporter).RowHealth(obj); got != tt.want {
				t.Fatalf("RowHealth() = %v, want %v", got, tt.want)
			}
		})
	}
}

// stsHealthFixture is one row of the RowHealth/HealthReason/HealthCategory
// truth table. There is no wantCategory field: every non-Healthy StatefulSet is
// CategoryWorkloadDegraded, so wantHealth alone determines it.
type stsHealthFixture struct {
	name       string
	obj        *unstructured.Unstructured
	wantHealth plugin.Health
	wantReason string
}

// stsHealthFixtures is shared by the health, reason and biconditional tests so
// all three provably run over the same inputs — the biconditional is only
// meaningful over fixtures whose health *and* reason are independently asserted.
var stsHealthFixtures = []stsHealthFixture{
	{
		name: "ready below desired",
		obj: healthStatefulSet(map[string]any{"replicas": int64(5)},
			map[string]any{"readyReplicas": int64(2)}),
		wantHealth: plugin.Warning,
		wantReason: "2/5 ready",
	},
	{
		name: "fully ready",
		obj: healthStatefulSet(map[string]any{"replicas": int64(3)},
			map[string]any{"readyReplicas": int64(3)}),
		wantHealth: plugin.Healthy,
		wantReason: "",
	},
	{
		// WorkloadHealth calls desired 0 Healthy, so a deliberately scaled-down
		// StatefulSet must not report a reason either.
		name: "scaled to zero",
		obj: healthStatefulSet(map[string]any{"replicas": int64(0)},
			map[string]any{"readyReplicas": int64(0)}),
		wantHealth: plugin.Healthy,
		wantReason: "",
	},
	{
		// status.readyReplicas is omitted entirely, not zeroed — the shape a
		// StatefulSet reports before its first pod becomes ready. An explicit 0
		// is a different object shape, and this is the one GetInt64 must survive.
		name:       "ready replicas absent",
		obj:        healthStatefulSet(map[string]any{"replicas": int64(3)}, map[string]any{}),
		wantHealth: plugin.Warning,
		wantReason: "0/3 ready",
	},
	{
		name:       "missing status",
		obj:        healthStatefulSet(map[string]any{"replicas": int64(2)}, nil),
		wantHealth: plugin.Warning,
		wantReason: "0/2 ready",
	},
	{
		// Neither spec nor status present: desired reads 0, so this is Healthy
		// and must stay reasonless rather than panicking on the missing fields.
		name:       "no spec and no status",
		obj:        healthStatefulSet(nil, nil),
		wantHealth: plugin.Healthy,
		wantReason: "",
	},
}

func TestStatefulSetRowHealthFixtures(t *testing.T) {
	p := New().(*Plugin)
	for _, tc := range stsHealthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			if got := p.RowHealth(tc.obj); got != tc.wantHealth {
				t.Errorf("RowHealth = %v, want %v", got, tc.wantHealth)
			}
		})
	}
}

func TestStatefulSetHealthReason(t *testing.T) {
	p := New().(*Plugin)
	for _, tc := range stsHealthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			if got := p.HealthReason(tc.obj); got != tc.wantReason {
				t.Errorf("HealthReason = %q, want %q", got, tc.wantReason)
			}
		})
	}
}

// TestStatefulSetHealthBiconditional pins the contract the issues queue rests
// on: RowHealth != Healthy exactly when HealthReason != "". A drift here ships
// as a blank REASON cell or a broken StatefulSet silently missing from the queue.
func TestStatefulSetHealthBiconditional(t *testing.T) {
	p := New().(*Plugin)
	for _, tc := range stsHealthFixtures {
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

// TestStatefulSetHealthCategory asserts the classification over the very same
// fixtures RowHealth and HealthReason run on, so the three provably agree on
// identical inputs. RowHealth's only verdict is a replica shortfall, so the
// only category a StatefulSet can carry is the degraded-workload one.
func TestStatefulSetHealthCategory(t *testing.T) {
	p := New().(*Plugin)
	for _, tc := range stsHealthFixtures {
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

// TestStatefulSetHealthCategoryBiconditional pins the second half of the
// triple's contract: RowHealth != Healthy exactly when HealthCategory != "".
// "" means healthy, so a degraded StatefulSet returning it would vanish from
// the issues queue rather than land under CategoryUnknown.
func TestStatefulSetHealthCategoryBiconditional(t *testing.T) {
	p := New().(*Plugin)
	for _, tc := range stsHealthFixtures {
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

// healthStatefulSet builds a StatefulSet fixture whose spec and status maps are
// attached verbatim, so each fixture controls exactly which fields exist. A nil
// map omits that section entirely — an absent field is a different object shape
// from an explicit 0, and only the absent case exercises GetInt64's miss path.
func healthStatefulSet(spec, status map[string]any) *unstructured.Unstructured {
	obj := map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "StatefulSet",
		"metadata":   map[string]any{"name": "db", "namespace": "default"},
	}
	if spec != nil {
		obj["spec"] = spec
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
				"name":              "my-sts",
				"namespace":         "default",
				"creationTimestamp": "2026-02-24T10:00:00Z",
				"labels":            map[string]any{"app": "redis"},
			},
			"spec": map[string]any{
				"replicas": int64(3),
				"selector": map[string]any{
					"matchLabels": map[string]any{"app": "redis"},
				},
				"updateStrategy": map[string]any{
					"type": "RollingUpdate",
					"rollingUpdate": map[string]any{
						"partition": int64(0),
					},
				},
				"template": map[string]any{
					"spec": map[string]any{
						"containers": []any{
							map[string]any{
								"name":  "redis",
								"image": "redis:7.0",
							},
						},
					},
				},
				"volumeClaimTemplates": []any{
					map[string]any{
						"metadata": map[string]any{"name": "data"},
						"spec": map[string]any{
							"accessModes": []any{"ReadWriteOnce"},
							"resources": map[string]any{
								"requests": map[string]any{
									"storage": "10Gi",
								},
							},
						},
					},
				},
			},
			"status": map[string]any{
				"replicas":      int64(3),
				"readyReplicas": int64(3),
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
		"my-sts", "default",
		"app=redis",
		"Replicas:", "3",
		"RollingUpdate",
		"Pod Template:", "redis:", "redis:7.0",
		"Volume Claim Templates:", "data",
		"ReadWriteOnce", "10Gi",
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
				"name":              "redis",
				"namespace":         "default",
				"creationTimestamp": "2026-02-24T10:00:00Z",
			},
			"spec": map[string]any{
				"replicas": int64(3),
				"selector": map[string]any{"matchLabels": map[string]any{"app": "redis"}},
				"template": map[string]any{
					"spec": map[string]any{
						"containers": []any{
							map[string]any{
								"name":  "redis",
								"image": "redis:7.0",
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

func TestStatefulSetDrillDown(t *testing.T) {
	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	store := k8s.NewStore(nil, "", nil)

	plugin.Reset()
	mockPods := &mockPlugin{name: "pods"}
	plugin.Register(mockPods)

	pod := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{
			"name": "my-sts-0", "namespace": "default",
			"ownerReferences": []any{map[string]any{"uid": "sts-uid-1"}},
		},
	}}
	store.CacheUpsert(podsGVR, "default", pod)

	p := &Plugin{}
	sts := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{
			"name": "my-sts", "namespace": "default", "uid": "sts-uid-1",
		},
	}}

	childPlugin, children := p.DrillDown(plugintest.NewFakeCluster(store), sts)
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

func TestStatefulSetDrillDownNilStore(t *testing.T) {
	p := &Plugin{}
	sts := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "my-sts", "namespace": "default", "uid": "sts-uid-1"},
	}}
	childPlugin, children := p.DrillDown(plugintest.NewFakeCluster(nil), sts)
	if childPlugin != nil || children != nil {
		t.Fatal("expected nil, nil for nil store")
	}
}
