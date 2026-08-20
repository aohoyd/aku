package pods

import (
	"strings"
	"testing"

	"github.com/aohoyd/aku/internal/plugin"
	"github.com/charmbracelet/x/ansi"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestRenderStatusRunning(t *testing.T) {
	result := renderStatus("Running", false)
	if ansi.Strip(result) != "Running" {
		t.Fatalf("expected stripped text 'Running', got %q", ansi.Strip(result))
	}
}

func TestRenderStatusFailed(t *testing.T) {
	result := renderStatus("Failed", false)
	if ansi.Strip(result) != "Failed" {
		t.Fatalf("expected stripped text 'Failed', got %q", ansi.Strip(result))
	}
}

func TestRenderStatusUnknown(t *testing.T) {
	result := renderStatus("SomethingElse", false)
	if result != "SomethingElse" {
		t.Fatalf("unknown phases should be returned plain, got %q", result)
	}
}

func TestRenderStatusRunningNotFullyReady(t *testing.T) {
	result := renderStatus("Running", true)
	stripped := ansi.Strip(result)
	if stripped != "Running" {
		t.Fatalf("expected stripped text 'Running', got %q", stripped)
	}
	// Should use FgFailed (red), not FgRunning (green).
	expected := plugin.StyledFg("Running", plugin.FgFailed)
	if result != expected {
		t.Fatalf("expected red-styled Running, got %q", result)
	}
}

func TestRenderStatusRunningFullyReady(t *testing.T) {
	result := renderStatus("Running", false)
	stripped := ansi.Strip(result)
	if stripped != "Running" {
		t.Fatalf("expected stripped text 'Running', got %q", stripped)
	}
	// Should use FgRunning (green) — same as before.
	expected := plugin.StyledFg("Running", plugin.FgRunning)
	if result != expected {
		t.Fatalf("expected green-styled Running, got %q", result)
	}
}

func TestRenderStatusPreservesBackground(t *testing.T) {
	result := renderStatus("Running", false)
	// Must NOT contain \x1b[0m (full reset) — only \x1b[39m (fg-only reset)
	if strings.Contains(result, "\x1b[0m") {
		t.Fatal("renderStatus must not use full SGR reset (\\e[0m); use fg-only reset (\\e[39m)")
	}
}

func TestReadyCountAllReady(t *testing.T) {
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"spec": map[string]any{
				"containers": []any{
					map[string]any{"name": "main"},
				},
			},
			"status": map[string]any{
				"containerStatuses": []any{
					map[string]any{
						"name":  "main",
						"ready": true,
						"state": map[string]any{"running": map[string]any{}},
					},
				},
			},
		},
	}
	ready, total := readyCount(obj)
	if ready != 1 || total != 1 {
		t.Fatalf("expected (1, 1), got (%d, %d)", ready, total)
	}
}

func TestReadyCountPartialReady(t *testing.T) {
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"spec": map[string]any{
				"containers": []any{
					map[string]any{"name": "app"},
					map[string]any{"name": "sidecar"},
					map[string]any{"name": "proxy"},
				},
			},
			"status": map[string]any{
				"containerStatuses": []any{
					map[string]any{"name": "app", "ready": true, "state": map[string]any{"running": map[string]any{}}},
					map[string]any{"name": "sidecar", "ready": true, "state": map[string]any{"running": map[string]any{}}},
					map[string]any{"name": "proxy", "ready": false, "state": map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}},
				},
			},
		},
	}
	ready, total := readyCount(obj)
	if ready != 2 || total != 3 {
		t.Fatalf("expected (2, 3), got (%d, %d)", ready, total)
	}
}

