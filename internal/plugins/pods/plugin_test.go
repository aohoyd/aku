package pods

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/aohoyd/aku/internal/k8s"
	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugin/plugintest"
	"github.com/aohoyd/aku/internal/plugins/containers"
	"github.com/charmbracelet/x/ansi"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestPluginMetadata(t *testing.T) {
	p := New()
	if p.Name() != "pods" {
		t.Fatalf("expected 'pods', got '%s'", p.Name())
	}
	if p.ShortName() != "po" {
		t.Fatalf("expected 'po', got '%s'", p.ShortName())
	}
	if p.GVR().Resource != "pods" {
		t.Fatalf("expected GVR resource 'pods', got '%s'", p.GVR().Resource)
	}
}

func TestPluginColumns(t *testing.T) {
	p := New()
	cols := p.Columns()
	if len(cols) != 6 {
		t.Fatalf("expected 6 columns, got %d", len(cols))
	}
	if cols[0].Title != "NAME" {
		t.Fatalf("expected first column 'NAME', got '%s'", cols[0].Title)
	}
	if cols[4].Title != "IP" {
		t.Fatalf("expected column 4 'IP', got '%s'", cols[4].Title)
	}
	if cols[5].Title != "AGE" {
		t.Fatalf("expected column 5 'AGE', got '%s'", cols[5].Title)
	}
}

func TestPluginRow(t *testing.T) {
	p := New()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{
				"name":              "test-pod",
				"namespace":         "default",
				"creationTimestamp": "2026-02-24T10:00:00Z",
			},
			"status": map[string]any{
				"phase": "Running",
				"podIP": "10.0.0.5",
				"containerStatuses": []any{
					map[string]any{
						"ready":        true,
						"restartCount": int64(0),
					},
				},
			},
			"spec": map[string]any{
				"containers": []any{
					map[string]any{"name": "main"},
				},
			},
		},
	}
	row := p.Row(obj)
	if row[0] != "test-pod" {
		t.Fatalf("expected name 'test-pod', got '%s'", row[0])
	}
	if row[1] != "1/1" {
		t.Fatalf("expected ready '1/1', got '%s'", row[1])
	}
	if ansi.Strip(row[2]) != "Running" {
		t.Fatalf("expected status 'Running', got '%s'", ansi.Strip(row[2]))
	}
	if row[3] != "0" {
		t.Fatalf("expected restarts '0', got '%s'", row[3])
	}
	if row[4] != "10.0.0.5" {
		t.Fatalf("expected IP '10.0.0.5', got '%s'", row[4])
	}
}

func TestPluginYAML(t *testing.T) {
	p := New()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata":   map[string]any{"name": "test"},
		},
	}
	c, err := p.YAML(obj)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.Raw == "" {
		t.Fatal("YAML should not be empty")
	}
}

func TestPluginCrashLoopBackOff(t *testing.T) {
	p := New()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"status": map[string]any{
				"phase": "Running",
				"containerStatuses": []any{
					map[string]any{
						"state": map[string]any{
							"waiting": map[string]any{
								"reason": "CrashLoopBackOff",
							},
						},
						"ready":        false,
						"restartCount": int64(5),
					},
				},
			},
			"spec": map[string]any{
				"containers": []any{
					map[string]any{"name": "main"},
				},
			},
		},
	}
	row := p.Row(obj)
	if ansi.Strip(row[2]) != "CrashLoopBackOff" {
		t.Fatalf("expected 'CrashLoopBackOff', got '%s'", ansi.Strip(row[2]))
	}
	if row[3] != "5" {
		t.Fatalf("expected restarts '5', got '%s'", row[3])
	}
}

func TestPluginSortValueStatus(t *testing.T) {
	p := New().(*Plugin)
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"status": map[string]any{
				"phase": "Running",
			},
		},
	}
	v := p.SortValue(obj, "STATUS")
	if v != "Running" {
		t.Fatalf("expected 'Running', got %q", v)
	}
}

func TestPluginSortValueFallback(t *testing.T) {
	p := New().(*Plugin)
	obj := &unstructured.Unstructured{
		Object: map[string]any{},
	}
	// NAME and AGE return "" to fall back to built-in handling
	if v := p.SortValue(obj, "NAME"); v != "" {
		t.Fatalf("expected empty for NAME (built-in fallback), got %q", v)
	}
	if v := p.SortValue(obj, "AGE"); v != "" {
		t.Fatalf("expected empty for AGE (built-in fallback), got %q", v)
	}
	if v := p.SortValue(obj, "UNKNOWN"); v != "" {
		t.Fatalf("expected empty for unknown column, got %q", v)
	}
}

