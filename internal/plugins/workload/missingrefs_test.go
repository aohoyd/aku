package workload

import (
	"strings"
	"testing"

	"github.com/aohoyd/aku/internal/k8s"
	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugin/plugintest"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const refNS = "default"

// livePod builds an unstructured Pod in the default namespace from a typed spec
// and status, the way an informer cache holds one.
func livePod(t *testing.T, name string, spec corev1.PodSpec, status corev1.PodStatus) *unstructured.Unstructured {
	t.Helper()
	pod := &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: refNS},
		Spec:       spec,
		Status:     status,
	}
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(pod)
	if err != nil {
		t.Fatalf("encode pod: %v", err)
	}
	return &unstructured.Unstructured{Object: raw}
}

// runningStatus is the status of a pod whose named container is up. Severity
// depends on it: a running container started before the object it references
// was deleted, so it is degraded rather than broken.
func runningStatus(container string) corev1.PodStatus {
	return corev1.PodStatus{
		Phase: corev1.PodRunning,
		ContainerStatuses: []corev1.ContainerStatus{{
			Name:  container,
			Ready: true,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}},
	}
}

// waitingStatus is the status of a pod whose named container never started.
func waitingStatus(container, reason string) corev1.PodStatus {
	return corev1.PodStatus{
		Phase: corev1.PodPending,
		ContainerStatuses: []corev1.ContainerStatus{{
			Name:  container,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}},
		}},
	}
}

// coveredStore builds a nil-client store with every reference-target bucket in
// the default namespace marked synced — the "this kind is observable" state
// RefExists demands before any finding is possible — seeded with objs.
func coveredStore(objs ...*unstructured.Unstructured) *k8s.Store {
	store := k8s.NewStore(nil, "test", nil)
	for _, gvr := range []schema.GroupVersionResource{ConfigMapsGVR, SecretsGVR, ServiceAccountsGVR, PVCsGVR} {
		store.MarkSyncedForTest(gvr, refNS)
	}
	for _, obj := range objs {
		store.CacheUpsert(targetGVR(obj.GetKind()), obj.GetNamespace(), obj)
	}
	return store
}

// targetGVR maps a reference target's Kind to its GVR.
func targetGVR(kind string) schema.GroupVersionResource {
	switch kind {
	case "ConfigMap":
		return ConfigMapsGVR
	case "Secret":
		return SecretsGVR
	case "ServiceAccount":
		return ServiceAccountsGVR
	case "PersistentVolumeClaim":
		return PVCsGVR
	}
	panic("unknown reference target kind " + kind)
}

// target builds a minimal unstructured reference target of the given kind.
func target(kind, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       kind,
		"metadata":   map[string]any{"name": name, "namespace": refNS},
	}}
}

// configMapWith builds a ConfigMap carrying the given .data and .binaryData.
func configMapWith(name string, data, binaryData map[string]string) *unstructured.Unstructured {
	obj := target("ConfigMap", name)
	if data != nil {
		obj.Object["data"] = toAnyMap(data)
	}
	if binaryData != nil {
		obj.Object["binaryData"] = toAnyMap(binaryData)
	}
	return obj
}

// secretWith builds a Secret carrying the given .data.
func secretWith(name string, data map[string]string) *unstructured.Unstructured {
	obj := target("Secret", name)
	obj.Object["data"] = toAnyMap(data)
	return obj
}

func toAnyMap(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// onlyFinding asserts exactly one finding was produced and returns it.
func onlyFinding(t *testing.T, got []plugin.Finding) plugin.Finding {
	t.Helper()
	if len(got) != 1 {
		t.Fatalf("want exactly 1 finding, got %d: %+v", len(got), got)
	}
	return got[0]
}

// assertFinding checks everything every missing-reference finding must carry:
// the category (always missing_config_ref), the reason and message verbatim,
// the severity, and the conventional <Reason>|<hash(message)> fingerprint shape.
func assertFinding(t *testing.T, got plugin.Finding, severity plugin.Health, reason, message string) {
	t.Helper()
	if got.Category != plugin.CategoryMissingConfigRef {
		t.Errorf("category = %q, want %q", got.Category, plugin.CategoryMissingConfigRef)
	}
	if got.Reason != reason {
		t.Errorf("reason = %q, want %q", got.Reason, reason)
	}
	if got.Message != message {
		t.Errorf("message = %q, want %q", got.Message, message)
	}
	if got.Severity != severity {
		t.Errorf("severity = %v, want %v", got.Severity, severity)
	}
	if !got.Valid() {
		t.Errorf("finding must be reportable: %+v", got)
	}
	if !strings.HasPrefix(got.Fingerprint, reason+"|") || len(got.Fingerprint) <= len(reason)+1 {
		t.Errorf("fingerprint = %q, want %q followed by a digest", got.Fingerprint, reason+"|")
	}
}

func TestMissingRefsImagePullSecret(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers:       []corev1.Container{{Name: "api", Image: "nginx"}},
		ImagePullSecrets: []corev1.LocalObjectReference{{Name: "regcred"}},
	}, runningStatus("api"))

	got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod)

	// Warning, not Error, by explicit decision: the workloads that surfaced this
	// were all running fine — the pull secret only bites on the next pull.
	assertFinding(t, onlyFinding(t, got), plugin.Warning,
		"MissingImagePullSecret", `imagePullSecret "regcred" not found`)
}