func TestPluginRowHealth(t *testing.T) {
	pod := func(phase string, ready, total int) *unstructured.Unstructured {
		containers := make([]any, total)
		for i := range containers {
			containers[i] = map[string]any{"name": "c"}
		}
		statuses := make([]any, total)
		for i := range statuses {
			statuses[i] = map[string]any{"name": "c", "ready": i < ready}
		}
		return &unstructured.Unstructured{
			Object: map[string]any{
				"spec": map[string]any{"containers": containers},
				"status": map[string]any{
					"phase":             phase,
					"containerStatuses": statuses,
				},
			},
		}
	}

	tests := []struct {
		name string
		obj  *unstructured.Unstructured
		want plugin.Health
	}{
		{"running all ready", pod("Running", 2, 2), plugin.Healthy},
		{"running partial ready", pod("Running", 1, 2), plugin.Error},
		// status.phase delivered directly as a failure string (no container
		// status overrides it) → Error.
		{"phase failed direct", pod("Failed", 0, 1), plugin.Error},
		{
			// Container terminated with reason OOMKilled makes computePodStatus
			// surface "OOMKilled" as the phase → Error.
			name: "oom killed",
			obj: &unstructured.Unstructured{
				Object: map[string]any{
					"spec": map[string]any{"containers": []any{map[string]any{"name": "c"}}},
					"status": map[string]any{
						"phase": "Running",
						"containerStatuses": []any{
							map[string]any{
								"name":  "c",
								"ready": false,
								"state": map[string]any{"terminated": map[string]any{"reason": "OOMKilled", "exitCode": int64(137)}},
							},
						},
					},
				},
			},
			want: plugin.Error,
		},
		{
			// A pod with a deletionTimestamp computes phase "Terminating" → Error.
			name: "terminating",
			obj: &unstructured.Unstructured{
				Object: map[string]any{
					"metadata": map[string]any{"deletionTimestamp": "2026-06-20T10:00:00Z"},
					"spec":     map[string]any{"containers": []any{map[string]any{"name": "c"}}},
					"status": map[string]any{
						"phase":             "Running",
						"containerStatuses": []any{map[string]any{"name": "c", "ready": true}},
					},
				},
			},
			want: plugin.Error,
		},
		// Running pod with zero containers: total == 0 so the ready<total branch
		// cannot fire; the current code returns Healthy. Lock that branch.
		{"running zero containers", pod("Running", 0, 0), plugin.Healthy},
		{
			name: "crash loop back off",
			obj: &unstructured.Unstructured{
				Object: map[string]any{
					"spec": map[string]any{"containers": []any{map[string]any{"name": "c"}}},
					"status": map[string]any{
						"phase": "Running",
						"containerStatuses": []any{
							map[string]any{
								"name":  "c",
								"ready": false,
								"state": map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}},
							},
						},
					},
				},
			},
			want: plugin.Error,
		},
		{
			name: "image pull back off",
			obj: &unstructured.Unstructured{
				Object: map[string]any{
					"spec": map[string]any{"containers": []any{map[string]any{"name": "c"}}},
					"status": map[string]any{
						"phase": "Pending",
						"containerStatuses": []any{
							map[string]any{
								"name":  "c",
								"ready": false,
								"state": map[string]any{"waiting": map[string]any{"reason": "ImagePullBackOff"}},
							},
						},
					},
				},
			},
			want: plugin.Error,
		},
		{"pending", pod("Pending", 0, 1), plugin.Warning},
		{
			name: "container creating",
			obj: &unstructured.Unstructured{
				Object: map[string]any{
					"spec": map[string]any{"containers": []any{map[string]any{"name": "c"}}},
					"status": map[string]any{
						"phase": "Pending",
						"containerStatuses": []any{
							map[string]any{
								"name":  "c",
								"ready": false,
								"state": map[string]any{"waiting": map[string]any{"reason": "ContainerCreating"}},
							},
						},
					},
				},
			},
			want: plugin.Warning,
		},
		{"succeeded", pod("Succeeded", 0, 1), plugin.Healthy},
		{
			name: "completed",
			obj: &unstructured.Unstructured{
				Object: map[string]any{
					"spec": map[string]any{"containers": []any{map[string]any{"name": "c"}}},
					"status": map[string]any{
						"phase": "Failed",
						"containerStatuses": []any{
							map[string]any{
								"name":  "c",
								"ready": false,
								"state": map[string]any{"terminated": map[string]any{"reason": "Completed", "exitCode": int64(0)}},
							},
						},
					},
				},
			},
			want: plugin.Healthy,
		},
		{
			name: "missing status does not panic",
			obj: &unstructured.Unstructured{
				Object: map[string]any{
					"spec": map[string]any{"containers": []any{map[string]any{"name": "c"}}},
				},
			},
			want: plugin.Healthy, // extractPodPhase returns "Unknown" -> default Healthy
		},
	}

	p := New().(*Plugin)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := p.RowHealth(tt.obj)
			if got != tt.want {
				t.Fatalf("RowHealth() = %v, want %v", got, tt.want)
			}
		})
	}
}

// podHealthFixture is one row of the RowHealth/HealthReason/HealthCategory
// truth table.
type podHealthFixture struct {
	name         string
	obj          *unstructured.Unstructured
	wantHealth   plugin.Health
	wantReason   string
	wantCategory plugin.Category
}