func TestPluginRowMissingPodIP(t *testing.T) {
	p := New()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{
				"name":              "no-ip-pod",
				"namespace":         "default",
				"creationTimestamp": "2026-02-24T10:00:00Z",
			},
			"status": map[string]any{
				"phase": "Pending",
			},
			"spec": map[string]any{
				"containers": []any{
					map[string]any{"name": "main"},
				},
			},
		},
	}
	row := p.Row(obj)
	if row[4] != "<none>" {
		t.Fatalf("expected IP '<none>', got '%s'", row[4])
	}
}

func TestPluginSortValueIP(t *testing.T) {
	p := New().(*Plugin)
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"status": map[string]any{
				"podIP": "10.0.0.5",
			},
		},
	}
	v := p.SortValue(obj, "IP")
	if v != "10.0.0.5" {
		t.Fatalf("expected '10.0.0.5', got %q", v)
	}
}

func TestPluginDescribeDocument(t *testing.T) {
	p := New()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{
				"name":              "test-pod",
				"namespace":         "default",
				"creationTimestamp": "2026-02-24T10:00:00Z",
				"labels":            map[string]any{"app": "nginx"},
				"annotations":       map[string]any{"note": "test"},
				"ownerReferences": []any{
					map[string]any{"kind": "ReplicaSet", "name": "nginx-abc123"},
				},
			},
			"spec": map[string]any{
				"nodeName":           "node-1",
				"serviceAccountName": "default",
				"containers": []any{
					map[string]any{
						"name":  "nginx",
						"image": "nginx:1.25",
						"ports": []any{
							map[string]any{"containerPort": int64(80), "protocol": "TCP", "name": "http"},
							map[string]any{"containerPort": int64(9090), "protocol": "TCP", "name": "metrics"},
						},
						"resources": map[string]any{
							"limits":   map[string]any{"cpu": "500m", "memory": "128Mi"},
							"requests": map[string]any{"cpu": "250m", "memory": "64Mi"},
						},
						"env": []any{
							map[string]any{"name": "LOG_LEVEL", "value": "DEBUG"},
							map[string]any{"name": "DB_HOST", "value": "localhost"},
							map[string]any{
								"name": "SECRET_KEY",
								"valueFrom": map[string]any{
									"secretKeyRef": map[string]any{"name": "my-secret", "key": "api-key"},
								},
							},
						},
						"envFrom": []any{
							map[string]any{
								"configMapRef": map[string]any{"name": "app-config"},
							},
						},
						"livenessProbe": map[string]any{
							"httpGet": map[string]any{
								"path": "/healthz", "port": int64(8080), "scheme": "HTTP",
							},
							"initialDelaySeconds": int64(10),
							"timeoutSeconds":      int64(5),
							"periodSeconds":       int64(30),
							"successThreshold":    int64(1),
							"failureThreshold":    int64(3),
						},
						"readinessProbe": map[string]any{
							"tcpSocket":     map[string]any{"port": int64(80)},
							"periodSeconds": int64(10),
						},
					},
				},
				"initContainers": []any{
					map[string]any{
						"name":  "init-db",
						"image": "busybox:1.36",
						"env": []any{
							map[string]any{"name": "DB_URL", "value": "postgres://db:5432"},
						},
					},
				},
				"ephemeralContainers": []any{
					map[string]any{
						"name":  "debugger",
						"image": "busybox:latest",
					},
				},
				"volumes": []any{
					map[string]any{
						"name":      "config",
						"configMap": map[string]any{"name": "my-config"},
					},
				},
				"tolerations": []any{
					map[string]any{
						"key":               "node.kubernetes.io/not-ready",
						"operator":          "Exists",
						"effect":            "NoExecute",
						"tolerationSeconds": int64(300),
					},
				},
			},
			"status": map[string]any{
				"phase":    "Running",
				"podIP":    "10.0.0.5",
				"hostIP":   "192.168.1.1",
				"qosClass": "Burstable",
				"containerStatuses": []any{
					map[string]any{
						"name":         "nginx",
						"ready":        true,
						"restartCount": int64(2),
						"state": map[string]any{
							"running": map[string]any{
								"startedAt": "2026-02-24T10:01:00Z",
							},
						},
						"lastState": map[string]any{
							"terminated": map[string]any{
								"reason":     "OOMKilled",
								"exitCode":   int64(137),
								"startedAt":  "2026-02-24T09:50:00Z",
								"finishedAt": "2026-02-24T10:00:00Z",
							},
						},
					},
				},
				"initContainerStatuses": []any{
					map[string]any{
						"name":         "init-db",
						"ready":        false,
						"restartCount": int64(0),
						"state": map[string]any{
							"terminated": map[string]any{
								"reason":   "Completed",
								"exitCode": int64(0),
							},
						},
					},
				},
				"ephemeralContainerStatuses": []any{
					map[string]any{
						"name":         "debugger",
						"ready":        false,
						"restartCount": int64(0),
						"state": map[string]any{
							"running": map[string]any{
								"startedAt": "2026-02-24T11:00:00Z",
							},
						},
					},
				},
				"conditions": []any{
					map[string]any{"type": "Ready", "status": "True"},
					map[string]any{"type": "PodScheduled", "status": "True"},
				},
			},
		},
	}

	c, err := p.Describe(t.Context(), obj)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.Raw == "" {
		t.Fatal("raw output should not be empty")
	}
	if c.Display == "" {
		t.Fatal("display output should not be empty")
	}
	if stripped := ansi.Strip(c.Display); stripped != c.Raw {
		t.Errorf("strip invariant violated: ansi.Strip(c.Display) != raw\nstripped: %q\nraw:      %q", stripped, c.Raw)
	}

	checks := []string{
		"test-pod", "default", "node-1", "Running", "10.0.0.5",
		"default",
		"Burstable",
		"ReplicaSet/nginx-abc123",
		"app=nginx",
		"Containers:", "nginx:", "nginx:1.25",
		"Ports:", "80/TCP (http)", "9090/TCP (metrics)",
		// Probes
		"Liveness:", "http-get http://:8080/healthz", "delay=10s", "timeout=5s",
		"Readiness:", "tcp-socket :80", "period=10s",
		// Environment Variables from
		"Environment Variables from:",
		"app-config", "ConfigMap  Optional: false",
		// Environment as kv pairs
		"Environment:",
		"LOG_LEVEL:", "DEBUG",
		"DB_HOST:", "localhost",
		"SECRET_KEY:", "<key api-key in Secret my-secret>",
		// Last state
		"Last State:", "Terminated",
		"OOMKilled", "137",
		// Init containers
		"Init Containers:", "init-db:", "busybox:1.36",
		"DB_URL:", "postgres://db:5432",
		"Completed",
		// Ephemeral containers
		"Ephemeral Containers:", "debugger:", "busybox:latest",
		"Conditions:", "Ready",
		"Volumes:", "config:", "ConfigMap",
		"Tolerations:",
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
				"name":              "test-pod",
				"namespace":         "default",
				"creationTimestamp": "2026-02-24T10:00:00Z",
			},
			"spec": map[string]any{
				"containers": []any{
					map[string]any{
						"name":  "app",
						"image": "nginx",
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
			"status": map[string]any{
				"phase": "Running",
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
		t.Errorf("strip invariant violated: ansi.Strip(c.Display) != raw\nstripped: %q\nraw:      %q", stripped, c.Raw)
	}

	// envFrom resolved values should appear nested under source
	if !strings.Contains(c.Raw, "Environment Variables from:") {
		t.Errorf("expected 'Environment Variables from:' section in uncovered output\n%s", c.Raw)
	}
	if !strings.Contains(c.Raw, "app-config") {
		t.Errorf("expected 'app-config' source in uncovered output\n%s", c.Raw)
	}
	if !strings.Contains(c.Raw, "postgres.svc") {
		t.Errorf("expected resolved configmap value 'postgres.svc' in output\n%s", c.Raw)
	}

	// Direct valueFrom should still be resolved
	if !strings.Contains(c.Raw, "secret") {
		t.Errorf("expected resolved secret value 'secret' in output\n%s", c.Raw)
	}
	if strings.Contains(c.Raw, "<key api-key in Secret my-secret>") {
		t.Errorf("should not contain unresolved reference\n%s", c.Raw)
	}
}

func TestPluginDescribeUncoveredVolumes(t *testing.T) {
	cmGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	secGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}

	tests := []struct {
		name        string
		volume      map[string]any
		wantPresent []string
		wantAbsent  []string
	}{
		{
			name: "secret volume reveals decoded data",
			volume: map[string]any{
				"name":   "creds",
				"secret": map[string]any{"secretName": "db"},
			},
			wantPresent: []string{"creds:", "SecretName", "db", "password", "s3cret"},
			// guard against the undecoded base64 leaking alongside the decoded value
			wantAbsent: []string{"czNjcmV0"},
		},
		{
			name: "secret volume with items subset honors path",
			volume: map[string]any{
				"name": "creds",
				"secret": map[string]any{
					"secretName": "db",
					"items": []any{
						map[string]any{"key": "password", "path": "pw"},
					},
				},
			},
			wantPresent: []string{"creds:", "pw", "s3cret"},
			wantAbsent:  []string{"username"},
		},
		{
			name: "configMap volume reveals data",
			volume: map[string]any{
				"name":      "cfg",
				"configMap": map[string]any{"name": "app"},
			},
			wantPresent: []string{"cfg:", "Name", "app", "mode", "prod"},
		},
		{
			name: "configMap volume with items subset",
			volume: map[string]any{
				"name": "cfg",
				"configMap": map[string]any{
					"name":  "app",
					"items": []any{map[string]any{"key": "mode", "path": "MODE"}},
				},
			},
			wantPresent: []string{"cfg:", "MODE", "prod"},
			wantAbsent:  []string{"other"},
		},
		{
			name: "secret volume with item missing path falls back to key",
			volume: map[string]any{
				"name": "creds",
				"secret": map[string]any{
					"secretName": "db",
					"items":      []any{map[string]any{"key": "password"}},
				},
			},
			wantPresent: []string{"creds:", "password", "s3cret"},
			wantAbsent:  []string{"username"},
		},
		{
			name: "secret volume referencing absent secret renders name only",
			volume: map[string]any{
				"name":   "creds",
				"secret": map[string]any{"secretName": "nonexistent"},
			},
			wantPresent: []string{"creds:", "SecretName", "nonexistent"},
			// no data revealed for a secret not in the store
			wantAbsent: []string{"s3cret", "password"},
		},
		{
			name: "configMap volume referencing absent configmap renders name only",
			volume: map[string]any{
				"name":      "cfg",
				"configMap": map[string]any{"name": "nonexistent"},
			},
			wantPresent: []string{"cfg:", "Name", "nonexistent"},
			wantAbsent:  []string{"prod", "mode"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := k8s.NewStore(nil, "", nil)
			store.CacheUpsert(cmGVR, "default", &unstructured.Unstructured{
				Object: map[string]any{
					"metadata": map[string]any{"name": "app", "namespace": "default"},
					"data":     map[string]any{"mode": "prod", "other": "x"},
				},
			})
			store.CacheUpsert(secGVR, "default", &unstructured.Unstructured{
				Object: map[string]any{
					"metadata": map[string]any{"name": "db", "namespace": "default"},
					"data":     map[string]any{"password": "czNjcmV0", "username": "YWRtaW4="},
				},
			})

			p := New()
			obj := &unstructured.Unstructured{
				Object: map[string]any{
					"metadata": map[string]any{
						"name":              "test-pod",
						"namespace":         "default",
						"creationTimestamp": "2026-02-24T10:00:00Z",
					},
					"spec": map[string]any{
						"containers": []any{
							map[string]any{"name": "app", "image": "nginx"},
						},
						"volumes": []any{tt.volume},
					},
					"status": map[string]any{"phase": "Running"},
				},
			}

			unc := p.(plugin.Uncoverable)
			c, err := unc.DescribeUncovered(t.Context(), plugintest.NewFakeCluster(store), obj)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if stripped := ansi.Strip(c.Display); stripped != c.Raw {
				t.Errorf("strip invariant violated:\nstripped: %q\nraw: %q", stripped, c.Raw)
			}
			for _, want := range tt.wantPresent {
				if !strings.Contains(c.Raw, want) {
					t.Errorf("uncovered output should contain %q\n\nFull output:\n%s", want, c.Raw)
				}
			}
			for _, absent := range tt.wantAbsent {
				if strings.Contains(c.Raw, absent) {
					t.Errorf("uncovered output should NOT contain %q\n\nFull output:\n%s", absent, c.Raw)
				}
			}
		})
	}
}

func TestPluginDescribeUncoveredProjectedVolume(t *testing.T) {
	cmGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	secGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}

	store := k8s.NewStore(nil, "", nil)
	store.CacheUpsert(cmGVR, "default", &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{"name": "ca", "namespace": "default"},
			"data":     map[string]any{"ca.crt": "ROOT"},
		},
	})
	store.CacheUpsert(secGVR, "default", &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{"name": "tls", "namespace": "default"},
			// base64("CERT") == "Q0VSVA=="
			"data": map[string]any{"tls.crt": "Q0VSVA=="},
		},
	})

	projectedVolume := map[string]any{
		"name": "kube-api-access",
		"projected": map[string]any{
			"sources": []any{
				map[string]any{
					"secret": map[string]any{"name": "tls"},
				},
				map[string]any{
					"configMap": map[string]any{"name": "ca"},
				},
				map[string]any{
					"serviceAccountToken": map[string]any{
						"path":              "token",
						"expirationSeconds": int64(3607),
					},
				},
			},
		},
	}

	p := New()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{
				"name":              "test-pod",
				"namespace":         "default",
				"creationTimestamp": "2026-02-24T10:00:00Z",
			},
			"spec": map[string]any{
				"containers": []any{
					map[string]any{"name": "app", "image": "nginx"},
				},
				"volumes": []any{projectedVolume},
			},
			"status": map[string]any{"phase": "Running"},
		},
	}

	// Plain Describe must not leak any resolved values.
	plain, err := p.Describe(t.Context(), obj)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, absent := range []string{"CERT", "ROOT"} {
		if strings.Contains(plain.Raw, absent) {
			t.Errorf("plain describe must NOT contain projected value %q\n%s", absent, plain.Raw)
		}
	}

	unc := p.(plugin.Uncoverable)
	c, err := unc.DescribeUncovered(t.Context(), plugintest.NewFakeCluster(store), obj)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if stripped := ansi.Strip(c.Display); stripped != c.Raw {
		t.Errorf("strip invariant violated:\nstripped: %q\nraw: %q", stripped, c.Raw)
	}

	wantPresent := []string{
		// secret source resolved + decoded
		"tls.crt", "CERT",
		// configMap source resolved
		"ca.crt", "ROOT",
		// serviceAccountToken source labeled, not resolved
		"ServiceAccountToken",
	}
	for _, want := range wantPresent {
		if !strings.Contains(c.Raw, want) {
			t.Errorf("uncovered projected output should contain %q\n\nFull output:\n%s", want, c.Raw)
		}
	}
}