func TestMissingRefsConfigMapVolume(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{Name: "api", Image: "nginx"}},
		Volumes: []corev1.Volume{{
			Name: "config",
			VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
			}},
		}},
	}, waitingStatus("api", "ContainerCreating"))

	got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod)

	assertFinding(t, onlyFinding(t, got), plugin.Error,
		"MissingConfigMap", `configMap "app-config" not found (volume "config")`)
}

// A projected volume is how most Helm charts actually mount a ConfigMap or a
// Secret, and a dangling source there fails the pod exactly as a plain volume
// does. Both source kinds are checked, and each source's own `optional` governs
// only itself — the sibling of an optional source is not optional with it.
func TestMissingRefsProjectedVolumeSources(t *testing.T) {
	yes := true
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{Name: "api", Image: "nginx"}},
		Volumes: []corev1.Volume{{
			Name: "bundle",
			VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
				Sources: []corev1.VolumeProjection{
					{ConfigMap: &corev1.ConfigMapProjection{
						LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
					}},
					{Secret: &corev1.SecretProjection{
						LocalObjectReference: corev1.LocalObjectReference{Name: "db-creds"},
					}},
					// Optional, and therefore silent while its siblings report.
					{ConfigMap: &corev1.ConfigMapProjection{
						LocalObjectReference: corev1.LocalObjectReference{Name: "extras"},
						Optional:             &yes,
					}},
					// Nothing this package can look up: the token is minted, not
					// referenced.
					{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token"}},
				},
			}},
		}},
	}, waitingStatus("api", "ContainerCreating"))

	got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod)
	if len(got) != 2 {
		t.Fatalf("want 2 findings (the two non-optional sources), got %d: %+v", len(got), got)
	}
	assertFinding(t, got[0], plugin.Error,
		"MissingConfigMap", `configMap "app-config" not found (projected volume "bundle")`)
	assertFinding(t, got[1], plugin.Error,
		"MissingSecret", `secret "db-creds" not found (projected volume "bundle")`)
}

// The control: present projected sources are silent, so the check above is not a
// function that reports whatever it is handed.
func TestMissingRefsProjectedVolumePresentIsSilent(t *testing.T) {
	store := coveredStore(target("ConfigMap", "app-config"), target("Secret", "db-creds"))
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{Name: "api", Image: "nginx"}},
		Volumes: []corev1.Volume{{
			Name: "bundle",
			VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
				Sources: []corev1.VolumeProjection{
					{ConfigMap: &corev1.ConfigMapProjection{
						LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
					}},
					{Secret: &corev1.SecretProjection{
						LocalObjectReference: corev1.LocalObjectReference{Name: "db-creds"},
					}},
				},
			}},
		}},
	}, runningStatus("api"))

	if got := MissingRefs(plugintest.NewFakeCluster(store), pod); len(got) != 0 {
		t.Fatalf("present projected sources must be silent, got %+v", got)
	}
}

// An ephemeral volume's volumeClaimTemplate is a documented NON-scan: the PVC is
// created by the controller and named <pod>-<volume>, so it is routinely absent
// for a moment and its name embeds the pod's — a per-replica message, which
// plugin.Finding forbids.
func TestMissingRefsSkipsEphemeralVolumeClaimTemplate(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{Name: "api", Image: "nginx"}},
		Volumes: []corev1.Volume{{
			Name: "scratch",
			VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{
				VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{},
			}},
		}},
	}, waitingStatus("api", "ContainerCreating"))

	if got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod); len(got) != 0 {
		t.Fatalf("an ephemeral volumeClaimTemplate must be silent, got %+v", got)
	}
}