// podHealthFixtures is shared by the health, reason and biconditional tests so
// all three provably run over the same inputs. Each fixture is named for the
// phase computePodStatus derives from it, since that string is what both methods
// key on.
var podHealthFixtures = []podHealthFixture{
	{
		name:         "crash loop back off",
		obj:          healthPod("Running", containerStatus(false, waitingState("CrashLoopBackOff"))),
		wantHealth:   plugin.Error,
		wantReason:   "CrashLoopBackOff",
		wantCategory: plugin.CategoryCrashLoop,
	},
	{
		name:         "image pull back off",
		obj:          healthPod("Pending", containerStatus(false, waitingState("ImagePullBackOff"))),
		wantHealth:   plugin.Error,
		wantReason:   "ImagePullBackOff",
		wantCategory: plugin.CategoryImagePullFailed,
	},
	{
		// The rest of the pull family. All four flap between each other on
		// retries, so they must share one category or the row's identity churns.
		name:         "err image pull",
		obj:          healthPod("Pending", containerStatus(false, waitingState("ErrImagePull"))),
		wantHealth:   plugin.Error,
		wantReason:   "ErrImagePull",
		wantCategory: plugin.CategoryImagePullFailed,
	},
	{
		name:         "invalid image name",
		obj:          healthPod("Pending", containerStatus(false, waitingState("InvalidImageName"))),
		wantHealth:   plugin.Error,
		wantReason:   "InvalidImageName",
		wantCategory: plugin.CategoryImagePullFailed,
	},
	{
		// The fourth member of the pull family is the odd one out: plugin
		// IsFailedPhase does not list "ImageInspectError", so RowHealth calls
		// this pod Healthy and neither a reason nor a category is produced. The
		// mapping still names it (see podCategory) so the family stays whole if
		// the phase set ever gains it; this fixture pins the fact that the
		// health path cannot reach it today.
		name:         "image inspect error is not a health signal",
		obj:          healthPod("Pending", containerStatus(false, waitingState("ImageInspectError"))),
		wantHealth:   plugin.Healthy,
		wantReason:   "",
		wantCategory: "",
	},
	{
		name:         "oom killed",
		obj:          healthPod("Running", containerStatus(false, terminatedState("OOMKilled", 137))),
		wantHealth:   plugin.Error,
		wantReason:   "OOMKilled",
		wantCategory: plugin.CategoryOOMKilled,
	},
	{
		// An init container that died takes over the phase entirely, so the
		// reason is prefixed and the app containers are never consulted.
		name: "init container error",
		obj: withInitContainer(
			healthPod("Pending", containerStatus(false, waitingState("PodInitializing"))),
			terminatedState("Error", 1),
		),
		wantHealth:   plugin.Error,
		wantReason:   "Init:Error",
		wantCategory: plugin.CategoryInitContainerFailed,
	},
	{
		// A generated Init: form rather than a named kubelet reason — the shape
		// that makes an exhaustive reason→category table impossible and that the
		// "Init:" prefix match exists to cover.
		name: "init container exit code",
		obj: withInitContainer(
			healthPod("Pending", containerStatus(false, waitingState("PodInitializing"))),
			terminatedState("", 137),
		),
		wantHealth:   plugin.Error,
		wantReason:   "Init:ExitCode:137",
		wantCategory: plugin.CategoryInitContainerFailed,
	},
	{
		// The kubelet's own word for a container that exited nonzero. This is the
		// middle of the crash oscillation — the same container reads
		// CrashLoopBackOff while it waits and "Error" the instant it dies — so it
		// MUST carry the same category, or the row's identity dies mid-incident.
		name:         "terminated error",
		obj:          healthPod("Running", containerStatus(false, terminatedState("Error", 1))),
		wantHealth:   plugin.Error,
		wantReason:   "Error",
		wantCategory: plugin.CategoryCrashLoop,
	},
	{
		// status.phase "Failed" with nothing more specific underneath it: the
		// other half of the same oscillation, and the shape a pod that has given
		// up presents as. Closest runtime family is the crash.
		name:         "phase failed",
		obj:          healthPod("Failed"),
		wantHealth:   plugin.Error,
		wantReason:   "Failed",
		wantCategory: plugin.CategoryCrashLoop,
	},
	{
		// No terminated reason and no signal: computePodStatus falls back to the
		// raw exit code, which IsFailedPhase matches on the "ExitCode:" prefix.
		// It is the SAME termination the kubelet usually labels "Error", just
		// unlabelled, so it joins the same family — and the exit code varies
		// between restarts, which would churn the row name on its own.
		name:         "terminated exit code only",
		obj:          healthPod("Running", containerStatus(false, terminatedState("", 137))),
		wantHealth:   plugin.Error,
		wantReason:   "ExitCode:137",
		wantCategory: plugin.CategoryCrashLoop,
	},
	{
		name:         "pending",
		obj:          healthPod("Pending", containerStatus(false, nil)),
		wantHealth:   plugin.Warning,
		wantReason:   "Pending",
		wantCategory: plugin.CategoryContainerWaiting,
	},
	{
		name:         "container creating",
		obj:          healthPod("Pending", containerStatus(false, waitingState("ContainerCreating"))),
		wantHealth:   plugin.Warning,
		wantReason:   "ContainerCreating",
		wantCategory: plugin.CategoryContainerWaiting,
	},
	{
		name:         "create container config error",
		obj:          healthPod("Pending", containerStatus(false, waitingState("CreateContainerConfigError"))),
		wantHealth:   plugin.Error,
		wantReason:   "CreateContainerConfigError",
		wantCategory: plugin.CategoryContainerWaiting,
	},
	{
		name:         "create container error",
		obj:          healthPod("Pending", containerStatus(false, waitingState("CreateContainerError"))),
		wantHealth:   plugin.Error,
		wantReason:   "CreateContainerError",
		wantCategory: plugin.CategoryContainerWaiting,
	},
	{
		name:         "run container error",
		obj:          healthPod("Pending", containerStatus(false, waitingState("RunContainerError"))),
		wantHealth:   plugin.Error,
		wantReason:   "RunContainerError",
		wantCategory: plugin.CategoryContainerWaiting,
	},
	{
		// Running but short of ready containers: bare "Running" would be useless
		// in a REASON column, so the shortfall itself is the reason.
		name: "running partially ready",
		obj: healthPod("Running",
			containerStatus(true, runningState()),
			containerStatus(true, runningState()),
			containerStatus(false, nil),
		),
		wantHealth: plugin.Error,
		wantReason: "NotReady (2/3)",
		// Its own family, not container_waiting: every container is BUILT and
		// running here, so nothing a missing reference could explain.
		wantCategory: plugin.CategoryReadinessFailed,
	},
	{
		name: "running all ready",
		obj: healthPod("Running",
			containerStatus(true, runningState()),
			containerStatus(true, runningState()),
		),
		wantHealth:   plugin.Healthy,
		wantReason:   "",
		wantCategory: "",
	},
	{
		name:         "succeeded",
		obj:          healthPod("Succeeded"),
		wantHealth:   plugin.Healthy,
		wantReason:   "",
		wantCategory: "",
	},
	{
		name:         "completed",
		obj:          healthPod("Failed", containerStatus(false, terminatedState("Completed", 0))),
		wantHealth:   plugin.Healthy,
		wantReason:   "",
		wantCategory: "",
	},
	{
		// The reason is still reported for a terminating pod; excluding it from
		// the issues queue is the issues plugin's job, not this method's. A pod
		// on its way out is not waiting to start and not looping, so it belongs
		// to no defined family — Unknown, not a borrowed category. The queue
		// filters terminating pods upstream, so this is near-unreachable there.
		name:         "terminating",
		obj:          withDeletionTimestamp(healthPod("Running", containerStatus(true, runningState()))),
		wantHealth:   plugin.Error,
		wantReason:   "Terminating",
		wantCategory: plugin.CategoryUnknown,
	},
	{
		// One container finished while another still runs, and no Ready
		// condition says the pod is serving: computePodStatus rewrites
		// "Completed" to "NotReady", which IsPendingPhase treats as
		// transitional. Distinct from the "NotReady (n/m)" shortfall above —
		// the phase here is not "Running", so no count is appended.
		name: "not ready",
		obj: healthPod("Running",
			containerStatus(false, terminatedState("Completed", 0)),
			containerStatus(true, runningState()),
		),
		wantHealth:   plugin.Warning,
		wantReason:   "NotReady",
		wantCategory: plugin.CategoryReadinessFailed,
	},
	{
		// Neither phase nor reason present: computePodStatus says "Unknown",
		// which neither IsFailedPhase nor IsPendingPhase claims, so RowHealth
		// falls through to Healthy and the reason must agree.
		name:         "unknown",
		obj:          healthPod(""),
		wantHealth:   plugin.Healthy,
		wantReason:   "",
		wantCategory: "",
	},
}