func TestPluginDescribePlainVolumeNoValueLeak(t *testing.T) {
	p := New()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{
				"name":              "test-pod",
				"namespace":         "default",
				"creationTimestamp": "2026-02-24T10:00:00Z",
			},
			"spec": map[string]any{
				"containers": []any{
					map[string]any{"name": "app", "image": "nginx"},
				},
				"volumes": []any{
					map[string]any{"name": "creds", "secret": map[string]any{"secretName": "db"}},
					map[string]any{"name": "cfg", "configMap": map[string]any{"name": "app"}},
				},
			},
			"status": map[string]any{"phase": "Running"},
		},
	}

	c, err := p.Describe(t.Context(), obj)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// names present
	for _, want := range []string{"creds:", "SecretName", "db", "cfg:", "Name", "app"} {
		if !strings.Contains(c.Raw, want) {
			t.Errorf("plain describe should contain %q\n%s", want, c.Raw)
		}
	}
	// no data values leaked
	for _, absent := range []string{"s3cret", "prod"} {
		if strings.Contains(c.Raw, absent) {
			t.Errorf("plain describe must NOT contain value %q\n%s", absent, c.Raw)
		}
	}
}

func TestPluginDescribeUncoveredImagePullSecrets(t *testing.T) {
	secGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}

	// dockerconfigjson with registry/username plus password+auth token that must
	// never surface. password "S3cretPass" and auth "QXV0aFRva2Vu" are chosen so
	// they cannot coincidentally appear elsewhere in the output.
	dockerJSON := `{"auths":{"reg.example.com":{"username":"alice","password":"S3cretPass","email":"a@x.io","auth":"QXV0aFRva2Vu"}}}`
	// legacy .dockercfg shape: no "auths" wrapper.
	legacyJSON := `{"legacy.example.com":{"username":"bob","password":"L3gacyPass","auth":"TGVnYXV0aA=="}}`
	// auth-only config: no explicit username; credentials live in the base64
	// "auth" field as "alice:topsecret". The username must be recovered from it
	// while the password "topsecret" and the raw auth string never surface.
	authBlob := base64.StdEncoding.EncodeToString([]byte("alice:topsecret")) // YWxpY2U6dG9wc2VjcmV0
	authOnlyJSON := `{"auth.example.com":{"auth":"` + authBlob + `"}}`

	tests := []struct {
		name        string
		secret      *unstructured.Unstructured
		wantPresent []string
		wantAbsent  []string
	}{
		{
			name: "dockerconfigjson reveals registry and username only",
			secret: &unstructured.Unstructured{
				Object: map[string]any{
					"metadata": map[string]any{"name": "regcred", "namespace": "default"},
					"type":     "kubernetes.io/dockerconfigjson",
					"data": map[string]any{
						".dockerconfigjson": base64.StdEncoding.EncodeToString([]byte(dockerJSON)),
					},
				},
			},
			wantPresent: []string{"Image Pull Secrets", "regcred", "reg.example.com", "alice"},
			wantAbsent:  []string{"S3cretPass", "QXV0aFRva2Vu", "AuthToken", "a@x.io"},
		},
		{
			name: "legacy dockercfg reveals registry and username only",
			secret: &unstructured.Unstructured{
				Object: map[string]any{
					"metadata": map[string]any{"name": "regcred", "namespace": "default"},
					"type":     "kubernetes.io/dockercfg",
					"data": map[string]any{
						".dockercfg": base64.StdEncoding.EncodeToString([]byte(legacyJSON)),
					},
				},
			},
			wantPresent: []string{"Image Pull Secrets", "regcred", "legacy.example.com", "bob"},
			wantAbsent:  []string{"L3gacyPass", "TGVnYXV0aA==", "Legauth"},
		},
		{
			name: "auth-only dockerconfigjson recovers username from auth field",
			secret: &unstructured.Unstructured{
				Object: map[string]any{
					"metadata": map[string]any{"name": "regcred", "namespace": "default"},
					"type":     "kubernetes.io/dockerconfigjson",
					"data": map[string]any{
						".dockerconfigjson": base64.StdEncoding.EncodeToString([]byte(authOnlyJSON)),
					},
				},
			},
			wantPresent: []string{"Image Pull Secrets", "regcred", "auth.example.com", "alice"},
			// password and the raw base64 auth string must never surface.
			wantAbsent: []string{"topsecret", authBlob},
		},
		{
			name: "non-docker secret falls back to listing data keys",
			secret: &unstructured.Unstructured{
				Object: map[string]any{
					"metadata": map[string]any{"name": "regcred", "namespace": "default"},
					"data": map[string]any{
						"foo": base64.StdEncoding.EncodeToString([]byte("barvalue")),
					},
				},
			},
			wantPresent: []string{"Image Pull Secrets", "regcred", "foo"},
			// fallback lists keys only, never decoded values.
			wantAbsent: []string{"barvalue"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := k8s.NewStore(nil, "", nil)
			store.CacheUpsert(secGVR, "default", tt.secret)

			p := New()
			obj := &unstructured.Unstructured{
				Object: map[string]any{
					"metadata": map[string]any{
						"name":              "test-pod",
						"namespace":         "default",
						"creationTimestamp": "2026-02-24T10:00:00Z",
					},
					"spec": map[string]any{
						"containers": []any{
							map[string]any{"name": "app", "image": "nginx"},
						},
						"imagePullSecrets": []any{
							map[string]any{"name": "regcred"},
						},
					},
					"status": map[string]any{"phase": "Running"},
				},
			}

			unc := p.(plugin.Uncoverable)
			c, err := unc.DescribeUncovered(t.Context(), plugintest.NewFakeCluster(store), obj)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if stripped := ansi.Strip(c.Display); stripped != c.Raw {
				t.Errorf("strip invariant violated:\nstripped: %q\nraw: %q", stripped, c.Raw)
			}
			for _, want := range tt.wantPresent {
				if !strings.Contains(c.Raw, want) {
					t.Errorf("uncovered output should contain %q\n\nFull output:\n%s", want, c.Raw)
				}
			}
			for _, absent := range tt.wantAbsent {
				if strings.Contains(c.Raw, absent) {
					t.Errorf("uncovered output must NOT contain secret material %q\n\nFull output:\n%s", absent, c.Raw)
				}
			}
		})
	}
}