func TestMissingRefsConfigMapEnvFrom(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: "api",
			EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
			}}},
		}},
	}, waitingStatus("api", "CreateContainerConfigError"))

	got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod)

	assertFinding(t, onlyFinding(t, got), plugin.Error,
		"MissingConfigMap", `configMap "app-config" not found (envFrom in container "api")`)
}

func TestMissingRefsConfigMapKeyRefObjectAbsent(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: "api",
			Env: []corev1.EnvVar{{
				Name: "LOG_LEVEL",
				ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
					Key:                  "log_level",
				}},
			}},
		}},
	}, runningStatus("api"))

	got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod)

	assertFinding(t, onlyFinding(t, got), plugin.Warning,
		"MissingConfigMap", `configMap "app-config" not found (env "LOG_LEVEL" in container "api")`)
}

func TestMissingRefsConfigMapKeyRefKeyAbsent(t *testing.T) {
	store := coveredStore(configMapWith("app-config", map[string]string{"other": "x"}, nil))
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: "api",
			Env: []corev1.EnvVar{{
				Name: "LOG_LEVEL",
				ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
					Key:                  "log_level",
				}},
			}},
		}},
	}, runningStatus("api"))

	got := MissingRefs(plugintest.NewFakeCluster(store), pod)

	assertFinding(t, onlyFinding(t, got), plugin.Warning,
		"MissingConfigMapKey", `configMap "app-config" has no key "log_level" (env "LOG_LEVEL" in container "api")`)
}

// A configMapKeyRef pointing at a .binaryData key genuinely fails at runtime —
// the kubelet only sources env from .data — so the key check must NOT see
// binaryData keys, even though containers.ConfigMapData deliberately merges them
// for the describe views.
func TestMissingRefsConfigMapKeyRefIgnoresBinaryData(t *testing.T) {
	store := coveredStore(configMapWith("app-config", nil, map[string]string{"cert": "aGk="}))
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: "api",
			Env: []corev1.EnvVar{{
				Name: "CERT",
				ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
					Key:                  "cert",
				}},
			}},
		}},
	}, runningStatus("api"))

	got := MissingRefs(plugintest.NewFakeCluster(store), pod)

	assertFinding(t, onlyFinding(t, got), plugin.Warning,
		"MissingConfigMapKey", `configMap "app-config" has no key "cert" (env "CERT" in container "api")`)
}

// The control for the case above: the same key in .data is present and silent.
func TestMissingRefsConfigMapKeyRefPresentInData(t *testing.T) {
	store := coveredStore(configMapWith("app-config", map[string]string{"cert": "hi"}, nil))
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: "api",
			Env: []corev1.EnvVar{{
				Name: "CERT",
				ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
					Key:                  "cert",
				}},
			}},
		}},
	}, runningStatus("api"))

	if got := MissingRefs(plugintest.NewFakeCluster(store), pod); len(got) != 0 {
		t.Fatalf("present key must produce no finding, got %+v", got)
	}
}

// The coverage tri-state one level below the bucket. A `.data` that does not
// decode as a string map yields an EMPTY map, byte-for-byte the same answer as an
// object with no keys — so trusting it would report every key referenced into a
// malformed object as missing, which is the fabricated-finding direction the
// whole tri-state exists to avoid. Unverifiable stays silent.
func TestMissingRefsKeyRefSilentOnUnreadableData(t *testing.T) {
	malformed := func(kind, name string) *unstructured.Unstructured {
		obj := target(kind, name)
		obj.Object["data"] = map[string]any{"cert": int64(7)}
		return obj
	}
	store := coveredStore(malformed("ConfigMap", "app-config"), malformed("Secret", "db-creds"))
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: "api",
			Env: []corev1.EnvVar{
				{Name: "CERT", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
					Key:                  "cert",
				}}},
				{Name: "PASSWORD", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "db-creds"},
					Key:                  "password",
				}}},
			},
		}},
	}, runningStatus("api"))

	if got := MissingRefs(plugintest.NewFakeCluster(store), pod); len(got) != 0 {
		t.Fatalf("an unreadable .data must be unverifiable and silent, got %+v", got)
	}
}