func TestPodRowHealthFixtures(t *testing.T) {
	p := New().(*Plugin)
	for _, tc := range podHealthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			if got := p.RowHealth(tc.obj); got != tc.wantHealth {
				t.Errorf("RowHealth = %v, want %v (phase %q)", got, tc.wantHealth, extractPodPhase(tc.obj))
			}
		})
	}
}

func TestPodHealthReason(t *testing.T) {
	p := New().(*Plugin)
	for _, tc := range podHealthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			if got := p.HealthReason(tc.obj); got != tc.wantReason {
				t.Errorf("HealthReason = %q, want %q", got, tc.wantReason)
			}
		})
	}
}

// TestPodHealthBiconditional pins the contract the issues queue rests on:
// RowHealth != Healthy exactly when HealthReason != "". A drift here ships as a
// blank REASON cell or a broken pod silently missing from the queue.
func TestPodHealthBiconditional(t *testing.T) {
	p := New().(*Plugin)
	for _, tc := range podHealthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			unhealthy := p.RowHealth(tc.obj) != plugin.Healthy
			hasReason := p.HealthReason(tc.obj) != ""
			if unhealthy != hasReason {
				t.Errorf("biconditional violated: RowHealth != Healthy is %v but HealthReason != \"\" is %v", unhealthy, hasReason)
			}
		})
	}
}