func TestPluginDescribePlainImagePullSecretsNamesOnly(t *testing.T) {
	p := New()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{
				"name":              "test-pod",
				"namespace":         "default",
				"creationTimestamp": "2026-02-24T10:00:00Z",
			},
			"spec": map[string]any{
				"containers": []any{
					map[string]any{"name": "app", "image": "nginx"},
				},
				"imagePullSecrets": []any{
					map[string]any{"name": "regcred"},
					map[string]any{"name": "other-cred"},
				},
			},
			"status": map[string]any{"phase": "Running"},
		},
	}

	c, err := p.Describe(t.Context(), obj)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if stripped := ansi.Strip(c.Display); stripped != c.Raw {
		t.Errorf("strip invariant violated:\nstripped: %q\nraw: %q", stripped, c.Raw)
	}
	for _, want := range []string{"Image Pull Secrets", "regcred", "other-cred"} {
		if !strings.Contains(c.Raw, want) {
			t.Errorf("plain describe should contain %q\n%s", want, c.Raw)
		}
	}
}

func TestPluginImplementsDrillDowner(t *testing.T) {
	p := New()
	_, ok := p.(plugin.DrillDowner)
	if !ok {
		t.Fatal("Plugin should implement DrillDowner")
	}
}

func TestPluginDrillDown(t *testing.T) {
	plugin.Reset()
	plugin.Register(containers.New())
	p := New()
	drillable := p.(plugin.DrillDowner)
	pod := &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{"name": "test-pod", "namespace": "default"},
			"spec": map[string]any{
				"containers": []any{
					map[string]any{"name": "nginx", "image": "nginx:1.25"},
					map[string]any{"name": "sidecar", "image": "envoy"},
				},
			},
			"status": map[string]any{
				"containerStatuses": []any{
					map[string]any{"name": "nginx", "ready": true, "restartCount": int64(0), "state": map[string]any{"running": map[string]any{}}},
					map[string]any{"name": "sidecar", "ready": true, "restartCount": int64(0), "state": map[string]any{"running": map[string]any{}}},
				},
			},
		},
	}
	childPlugin, children := drillable.DrillDown(plugintest.NewFakeCluster(nil), pod)
	if childPlugin == nil {
		t.Fatal("DrillDown should return a child plugin")
	}
	if childPlugin.Name() != "containers" {
		t.Fatalf("expected child plugin 'containers', got %q", childPlugin.Name())
	}
	if len(children) != 2 {
		t.Fatalf("expected 2 children, got %d", len(children))
	}
}