func TestMissingRefsSecretVolume(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{Name: "api"}},
		Volumes: []corev1.Volume{{
			Name:         "creds",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "db-creds"}},
		}},
	}, runningStatus("api"))

	got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod)

	assertFinding(t, onlyFinding(t, got), plugin.Warning,
		"MissingSecret", `secret "db-creds" not found (volume "creds")`)
}

func TestMissingRefsSecretEnvFrom(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: "api",
			EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "db-creds"},
			}}},
		}},
	}, waitingStatus("api", "CreateContainerConfigError"))

	got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod)

	assertFinding(t, onlyFinding(t, got), plugin.Error,
		"MissingSecret", `secret "db-creds" not found (envFrom in container "api")`)
}

func TestMissingRefsSecretKeyRefKeyAbsent(t *testing.T) {
	// "cGFzcw==" is base64("pass"); SecretData decodes it, and the key check
	// only ever asks whether the key is there.
	store := coveredStore(secretWith("db-creds", map[string]string{"username": "cGFzcw=="}))
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: "api",
			Env: []corev1.EnvVar{{
				Name: "DB_PASSWORD",
				ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "db-creds"},
					Key:                  "password",
				}},
			}},
		}},
	}, waitingStatus("api", "CreateContainerConfigError"))

	got := MissingRefs(plugintest.NewFakeCluster(store), pod)

	assertFinding(t, onlyFinding(t, got), plugin.Error,
		"MissingSecretKey", `secret "db-creds" has no key "password" (env "DB_PASSWORD" in container "api")`)
}

func TestMissingRefsPersistentVolumeClaim(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{Name: "api"}},
		Volumes: []corev1.Volume{{
			Name: "data",
			VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: "data-api-0",
			}},
		}},
	}, waitingStatus("api", "ContainerCreating"))

	got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod)

	assertFinding(t, onlyFinding(t, got), plugin.Error,
		"MissingPVC", `persistentVolumeClaim "data-api-0" not found (volume "data")`)
}

func TestMissingRefsServiceAccount(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers:         []corev1.Container{{Name: "api"}},
		ServiceAccountName: "api-sa",
	}, runningStatus("api"))

	got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod)

	assertFinding(t, onlyFinding(t, got), plugin.Warning,
		"MissingServiceAccount", `serviceAccount "api-sa" not found`)
}

// Every present reference is silent — the detector must not be a function that
// reports whatever it is handed.
func TestMissingRefsAllPresentIsSilent(t *testing.T) {
	store := coveredStore(
		target("Secret", "regcred"),
		configMapWith("app-config", map[string]string{"log_level": "debug"}, nil),
		secretWith("db-creds", map[string]string{"password": "cGFzcw=="}),
		target("PersistentVolumeClaim", "data-api-0"),
		target("ServiceAccount", "api-sa"),
	)
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		ServiceAccountName: "api-sa",
		ImagePullSecrets:   []corev1.LocalObjectReference{{Name: "regcred"}},
		Volumes: []corev1.Volume{
			{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
			}}},
			{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: "data-api-0",
			}}},
		},
		Containers: []corev1.Container{{
			Name: "api",
			EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
			}}},
			Env: []corev1.EnvVar{{
				Name: "DB_PASSWORD",
				ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "db-creds"},
					Key:                  "password",
				}},
			}},
		}},
	}, runningStatus("api"))

	if got := MissingRefs(plugintest.NewFakeCluster(store), pod); len(got) != 0 {
		t.Fatalf("all references resolve; want no findings, got %+v", got)
	}
}

// Init containers are scanned alongside regular ones (a missing ref there stops
// the pod before it ever starts); ephemeral containers are deliberately not —
// they are debug attachments a user added by hand, not part of the workload.
func TestMissingRefsScansInitContainersNotEphemeral(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{Name: "api"}},
		InitContainers: []corev1.Container{{
			Name: "init-db",
			EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "init-config"},
			}}},
		}},
		EphemeralContainers: []corev1.EphemeralContainer{{
			EphemeralContainerCommon: corev1.EphemeralContainerCommon{
				Name: "debugger",
				EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "debug-config"},
				}}},
			},
		}},
	}, runningStatus("api"))

	got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod)

	assertFinding(t, onlyFinding(t, got), plugin.Error,
		"MissingConfigMap", `configMap "init-config" not found (envFrom in container "init-db")`)
}