func TestPodHealthCategory(t *testing.T) {
	p := New().(*Plugin)
	for _, tc := range podHealthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			if got := p.HealthCategory(tc.obj); got != tc.wantCategory {
				t.Errorf("HealthCategory = %q, want %q (reason %q)", got, tc.wantCategory, p.HealthReason(tc.obj))
			}
		})
	}
}

// TestPodHealthCategoryBiconditional pins the second half of the triple's
// contract: RowHealth != Healthy exactly when HealthCategory != "". "" means
// healthy, so a non-Healthy pod that returned "" would be dropped from the
// issues queue entirely rather than landing under CategoryUnknown.
func TestPodHealthCategoryBiconditional(t *testing.T) {
	p := New().(*Plugin)
	for _, tc := range podHealthFixtures {
		t.Run(tc.name, func(t *testing.T) {
			unhealthy := p.RowHealth(tc.obj) != plugin.Healthy
			hasCategory := p.HealthCategory(tc.obj) != ""
			if unhealthy != hasCategory {
				t.Errorf("biconditional violated: RowHealth != Healthy is %v but HealthCategory != \"\" is %v", unhealthy, hasCategory)
			}
		})
	}
}

// TestPodCategoryForReason covers the reason→category mapping directly, for the
// families whose members the health path cannot currently produce and for the
// generated Init:/Signal:/ExitCode: forms that make the vocabulary open-ended.
// The fixture table above is the authority on what is reachable; this table is
// the authority on what the mapping *means*.
func TestPodCategoryForReason(t *testing.T) {
	tests := []struct {
		reason string
		want   plugin.Category
	}{
		{"CrashLoopBackOff", plugin.CategoryCrashLoop},
		{"ImagePullBackOff", plugin.CategoryImagePullFailed},
		{"ErrImagePull", plugin.CategoryImagePullFailed},
		{"InvalidImageName", plugin.CategoryImagePullFailed},
		{"ImageInspectError", plugin.CategoryImagePullFailed},
		{"OOMKilled", plugin.CategoryOOMKilled},
		{"CreateContainerConfigError", plugin.CategoryContainerWaiting},
		{"CreateContainerError", plugin.CategoryContainerWaiting},
		{"RunContainerError", plugin.CategoryContainerWaiting},
		{"ContainerCreating", plugin.CategoryContainerWaiting},
		{"Pending", plugin.CategoryContainerWaiting},
		// The readiness family, and deliberately NOT container_waiting: both
		// spellings mean the containers are up and a probe is failing, which no
		// missing ConfigMap/Secret/pull secret can cause — and while they shared
		// container_waiting the issues queue's structural-root fold deleted the
		// probe row and relabelled the incident as the dangling reference.
		{"NotReady", plugin.CategoryReadinessFailed},
		{"NotReady (2/3)", plugin.CategoryReadinessFailed},
		// Every generated Init: form is an init failure, whatever follows.
		{"Init:Error", plugin.CategoryInitContainerFailed},
		{"Init:CrashLoopBackOff", plugin.CategoryInitContainerFailed},
		{"Init:Signal:9", plugin.CategoryInitContainerFailed},
		{"Init:ExitCode:1", plugin.CategoryInitContainerFailed},
		{"Init:0/2", plugin.CategoryInitContainerFailed},
		// Every way a container reports having died runs with the crash family.
		// {"Error", CategoryUnknown} was pinned here deliberately by task 2, on the
		// reasoning that "one nonzero exit is not yet a restart loop", and was
		// deliberately CHANGED by task 14a: category is not a severity judgement
		// about how many times something has crashed, it is the family key that
		// holds a row's identity still while the kubelet flaps the reason. Leaving
		// these under unknown re-anchored the drill-down mid-incident AND resurrected
		// the parent-rollup duplicate (unknown is not in issues' childCategories).
		{"Error", plugin.CategoryCrashLoop},
		{"Failed", plugin.CategoryCrashLoop},
		{"Signal:9", plugin.CategoryCrashLoop},
		{"ExitCode:137", plugin.CategoryCrashLoop},
		// Unmapped, deliberately: a pod on its way out is not looping, and there is
		// no terminating family. (Filtered out of the issues queue upstream anyway.)
		{"Terminating", plugin.CategoryUnknown},
		{"SomeKubeletReasonFromTheFuture", plugin.CategoryUnknown},
	}
	for _, tc := range tests {
		t.Run(tc.reason, func(t *testing.T) {
			if got := podCategory(tc.reason); got != tc.want {
				t.Errorf("podCategory(%q) = %q, want %q", tc.reason, got, tc.want)
			}
		})
	}
}

