package containers

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestIndexByName(t *testing.T) {
	objs := []*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "a"}}},
		{Object: map[string]any{"metadata": map[string]any{"name": "b"}}},
	}
	m := IndexByName(objs)
	if len(m) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(m))
	}
	if m["a"].GetName() != "a" || m["b"].GetName() != "b" {
		t.Fatal("expected entries keyed by name")
	}
}

func TestIndexByNameNil(t *testing.T) {
	m := IndexByName(nil)
	if m == nil || len(m) != 0 {
		t.Fatal("expected non-nil empty map")
	}
}

func TestSecretData(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"data": map[string]any{
			"u":   "YWRtaW4=", // "admin"
			"bad": "!!!notbase64!!!",
		},
	}}
	data := SecretData(obj)
	if data["u"] != "admin" {
		t.Errorf("expected decoded admin, got %q", data["u"])
	}
	if data["bad"] != "!!!notbase64!!!" {
		t.Errorf("expected raw fallback, got %q", data["bad"])
	}
}

func TestSecretDataNoDataReturnsNil(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "empty"},
	}}
	if data := SecretData(obj); data != nil {
		t.Errorf("expected nil for secret with no data/binaryData, got %v", data)
	}
}

func TestSecretDataBinaryData(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"data": map[string]any{
			"u":   "YWRtaW4=", // "admin"
			"dup": "ZGF0YQ==", // "data" — also present in binaryData
		},
		"binaryData": map[string]any{
			"cert": "Q0VSVA==", // "CERT"
			"dup":  "YmluYXJ5", // "binary" — must lose to .data
		},
	}}
	data := SecretData(obj)
	if data["u"] != "admin" {
		t.Errorf("expected decoded data 'admin', got %q", data["u"])
	}
	if data["cert"] != "CERT" {
		t.Errorf("expected decoded binaryData 'CERT', got %q", data["cert"])
	}
	// .data takes precedence over .binaryData on key collision.
	if data["dup"] != "data" {
		t.Errorf("expected .data value 'data' to win over .binaryData, got %q", data["dup"])
	}
}

func TestConfigMapData(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"data": map[string]any{"k": "v"},
	}}
	data := ConfigMapData(obj)
	if data["k"] != "v" {
		t.Errorf("expected v, got %q", data["k"])
	}
}

func TestConfigMapDataBinaryData(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"data": map[string]any{
			"plain": "literal",
			"dup":   "fromdata", // also present in binaryData
		},
		"binaryData": map[string]any{
			"blob": "Q0VSVA==", // base64 "CERT"
			"dup":  "YmluYXJ5", // base64 "binary" — must lose to .data
		},
	}}
	data := ConfigMapData(obj)
	// .data is surfaced as-is (not base64-decoded) for ConfigMaps.
	if data["plain"] != "literal" {
		t.Errorf("expected literal data value, got %q", data["plain"])
	}
	// .binaryData is base64-decoded.
	if data["blob"] != "CERT" {
		t.Errorf("expected decoded binaryData 'CERT', got %q", data["blob"])
	}
	// .data takes precedence over .binaryData on key collision (and stays raw).
	if data["dup"] != "fromdata" {
		t.Errorf("expected .data value 'fromdata' to win over .binaryData, got %q", data["dup"])
	}
}

// ConfigMapTextData is the .data-only counterpart used for env key-existence
// checks: the kubelet sources env from .data alone, so a binaryData key must
// read as absent even though ConfigMapData deliberately merges it in.
func TestConfigMapTextData(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"data":       map[string]any{"plain": "literal"},
		"binaryData": map[string]any{"blob": "Q0VSVA=="}, // base64 "CERT"
	}}
	data, readable := ConfigMapTextData(obj)
	if !readable {
		t.Fatal("a well-formed ConfigMap must read as readable")
	}
	if data["plain"] != "literal" {
		t.Errorf("expected literal data value, got %q", data["plain"])
	}
	if _, ok := data["blob"]; ok {
		t.Error("binaryData keys must not appear in ConfigMapTextData")
	}
	if _, ok := ConfigMapData(obj)["blob"]; !ok {
		t.Error("ConfigMapData must still merge binaryData — the two differ on purpose")
	}
}