// optional: true is the author saying "this may legitimately be absent". It is
// honoured on every ConfigMap/Secret shape scanned — plain volume, projected
// source, envFrom and env key; a single missed shape is a whole family of false
// positives.
func TestMissingRefsHonoursOptional(t *testing.T) {
	yes := true
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Volumes: []corev1.Volume{
			{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
				Optional:             &yes,
			}}},
			{Name: "creds", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: "db-creds",
				Optional:   &yes,
			}}},
			{Name: "bundle", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
				Sources: []corev1.VolumeProjection{
					{ConfigMap: &corev1.ConfigMapProjection{
						LocalObjectReference: corev1.LocalObjectReference{Name: "proj-config"},
						Optional:             &yes,
					}},
					{Secret: &corev1.SecretProjection{
						LocalObjectReference: corev1.LocalObjectReference{Name: "proj-secret"},
						Optional:             &yes,
					}},
				},
			}}},
		},
		Containers: []corev1.Container{{
			Name: "api",
			EnvFrom: []corev1.EnvFromSource{
				{ConfigMapRef: &corev1.ConfigMapEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "envfrom-config"},
					Optional:             &yes,
				}},
				{SecretRef: &corev1.SecretEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "envfrom-secret"},
					Optional:             &yes,
				}},
			},
			Env: []corev1.EnvVar{
				{Name: "LOG_LEVEL", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "key-config"},
					Key:                  "log_level",
					Optional:             &yes,
				}}},
				{Name: "DB_PASSWORD", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "key-secret"},
					Key:                  "password",
					Optional:             &yes,
				}}},
			},
		}},
	}, waitingStatus("api", "ContainerCreating"))

	if got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod); len(got) != 0 {
		t.Fatalf("optional references must be silent, got %+v", got)
	}
}

// An optional keyRef whose object EXISTS but whose key does not is silent too:
// optional covers the key, not just the object.
func TestMissingRefsHonoursOptionalOnMissingKey(t *testing.T) {
	yes := true
	store := coveredStore(configMapWith("app-config", map[string]string{"other": "x"}, nil))
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: "api",
			Env: []corev1.EnvVar{{
				Name: "LOG_LEVEL",
				ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
					Key:                  "log_level",
					Optional:             &yes,
				}},
			}},
		}},
	}, runningStatus("api"))

	if got := MissingRefs(plugintest.NewFakeCluster(store), pod); len(got) != 0 {
		t.Fatalf("optional key must be silent, got %+v", got)
	}
}

func TestMissingRefsServiceAccountSuppressions(t *testing.T) {
	tests := []struct {
		name string
		spec corev1.PodSpec
	}{
		{
			// Every namespace has a "default" ServiceAccount created for it, and
			// the API server defaults every pod that names none to it. Reporting
			// it would flag most of the cluster on any store that has not listed
			// ServiceAccounts yet.
			name: "the default service account is hard-skipped",
			spec: corev1.PodSpec{ServiceAccountName: "default"},
		},
		{
			name: "an unset service account is skipped",
			spec: corev1.PodSpec{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.spec.Containers = []corev1.Container{{Name: "api"}}
			pod := livePod(t, "api-aaa", tt.spec, runningStatus("api"))
			if got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod); len(got) != 0 {
				t.Fatalf("want no findings, got %+v", got)
			}
		})
	}
}

// spec.serviceAccount is the deprecated alias the API server keeps in lockstep
// with spec.serviceAccountName. Reading both would double-report every pod, so
// only the current field is read.
func TestMissingRefsIgnoresDeprecatedServiceAccountAlias(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers:               []corev1.Container{{Name: "api"}},
		DeprecatedServiceAccount: "legacy-sa",
	}, runningStatus("api"))
	if _, found, _ := unstructured.NestedString(pod.Object, "spec", "serviceAccount"); !found {
		t.Fatal("fixture must set the deprecated spec.serviceAccount alias")
	}

	if got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod); len(got) != 0 {
		t.Fatalf("the deprecated alias must not be read, got %+v", got)
	}
}

// The completed-Job-pod false positive: a finished pod's ConfigMap is routinely
// GC'd after it, and a terminal pod cannot be broken by a reference it will
// never read again.
func TestMissingRefsSkipsTerminalPods(t *testing.T) {
	for _, phase := range []corev1.PodPhase{corev1.PodSucceeded, corev1.PodFailed} {
		t.Run(string(phase), func(t *testing.T) {
			pod := livePod(t, "job-aaa", corev1.PodSpec{
				ServiceAccountName: "job-sa",
				ImagePullSecrets:   []corev1.LocalObjectReference{{Name: "regcred"}},
				Containers: []corev1.Container{{
					Name: "job",
					EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
					}}},
				}},
			}, corev1.PodStatus{Phase: phase})

			if got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod); len(got) != 0 {
				t.Fatalf("terminal pod must yield no findings, got %+v", got)
			}
		})
	}
}