// TestPodCategoryAbsorbsTheCrashFamily is the point of the Category field, stated
// as the property rather than as five independent expectations: while ONE incident
// runs, the kubelet oscillates the reason across the whole termination family —
// CrashLoopBackOff while the container waits out its back-off, "Error" the instant
// it dies again, "Failed" once the pod gives up, and the unlabelled "ExitCode:N" /
// "Signal:N" forms when it supplies no reason at all — and every one of them must
// answer the SAME category.
//
// It matters because the issues row's NAME embeds the category
// (`pod.default.api.crashloop`), and that name is the entire drill-down contract:
// a category that flips mid-incident destroys and re-creates the row, so a pane
// drilled into it loses its anchor at the worst possible moment. Equality between
// the members is therefore the assertion, not each member's value in isolation.
func TestPodCategoryAbsorbsTheCrashFamily(t *testing.T) {
	oscillation := []string{"CrashLoopBackOff", "Error", "Failed", "ExitCode:137", "Signal:9"}

	first := podCategory(oscillation[0])
	for _, reason := range oscillation[1:] {
		if got := podCategory(reason); got != first {
			t.Errorf("podCategory(%q) = %q, but podCategory(%q) = %q — the reason flapping "+
				"within one incident re-anchors the row", reason, got, oscillation[0], first)
		}
	}
	if first != plugin.CategoryCrashLoop {
		t.Errorf("the crash family folds to %q, want %q", first, plugin.CategoryCrashLoop)
	}
}

// TestPodHealthCategoryAbsorbsTheCrashFamilyOnRealPods is the same property one
// layer up, over actual pod objects rather than reason strings: these are the four
// shapes one crashing container really presents as between two informer ticks, and
// HealthCategory — what the issues queue calls — must not tell them apart.
func TestPodHealthCategoryAbsorbsTheCrashFamilyOnRealPods(t *testing.T) {
	p := New().(*Plugin)
	ticks := map[string]*unstructured.Unstructured{
		"waiting out the back-off": healthPod("Running", containerStatus(false, waitingState("CrashLoopBackOff"))),
		"just died, labelled":      healthPod("Running", containerStatus(false, terminatedState("Error", 1))),
		"just died, unlabelled":    healthPod("Running", containerStatus(false, terminatedState("", 137))),
		"pod gave up":              healthPod("Failed"),
	}
	for name, obj := range ticks {
		if got := p.HealthCategory(obj); got != plugin.CategoryCrashLoop {
			t.Errorf("%s: HealthCategory = %q, want %q (reason %q)",
				name, got, plugin.CategoryCrashLoop, p.HealthReason(obj))
		}
	}
}

// TestPodCategoryOOMKilledSurvivesTheCrashFamily guards the ordering the new case
// could plausibly break. radar nests its OOM test INSIDE the "Error"/"Failed" arm
// (it reads a separate LastTerminatedReason field), which invites the same shape
// here — but aku needs no such nesting: computePodStatus copies the terminated
// container's reason straight into the phase, so an OOM-killed container presents
// as the literal phase "OOMKilled" and never as "Error". The two are disjoint
// exact-match cases, and this test pins that they stay disjoint.
func TestPodCategoryOOMKilledSurvivesTheCrashFamily(t *testing.T) {
	p := New().(*Plugin)
	oom := healthPod("Running", containerStatus(false, terminatedState("OOMKilled", 137)))

	if got := extractPodPhase(oom); got != "OOMKilled" {
		t.Fatalf("an OOM-killed pod presents as phase %q, want %q — the premise of the "+
			"category ordering below", got, "OOMKilled")
	}
	if got := p.HealthCategory(oom); got != plugin.CategoryOOMKilled {
		t.Errorf("HealthCategory = %q, want %q — the crash family swallowed the OOM kill",
			got, plugin.CategoryOOMKilled)
	}
	if podCategory("OOMKilled") == podCategory("Error") {
		t.Error("OOMKilled and Error share a category; OOM must stay its own family")
	}
}