func TestDescribeShowsContainerConfigError(t *testing.T) {
	p := New()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{
				"name":              "bad-pod",
				"namespace":         "default",
				"creationTimestamp": "2026-02-24T10:00:00Z",
			},
			"spec": map[string]any{
				"containers": []any{
					map[string]any{"name": "app", "image": "nginx"},
				},
			},
			"status": map[string]any{
				"phase": "Running",
				"containerStatuses": []any{
					map[string]any{
						"name":  "app",
						"ready": false,
						"state": map[string]any{
							"waiting": map[string]any{"reason": "CreateContainerConfigError"},
						},
					},
				},
			},
		},
	}
	c, err := p.Describe(t.Context(), obj)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(c.Raw, "CreateContainerConfigError") {
		t.Errorf("describe should show CreateContainerConfigError status\n%s", c.Raw)
	}
}

func TestComputePodStatus(t *testing.T) {
	tests := []struct {
		name      string
		status    corev1.PodStatus
		initTotal int
		deleted   bool
		want      string
	}{
		{
			name: "normal running",
			status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{
					{Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
				},
			},
			want: "Running",
		},
		{
			name: "CreateContainerConfigError",
			status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{
					{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CreateContainerConfigError"}}},
				},
			},
			want: "CreateContainerConfigError",
		},
		{
			name: "CrashLoopBackOff",
			status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{
					{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}},
				},
			},
			want: "CrashLoopBackOff",
		},
		{
			name: "ImagePullBackOff",
			status: corev1.PodStatus{
				Phase: corev1.PodPending,
				ContainerStatuses: []corev1.ContainerStatus{
					{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}},
				},
			},
			want: "ImagePullBackOff",
		},
		{
			name: "init container waiting",
			status: corev1.PodStatus{
				Phase: corev1.PodPending,
				InitContainerStatuses: []corev1.ContainerStatus{
					{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}},
				},
			},
			initTotal: 1,
			want:      "Init:CrashLoopBackOff",
		},
		{
			name: "init container terminated error",
			status: corev1.PodStatus{
				Phase: corev1.PodPending,
				InitContainerStatuses: []corev1.ContainerStatus{
					{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}},
				},
			},
			initTotal: 1,
			want:      "Init:ExitCode:1",
		},
		{
			name: "init container in progress",
			status: corev1.PodStatus{
				Phase: corev1.PodPending,
				InitContainerStatuses: []corev1.ContainerStatus{
					{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
					{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}}},
				},
			},
			initTotal: 3,
			want:      "Init:1/3",
		},
		{
			name: "terminated with reason",
			status: corev1.PodStatus{
				Phase: corev1.PodFailed,
				ContainerStatuses: []corev1.ContainerStatus{
					{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137}}},
				},
			},
			want: "OOMKilled",
		},
		{
			name: "terminated with signal",
			status: corev1.PodStatus{
				Phase: corev1.PodFailed,
				ContainerStatuses: []corev1.ContainerStatus{
					{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Signal: 9}}},
				},
			},
			want: "Signal:9",
		},
		{
			name: "terminated with exit code",
			status: corev1.PodStatus{
				Phase: corev1.PodFailed,
				ContainerStatuses: []corev1.ContainerStatus{
					{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}},
				},
			},
			want: "ExitCode:1",
		},
		{
			name: "evicted",
			status: corev1.PodStatus{
				Phase:  corev1.PodFailed,
				Reason: "Evicted",
			},
			want: "Evicted",
		},
		{
			name: "terminating",
			status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{
					{Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
				},
			},
			deleted: true,
			want:    "Terminating",
		},
		{
			name: "completed with running ready",
			status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{
					{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Completed", ExitCode: 0}}},
					{Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
				},
				Conditions: []corev1.PodCondition{
					{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				},
			},
			want: "Running",
		},
		{
			name: "completed with running not ready",
			status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{
					{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Completed", ExitCode: 0}}},
					{Ready: false, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
				},
			},
			want: "NotReady",
		},
		{
			name:   "unknown phase when empty",
			status: corev1.PodStatus{},
			want:   "Unknown",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := computePodStatus(tt.status, tt.initTotal, tt.deleted)
			if got != tt.want {
				t.Fatalf("computePodStatus() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseDockerConfig(t *testing.T) {
	// base64("alice:topsecret") == "YWxpY2U6dG9wc2VjcmV0"
	authOnly := `{"auths":{"reg.io":{"auth":"YWxpY2U6dG9wc2VjcmV0"}}}`

	tests := []struct {
		name string
		raw  string
		want []serverUser
	}{
		{
			name: "invalid json returns nil",
			raw:  `{not json`,
			want: nil,
		},
		{
			name: "empty auths object yields no entries (no bogus 'auths' server)",
			raw:  `{"auths":{}}`,
			want: []serverUser{},
		},
		{
			name: "dockerconfigjson username",
			raw:  `{"auths":{"reg.io":{"username":"bob","password":"x"}}}`,
			want: []serverUser{{server: "reg.io", username: "bob"}},
		},
		{
			name: "auth-only config derives username from auth, never password",
			raw:  authOnly,
			want: []serverUser{{server: "reg.io", username: "alice"}},
		},
		{
			name: "legacy flat dockercfg",
			raw:  `{"legacy.io":{"username":"carol","password":"x"}}`,
			want: []serverUser{{server: "legacy.io", username: "carol"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseDockerConfig(tt.raw)
			if len(got) != len(tt.want) {
				t.Fatalf("got %d entries %v, want %d %v", len(got), got, len(tt.want), tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("entry %d: got %+v, want %+v", i, got[i], tt.want[i])
				}
				if strings.Contains(got[i].username, "topsecret") || strings.Contains(got[i].username, ":") {
					t.Errorf("username must never contain the password: %q", got[i].username)
				}
			}
		})
	}
}

func TestUsernameFromAuth(t *testing.T) {
	cases := []struct {
		auth string
		want string
	}{
		{base64.StdEncoding.EncodeToString([]byte("user:pass")), "user"},
		{base64.StdEncoding.EncodeToString([]byte("noColon")), ""}, // no separator
		{"!!!notbase64!!!", ""}, // decode failure
		{"", ""},
	}
	for _, tc := range cases {
		if got := usernameFromAuth(tc.auth); got != tc.want {
			t.Errorf("usernameFromAuth(%q) = %q, want %q", tc.auth, got, tc.want)
		}
	}
}

// withImagePullSecret adds one spec.imagePullSecrets entry to a pod fixture.
func withImagePullSecret(obj *unstructured.Unstructured, name string) *unstructured.Unstructured {
	_ = unstructured.SetNestedSlice(obj.Object,
		[]any{map[string]any{"name": name}}, "spec", "imagePullSecrets")
	return obj
}

// coveredSecretsCluster is a cluster whose Secrets bucket is observable and
// empty — the only state in which a missing Secret may be reported at all.
func coveredSecretsCluster() plugin.Cluster {
	store := k8s.NewStore(nil, "test", nil)
	store.MarkSyncedForTest(secretsGVR, "default")
	return plugintest.NewFakeCluster(store)
}

func TestDetectReportsMissingRefs(t *testing.T) {
	p := New().(*Plugin)
	pod := withImagePullSecret(healthPod("Running", containerStatus(true, runningState())), "regcred")

	got := p.Detect(coveredSecretsCluster(), pod)

	if len(got) != 1 {
		t.Fatalf("want 1 finding, got %d: %+v", len(got), got)
	}
	if got[0].Category != plugin.CategoryMissingConfigRef {
		t.Errorf("category = %q, want %q", got[0].Category, plugin.CategoryMissingConfigRef)
	}
	if !strings.Contains(got[0].Message, "regcred") {
		t.Errorf("message must name the missing object, got %q", got[0].Message)
	}
}

func TestDetectSilentWithoutDanglingRefs(t *testing.T) {
	p := New().(*Plugin)
	pod := healthPod("Running", containerStatus(true, runningState()))

	if got := p.Detect(coveredSecretsCluster(), pod); len(got) != 0 {
		t.Fatalf("want no findings, got %+v", got)
	}
}

// The precedence rule, at the level it actually matters: a Detector APPENDS to
// RowHealth. A crashlooping pod that also names a missing Secret contributes
// BOTH findings — the health one from the RowHealth/HealthReason/HealthCategory
// triple and the reference one from Detect — and Detect must not re-emit the
// health category, or the queue shows the crashloop twice.
func TestDetectAppendsToHealthWithoutReemittingIt(t *testing.T) {
	p := New().(*Plugin)
	pod := withImagePullSecret(
		healthPod("Running", containerStatus(false, waitingState("CrashLoopBackOff"))), "regcred")

	if health := p.RowHealth(pod); health != plugin.Error {
		t.Fatalf("RowHealth = %v, want Error", health)
	}
	if category := p.HealthCategory(pod); category != plugin.CategoryCrashLoop {
		t.Fatalf("HealthCategory = %q, want %q", category, plugin.CategoryCrashLoop)
	}

	got := p.Detect(coveredSecretsCluster(), pod)
	if len(got) != 1 {
		t.Fatalf("want exactly 1 detector finding, got %d: %+v", len(got), got)
	}
	if got[0].Category != plugin.CategoryMissingConfigRef {
		t.Errorf("detector category = %q, want only %q", got[0].Category, plugin.CategoryMissingConfigRef)
	}
}

func TestDetectNilCluster(t *testing.T) {
	p := New().(*Plugin)
	pod := withImagePullSecret(healthPod("Running", containerStatus(true, runningState())), "regcred")

	if got := p.Detect(nil, pod); got != nil {
		t.Fatalf("nil cluster: got %+v, want nil", got)
	}
}