// The RBAC property, asserted end to end through the detector rather than only
// on RefExists: with the target buckets unsynced, references that genuinely do
// not exist produce nothing. Coverage arriving is the only difference between
// the two halves.
func TestMissingRefsIsSilentWhileTargetBucketsAreUnsynced(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		ServiceAccountName: "api-sa",
		ImagePullSecrets:   []corev1.LocalObjectReference{{Name: "regcred"}},
		Containers: []corev1.Container{{
			Name: "api",
			EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
			}}},
		}},
	}, runningStatus("api"))

	store := k8s.NewStore(nil, "test", nil)
	store.Subscribe(ConfigMapsGVR, refNS)
	store.Subscribe(SecretsGVR, refNS)
	store.Subscribe(ServiceAccountsGVR, refNS)
	cl := plugintest.NewFakeCluster(store)

	if got := MissingRefs(cl, pod); len(got) != 0 {
		t.Fatalf("unsynced buckets must yield zero findings, got %+v", got)
	}

	for _, gvr := range []schema.GroupVersionResource{ConfigMapsGVR, SecretsGVR, ServiceAccountsGVR} {
		store.MarkSyncedForTest(gvr, refNS)
	}
	if got := MissingRefs(cl, pod); len(got) != 3 {
		t.Fatalf("once covered all 3 absent refs must be reported, got %d: %+v", len(got), got)
	}
}

// Two references to the same missing object under the same reason are one
// finding: the row is about the object, not about how many places name it.
func TestMissingRefsDedupesOneObjectPerReason(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Volumes: []corev1.Volume{{
			Name: "config",
			VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
			}},
		}},
		Containers: []corev1.Container{{
			Name: "api",
			EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
			}}},
		}},
	}, runningStatus("api"))

	got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod)

	// The volume is the first site scanned, so it names the message.
	assertFinding(t, onlyFinding(t, got), plugin.Warning,
		"MissingConfigMap", `configMap "app-config" not found (volume "config")`)
}

// The deliberate exception: one Secret used as both a volume and a pull secret
// is TWO findings, because they are two different failures — the volume will not
// mount and the image will not pull — with two different reasons and two fixes.
func TestMissingRefsSecretAsVolumeAndPullSecretIsTwoFindings(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		ImagePullSecrets: []corev1.LocalObjectReference{{Name: "regcred"}},
		Volumes: []corev1.Volume{{
			Name:         "creds",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "regcred"}},
		}},
		Containers: []corev1.Container{{Name: "api"}},
	}, runningStatus("api"))

	got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod)
	if len(got) != 2 {
		t.Fatalf("want 2 findings, got %d: %+v", len(got), got)
	}
	assertFinding(t, got[0], plugin.Warning,
		"MissingImagePullSecret", `imagePullSecret "regcred" not found`)
	assertFinding(t, got[1], plugin.Warning,
		"MissingSecret", `secret "regcred" not found (volume "creds")`)
	if got[0].Fingerprint == got[1].Fingerprint {
		t.Fatal("the two findings must not share a fingerprint, or the fold drops one")
	}
}

// THE property the fold depends on: 20 replicas of one Deployment must produce
// one row, and they only do if every replica's message and fingerprint are
// byte-identical. A container name is safe in a message; a pod name is not.
func TestMissingRefsIsReplicaInvariant(t *testing.T) {
	spec := corev1.PodSpec{
		ImagePullSecrets: []corev1.LocalObjectReference{{Name: "regcred"}},
		Containers: []corev1.Container{{
			Name: "api",
			EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
			}}},
		}},
	}
	cl := plugintest.NewFakeCluster(coveredStore())

	first := MissingRefs(cl, livePod(t, "api-7d9c8-aaaaa", spec, runningStatus("api")))
	second := MissingRefs(cl, livePod(t, "api-7d9c8-bbbbb", spec, runningStatus("api")))

	if len(first) != 2 || len(second) != 2 {
		t.Fatalf("want 2 findings each, got %d and %d", len(first), len(second))
	}
	for i := range first {
		if first[i].Message != second[i].Message {
			t.Errorf("message %d differs across replicas: %q vs %q", i, first[i].Message, second[i].Message)
		}
		if first[i].Fingerprint != second[i].Fingerprint {
			t.Errorf("fingerprint %d differs across replicas: %q vs %q", i, first[i].Fingerprint, second[i].Fingerprint)
		}
		if strings.Contains(first[i].Message, "aaaaa") {
			t.Errorf("message %d names the pod: %q", i, first[i].Message)
		}
	}
}