// withLastTerminated stamps a lastState.terminated.reason onto the pod's i-th
// container status — the field the kubelet keeps the PREVIOUS death in while the
// container waits out its back-off.
func withLastTerminated(obj *unstructured.Unstructured, i int, reason string) *unstructured.Unstructured {
	statuses, _, _ := unstructured.NestedSlice(obj.Object, "status", "containerStatuses")
	cs := statuses[i].(map[string]any)
	cs["lastState"] = map[string]any{"terminated": map[string]any{"reason": reason, "exitCode": int64(137)}}
	statuses[i] = cs
	_ = unstructured.SetNestedSlice(obj.Object, statuses, "status", "containerStatuses")
	return obj
}

// TestHealthCategoryAbsorbsTheOOMOscillation is the OOM family's version of the
// crash family's fold, and the reason HealthCategory reads lastState at all.
//
// A container the kernel keeps OOM-killing does not sit on one reason: it reads
// "OOMKilled" the instant it dies (computePodStatus copies a terminated
// container's reason into the phase) and "CrashLoopBackOff" while it waits out
// the back-off, alternating across informer ticks. Classified from the reason
// string alone those are two categories, so the issues row's name — which embeds
// the category and IS the drill-down contract — flips
// `pod.ns.api.oom_killed` ↔ `pod.ns.api.crashloop` mid-incident: the drilled
// pane stops updating and the row is destroyed and re-created under the cursor.
// All three ticks must therefore answer one category.
func TestHealthCategoryAbsorbsTheOOMOscillation(t *testing.T) {
	p := New().(*Plugin)
	backOff := func() *unstructured.Unstructured {
		return withLastTerminated(
			healthPod("Running", containerStatus(false, waitingState("CrashLoopBackOff"))), 0, "OOMKilled")
	}
	ticks := []struct {
		name string
		obj  *unstructured.Unstructured
	}{
		{"killed", healthPod("Running", containerStatus(false, terminatedState("OOMKilled", 137)))},
		{"backing off after the kill", backOff()},
		{"killed again", healthPod("Running", containerStatus(false, terminatedState("OOMKilled", 137)))},
	}
	for _, tick := range ticks {
		if got := p.HealthCategory(tick.obj); got != plugin.CategoryOOMKilled {
			t.Errorf("%s: HealthCategory = %q, want %q (reason %q) — the OOM family flipped mid-incident",
				tick.name, got, plugin.CategoryOOMKilled, p.HealthReason(tick.obj))
		}
	}
}

// The classification is a classification and nothing else: the STATUS column,
// the row tint and the phase string must be byte-identical with and without a
// lastState, or the fold above would have leaked into every pods view.
func TestOOMLastStateDoesNotChangeStatusOrHealth(t *testing.T) {
	p := New().(*Plugin)
	plain := healthPod("Running", containerStatus(false, waitingState("CrashLoopBackOff")))
	withOOM := withLastTerminated(
		healthPod("Running", containerStatus(false, waitingState("CrashLoopBackOff"))), 0, "OOMKilled")

	if got, want := extractPodPhase(withOOM), extractPodPhase(plain); got != want {
		t.Errorf("phase = %q, want %q — computePodStatus must not see lastState", got, want)
	}
	if got, want := p.RowHealth(withOOM), p.RowHealth(plain); got != want {
		t.Errorf("RowHealth = %v, want %v", got, want)
	}
	if got, want := p.HealthReason(withOOM), p.HealthReason(plain); got != want {
		t.Errorf("HealthReason = %q, want %q", got, want)
	}
	if got := p.HealthCategory(plain); got != plugin.CategoryCrashLoop {
		t.Errorf("HealthCategory without a lastState = %q, want %q", got, plugin.CategoryCrashLoop)
	}
}

// Only an OOM death promotes. A plain non-OOM "Error" in lastState is the
// ordinary crash loop the crash family already covers, and reading it as
// anything else would move every crashlooping row into oom_killed.
func TestCrashLoopWithNonOOMLastStateStaysCrashLoop(t *testing.T) {
	p := New().(*Plugin)
	for _, reason := range []string{"Error", "Completed", ""} {
		obj := withLastTerminated(
			healthPod("Running", containerStatus(false, waitingState("CrashLoopBackOff"))), 0, reason)
		if got := p.HealthCategory(obj); got != plugin.CategoryCrashLoop {
			t.Errorf("lastState reason %q: HealthCategory = %q, want %q", reason, got, plugin.CategoryCrashLoop)
		}
	}
}