func TestConfigMapTextDataEmpty(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"binaryData": map[string]any{"blob": "Q0VSVA=="},
	}}
	data, readable := ConfigMapTextData(obj)
	if data != nil {
		t.Errorf("expected nil for a ConfigMap with no .data, got %v", data)
	}
	// Empty is a real answer, not an unreadable one: a ConfigMap with no .data
	// genuinely has no env-sourceable keys, so a key reference into it IS broken.
	if !readable {
		t.Error("an absent .data must read as readable — only a malformed one is unverifiable")
	}
}

// The false-positive direction the readability bit exists for: a .data whose
// values are not strings decodes to an EMPTY map, indistinguishable from a
// ConfigMap with no keys. Reported as readable, every key referenced into it
// would be fabricated as missing — which is exactly what the coverage tri-state
// avoids one level up, at the bucket.
func TestConfigMapTextDataMalformed(t *testing.T) {
	for name, bad := range map[string]any{
		"non-string value": map[string]any{"n": int64(7)},
		"not a map":        "scalar",
	} {
		t.Run(name, func(t *testing.T) {
			obj := &unstructured.Unstructured{Object: map[string]any{"data": bad}}
			data, readable := ConfigMapTextData(obj)
			if readable {
				t.Errorf("a malformed .data (%v) must be unverifiable, not empty", bad)
			}
			if data != nil {
				t.Errorf("expected nil data, got %v", data)
			}
		})
	}
}

// The same for Secrets, through the readability-aware counterpart. SecretData
// itself keeps its single-value signature: the describe/reveal paths want half a
// malformed object rendered, not silence.
func TestSecretTextData(t *testing.T) {
	good := &unstructured.Unstructured{Object: map[string]any{
		"data": map[string]any{"token": "c2VjcmV0"}, // base64 "secret"
	}}
	data, readable := SecretTextData(good)
	if !readable {
		t.Fatal("a well-formed Secret must read as readable")
	}
	if data["token"] != "secret" {
		t.Errorf("SecretTextData decoded %q, want %q", data["token"], "secret")
	}

	bad := &unstructured.Unstructured{Object: map[string]any{
		"data": map[string]any{"token": int64(7)},
	}}
	if _, readable := SecretTextData(bad); readable {
		t.Error("a malformed .data must be unverifiable, not empty")
	}
}

func TestResolveEnvFieldRef(t *testing.T) {
	pod := &corev1.Pod{}
	pod.Name = "test-pod"
	pod.Namespace = "default"
	pod.Status.PodIP = "10.0.0.1"
	pod.Spec.NodeName = "node-1"
	pod.Spec.ServiceAccountName = "my-sa"
	pod.Labels = map[string]string{"app": "web"}
	pod.Annotations = map[string]string{"note": "hello"}

	c := &corev1.Container{Name: "main"}

	cases := []struct {
		fieldPath string
		want      string
	}{
		{"metadata.name", "test-pod"},
		{"metadata.namespace", "default"},
		{"status.podIP", "10.0.0.1"},
		{"spec.nodeName", "node-1"},
		{"spec.serviceAccountName", "my-sa"},
		{"metadata.labels['app']", "web"},
		{"metadata.annotations['note']", "hello"},
	}
	for _, tc := range cases {
		e := corev1.EnvVar{
			Name:      "TEST",
			ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: tc.fieldPath}},
		}
		got := resolveEnv(e, pod, c, nil, nil)
		if got != tc.want {
			t.Errorf("FieldRef %s: got %q, want %q", tc.fieldPath, got, tc.want)
		}
	}
}

func TestResolveEnvResourceFieldRef(t *testing.T) {
	c := &corev1.Container{
		Name: "main",
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("500m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("250m"),
				corev1.ResourceMemory: resource.MustParse("64Mi"),
			},
		},
	}
	pod := &corev1.Pod{}

	cases := []struct {
		resource string
		want     string
	}{
		{"limits.cpu", "500m"},
		{"limits.memory", "128Mi"},
		{"requests.cpu", "250m"},
		{"requests.memory", "64Mi"},
	}
	for _, tc := range cases {
		e := corev1.EnvVar{
			Name: "TEST",
			ValueFrom: &corev1.EnvVarSource{
				ResourceFieldRef: &corev1.ResourceFieldSelector{Resource: tc.resource},
			},
		}
		got := resolveEnv(e, pod, c, nil, nil)
		if got != tc.want {
			t.Errorf("ResourceFieldRef %s: got %q, want %q", tc.resource, got, tc.want)
		}
	}
}