// The fingerprint is <Reason>|<hash(message)>: same cause folds, different
// causes on one subject stay apart instead of one being silently dropped.
func TestMissingRefsFingerprintSeparatesCauses(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: "api",
			EnvFrom: []corev1.EnvFromSource{
				{ConfigMapRef: &corev1.ConfigMapEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "config-a"},
				}},
				{ConfigMapRef: &corev1.ConfigMapEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "config-b"},
				}},
			},
		}},
	}, runningStatus("api"))

	got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod)
	if len(got) != 2 {
		t.Fatalf("want 2 findings, got %d: %+v", len(got), got)
	}
	if got[0].Reason != got[1].Reason {
		t.Fatalf("both are MissingConfigMap, got %q and %q", got[0].Reason, got[1].Reason)
	}
	if got[0].Fingerprint == got[1].Fingerprint {
		t.Fatal("two missing ConfigMaps on one pod must have distinct fingerprints")
	}
}

func TestMissingRefsSeverityFollowsContainerState(t *testing.T) {
	spec := corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: "api",
			EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
			}}},
		}},
	}
	cl := plugintest.NewFakeCluster(coveredStore())

	tests := []struct {
		name   string
		status corev1.PodStatus
		want   plugin.Health
	}{
		// It started before the object was deleted; it just cannot restart.
		{"running container is degraded", runningStatus("api"), plugin.Warning},
		{"waiting container is broken", waitingStatus("api", "CreateContainerConfigError"), plugin.Error},
		{"never-started container is broken", corev1.PodStatus{Phase: corev1.PodPending}, plugin.Error},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := onlyFinding(t, MissingRefs(cl, livePod(t, "api-aaa", spec, tt.status)))
			if got.Severity != tt.want {
				t.Fatalf("severity = %v, want %v", got.Severity, tt.want)
			}
		})
	}
}

// An imagePullSecret is Warning whatever the container is doing: the pull
// already succeeded for every running pod, and a pod stuck pulling reports that
// through its own health path as image_pull_failed.
func TestMissingRefsImagePullSecretIsAlwaysWarning(t *testing.T) {
	spec := corev1.PodSpec{
		Containers:       []corev1.Container{{Name: "api"}},
		ImagePullSecrets: []corev1.LocalObjectReference{{Name: "regcred"}},
	}
	cl := plugintest.NewFakeCluster(coveredStore())

	for _, status := range []corev1.PodStatus{
		runningStatus("api"),
		waitingStatus("api", "ImagePullBackOff"),
	} {
		got := onlyFinding(t, MissingRefs(cl, livePod(t, "api-aaa", spec, status)))
		if got.Severity != plugin.Warning {
			t.Fatalf("severity = %v, want Warning", got.Severity)
		}
	}
}

func TestMissingRefsNilInputs(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers:       []corev1.Container{{Name: "api"}},
		ImagePullSecrets: []corev1.LocalObjectReference{{Name: "regcred"}},
	}, runningStatus("api"))

	if got := MissingRefs(nil, pod); got != nil {
		t.Errorf("nil cluster: got %+v, want nil", got)
	}
	if got := MissingRefs(plugintest.NewFakeCluster(nil), pod); got != nil {
		t.Errorf("nil store: got %+v, want nil", got)
	}
	if got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), nil); got != nil {
		t.Errorf("nil pod: got %+v, want nil", got)
	}
}

// An object that is not a pod at all decodes to an empty PodSpec and simply
// references nothing — the detector must not panic on it.
func TestMissingRefsOnNonPodObject(t *testing.T) {
	if got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), target("ConfigMap", "app-config")); len(got) != 0 {
		t.Fatalf("want no findings, got %+v", got)
	}
}