// The lastState is read off the SAME container computePodStatus took the reason
// from — the lowest-indexed one whose state would have set it — and not off
// whichever container happens to carry an OOM.
//
// Both cases below have two containers and exactly one OOM in a lastState. In
// the first the OOM belongs to the container that owns the reason; in the second
// it belongs to a container computePodStatus never consulted, so the row must
// stay in the crash family.
func TestOOMLastStateFollowsTheContainerThatOwnsTheReason(t *testing.T) {
	p := New().(*Plugin)

	owning := healthPod("Running",
		containerStatus(false, waitingState("CrashLoopBackOff")),
		containerStatus(true, runningState()),
	)
	withLastTerminated(owning, 0, "OOMKilled")
	if got := extractPodPhase(owning); got != "CrashLoopBackOff" {
		t.Fatalf("phase = %q, want CrashLoopBackOff — the premise of this test", got)
	}
	if got := p.HealthCategory(owning); got != plugin.CategoryOOMKilled {
		t.Errorf("HealthCategory = %q, want %q — the reason's own container was OOM-killed",
			got, plugin.CategoryOOMKilled)
	}

	// Container 0 owns the reason (computePodStatus's reverse walk lets the
	// lowest index win) and died of a plain Error; container 1's OOM is somebody
	// else's death.
	other := healthPod("Running",
		containerStatus(false, waitingState("CrashLoopBackOff")),
		containerStatus(false, waitingState("CrashLoopBackOff")),
	)
	withLastTerminated(other, 0, "Error")
	withLastTerminated(other, 1, "OOMKilled")
	if got := p.HealthCategory(other); got != plugin.CategoryCrashLoop {
		t.Errorf("HealthCategory = %q, want %q — the OOM belongs to a container the reason did not come from",
			got, plugin.CategoryCrashLoop)
	}
}

// healthPod builds a pod fixture with one spec container per supplied container
// status, since readyCount takes the total from the spec and the ready count
// from the statuses. An empty phase omits status entirely, exercising the
// missing-field path.
func healthPod(phase string, statuses ...map[string]any) *unstructured.Unstructured {
	containers := make([]any, len(statuses))
	css := make([]any, len(statuses))
	for i, cs := range statuses {
		containers[i] = map[string]any{"name": "c"}
		css[i] = cs
	}

	status := map[string]any{}
	if phase != "" {
		status["phase"] = phase
	}
	if len(css) > 0 {
		status["containerStatuses"] = css
	}

	obj := map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   map[string]any{"name": "api", "namespace": "default"},
		"spec":       map[string]any{"containers": containers},
	}
	if len(status) > 0 {
		obj["status"] = status
	}
	return &unstructured.Unstructured{Object: obj}
}

// containerStatus builds one status.containerStatuses entry. A nil state means
// the container reports no state at all — what a pod looks like between
// scheduling and container start, and the case computePodStatus leaves the phase
// untouched for.
func containerStatus(ready bool, state map[string]any) map[string]any {
	cs := map[string]any{"name": "c", "ready": ready}
	if state != nil {
		cs["state"] = state
	}
	return cs
}

func waitingState(reason string) map[string]any {
	return map[string]any{"waiting": map[string]any{"reason": reason}}
}

// terminatedState builds a terminated state; an empty reason omits the field so
// computePodStatus falls back to the exit code.
func terminatedState(reason string, exitCode int64) map[string]any {
	term := map[string]any{"exitCode": exitCode}
	if reason != "" {
		term["reason"] = reason
	}
	return map[string]any{"terminated": term}
}

func runningState() map[string]any {
	return map[string]any{"running": map[string]any{}}
}

// withInitContainer adds one init container to both spec (which supplies
// computePodStatus's "Init:i/total" denominator) and status.
func withInitContainer(obj *unstructured.Unstructured, state map[string]any) *unstructured.Unstructured {
	_ = unstructured.SetNestedSlice(obj.Object,
		[]any{map[string]any{"name": "init"}}, "spec", "initContainers")
	_ = unstructured.SetNestedSlice(obj.Object,
		[]any{map[string]any{"name": "init", "ready": false, "state": state}},
		"status", "initContainerStatuses")
	return obj
}

func withDeletionTimestamp(obj *unstructured.Unstructured) *unstructured.Unstructured {
	_ = unstructured.SetNestedField(obj.Object, "2026-08-17T10:00:00Z",
		"metadata", "deletionTimestamp")
	return obj
}

func TestReadyCountNoStatus(t *testing.T) {
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"spec": map[string]any{
				"containers": []any{
					map[string]any{"name": "main"},
					map[string]any{"name": "sidecar"},
				},
			},
		},
	}
	ready, total := readyCount(obj)
	if ready != 0 || total != 2 {
		t.Fatalf("expected (0, 2), got (%d, %d)", ready, total)
	}
}