func TestResolveEnvConfigMapKeyRef(t *testing.T) {
	cms := map[string]*unstructured.Unstructured{
		"app-config": {Object: map[string]any{
			"data": map[string]any{"DB_HOST": "postgres.svc"},
		}},
	}
	pod := &corev1.Pod{}
	c := &corev1.Container{Name: "main"}

	e := corev1.EnvVar{
		Name: "DB_HOST",
		ValueFrom: &corev1.EnvVarSource{
			ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
				Key:                  "DB_HOST",
			},
		},
	}
	if got := resolveEnv(e, pod, c, cms, nil); got != "postgres.svc" {
		t.Fatalf("expected postgres.svc, got %q", got)
	}
}

func TestResolveEnvSecretKeyRef(t *testing.T) {
	secrets := map[string]*unstructured.Unstructured{
		"my-secret": {Object: map[string]any{
			"data": map[string]any{"api-key": "c2VjcmV0dmFsdWU="},
		}},
	}
	pod := &corev1.Pod{}
	c := &corev1.Container{Name: "main"}

	e := corev1.EnvVar{
		Name: "API_KEY",
		ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "my-secret"},
				Key:                  "api-key",
			},
		},
	}
	if got := resolveEnv(e, pod, c, nil, secrets); got != "secretvalue" {
		t.Fatalf("expected secretvalue, got %q", got)
	}
}

func TestResolveEnvNilMapsReturnEmpty(t *testing.T) {
	pod := &corev1.Pod{}
	c := &corev1.Container{Name: "main"}

	e := corev1.EnvVar{
		Name: "DB_HOST",
		ValueFrom: &corev1.EnvVarSource{
			ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
				Key:                  "DB_HOST",
			},
		},
	}
	if got := resolveEnv(e, pod, c, nil, nil); got != "" {
		t.Fatalf("expected empty string without lookup, got %q", got)
	}
}

func TestResolveEnvFromConfigMap(t *testing.T) {
	cms := map[string]*unstructured.Unstructured{
		"app-config": {Object: map[string]any{
			"data": map[string]any{"DB_HOST": "postgres.svc", "DB_PORT": "5432"},
		}},
	}
	ef := corev1.EnvFromSource{
		ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
		},
	}
	vals := resolveEnvFrom(ef, cms, nil)
	if vals["DB_HOST"] != "postgres.svc" || vals["DB_PORT"] != "5432" {
		t.Fatalf("unexpected resolved values: %v", vals)
	}
}

func TestResolveEnvFromWithPrefix(t *testing.T) {
	cms := map[string]*unstructured.Unstructured{
		"app-config": {Object: map[string]any{
			"data": map[string]any{"HOST": "postgres.svc"},
		}},
	}
	ef := corev1.EnvFromSource{
		Prefix: "APP_",
		ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
		},
	}
	vals := resolveEnvFrom(ef, cms, nil)
	if vals["APP_HOST"] != "postgres.svc" {
		t.Fatalf("expected prefixed key APP_HOST, got %v", vals)
	}
}

func TestResolveEnvFromNilMaps(t *testing.T) {
	ef := corev1.EnvFromSource{
		ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "anything"},
		},
	}
	vals := resolveEnvFrom(ef, nil, nil)
	if vals != nil {
		t.Fatal("expected nil for nil maps")
	}
}

func TestResolveEnvFromMissingSource(t *testing.T) {
	cms := map[string]*unstructured.Unstructured{}
	secrets := map[string]*unstructured.Unstructured{}
	ef := corev1.EnvFromSource{
		ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "nonexistent"},
		},
	}
	if vals := resolveEnvFrom(ef, cms, secrets); vals != nil {
		t.Fatalf("expected nil for missing source, got %v", vals)
	}
}

func TestResolveEnvFromSecretBase64Decode(t *testing.T) {
	secrets := map[string]*unstructured.Unstructured{
		"my-secret": {Object: map[string]any{
			"data": map[string]any{"api-key": "c2VjcmV0dmFsdWU="},
		}},
	}
	ef := corev1.EnvFromSource{
		SecretRef: &corev1.SecretEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "my-secret"},
		},
	}
	vals := resolveEnvFrom(ef, nil, secrets)
	if vals["api-key"] != "secretvalue" {
		t.Fatalf("expected decoded secret, got %q", vals["api-key"])
	}
}