// Manifest mode, documented rather than worked around. manifest.Load does not
// default metadata.namespace, and k8s.Store keys a namespaced object as
// "<ns>/<name>" in BOTH the object's own bucket and the "" one. A manifest whose
// Pod omits the namespace while its ConfigMap declares one therefore has a
// referrer looking up "app-config" and a target stored as "default/app-config",
// and the lookup misses.
//
// The two halves below pin both behaviours. This is pre-existing store keying,
// not something the detector introduces, and the fix belongs in manifest.Load
// (default the namespace on load) rather than in a lookup that would have to
// abandon namespace-keying to paper over it.
func TestMissingRefsManifestNamespaceConsistency(t *testing.T) {
	manifestPod := func(namespace string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata":   map[string]any{"name": "api", "namespace": namespace},
			"spec": map[string]any{
				"containers": []any{map[string]any{
					"name": "api",
					"envFrom": []any{map[string]any{
						"configMapRef": map[string]any{"name": "app-config"},
					}},
				}},
			},
		}}
	}
	// manifest.Load dual-keys every object into its own namespace bucket and the
	// "" one; a static store's coverage comes from the bucket being non-empty.
	manifestStore := func(cmNamespace string) *k8s.Store {
		store := k8s.NewStore(nil, "manifests", nil)
		store.MarkStatic()
		cm := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata":   map[string]any{"name": "app-config", "namespace": cmNamespace},
		}}
		store.CacheUpsert(ConfigMapsGVR, cmNamespace, cm)
		store.CacheUpsert(ConfigMapsGVR, "", cm)
		return store
	}

	t.Run("consistent manifest resolves", func(t *testing.T) {
		cl := plugintest.NewFakeCluster(manifestStore(""))
		if got := MissingRefs(cl, manifestPod("")); len(got) != 0 {
			t.Fatalf("want no findings, got %+v", got)
		}
	})

	t.Run("mixed manifest reports a false positive", func(t *testing.T) {
		cl := plugintest.NewFakeCluster(manifestStore(refNS))
		got := MissingRefs(cl, manifestPod(""))
		if len(got) != 1 {
			t.Fatalf("want the documented false positive, got %d findings: %+v", len(got), got)
		}
	})
}

// A restartable init container (a sidecar) reports Running like any other, so a
// reference it names while up is degraded, not broken.
func TestMissingRefsSeverityFollowsRunningInitContainer(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{Name: "api"}},
		InitContainers: []corev1.Container{{
			Name: "sidecar",
			EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "sidecar-config"},
			}}},
		}},
	}, corev1.PodStatus{
		Phase: corev1.PodRunning,
		InitContainerStatuses: []corev1.ContainerStatus{{
			Name:  "sidecar",
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}},
	})

	got := onlyFinding(t, MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod))
	if got.Severity != plugin.Warning {
		t.Fatalf("severity = %v, want Warning", got.Severity)
	}
}

// A plain env var carries no reference at all and must be walked past.
func TestMissingRefsIgnoresLiteralEnvVars(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: "api",
			Env: []corev1.EnvVar{
				{Name: "LOG_LEVEL", Value: "debug"},
				{Name: "POD_IP", ValueFrom: &corev1.EnvVarSource{
					FieldRef: &corev1.ObjectFieldSelector{FieldPath: "status.podIP"},
				}},
			},
		}},
	}, runningStatus("api"))

	if got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), pod); len(got) != 0 {
		t.Fatalf("want no findings, got %+v", got)
	}
}

// The coverage gate applies to the key check too, not just to plain object
// references: an unobservable ConfigMaps bucket says nothing about a key.
func TestMissingRefsKeyRefIsSilentWhileBucketIsUnsynced(t *testing.T) {
	pod := livePod(t, "api-aaa", corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: "api",
			Env: []corev1.EnvVar{{
				Name: "LOG_LEVEL",
				ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
					Key:                  "log_level",
				}},
			}},
		}},
	}, runningStatus("api"))

	store := k8s.NewStore(nil, "test", nil)
	store.Subscribe(ConfigMapsGVR, refNS)

	if got := MissingRefs(plugintest.NewFakeCluster(store), pod); len(got) != 0 {
		t.Fatalf("unsynced bucket must yield zero findings, got %+v", got)
	}
}

// An object shaped like a pod but with a spec the typed decoder rejects is
// skipped rather than panicking or half-scanned.
func TestMissingRefsUndecodableObject(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   map[string]any{"name": "api", "namespace": refNS},
		"spec":       map[string]any{"containers": "not-a-list"},
	}}

	if got := MissingRefs(plugintest.NewFakeCluster(coveredStore()), obj); got != nil {
		t.Fatalf("want nil, got %+v", got)
	}
}
