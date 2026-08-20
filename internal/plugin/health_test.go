package plugin

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestWorkloadHealth(t *testing.T) {
	tests := []struct {
		name    string
		ready   int32
		desired int32
		want    Health
	}{
		{"desired zero", 0, 0, Healthy},
		{"ready equals desired", 3, 3, Healthy},
		{"ready below desired", 1, 3, Warning},
		{"ready above desired", 4, 3, Healthy},
		{"desired zero with ready", 2, 0, Healthy},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := WorkloadHealth(tt.ready, tt.desired); got != tt.want {
				t.Errorf("WorkloadHealth(%d, %d) = %v, want %v", tt.ready, tt.desired, got, tt.want)
			}
		})
	}
}

// reporterOnly implements HealthReporter but NOT HealthReasoner — the shape a
// plugin has today, before it gains a reason string.
type reporterOnly struct{}

func (reporterOnly) RowHealth(_ *unstructured.Unstructured) Health { return Error }

// reporterAndReasoner implements both, the shape the issues queue requires: a
// row is only listed when RowHealth is non-Healthy, and its REASON cell comes
// from HealthReason, so the two must be carried by the same plugin.
type reporterAndReasoner struct {
	reporterOnly
}

func (reporterAndReasoner) HealthReason(_ *unstructured.Unstructured) string {
	return "CrashLoopBackOff"
}

// TestHealthReasonerTypeAssertion pins that HealthReasoner is an independent
// optional interface discovered by type assertion (never registered), so a
// plugin can report health without reporting a reason and callers must probe for
// each separately.
func TestHealthReasonerTypeAssertion(t *testing.T) {
	var reporter any = reporterOnly{}
	if _, ok := reporter.(HealthReporter); !ok {
		t.Error("reporterOnly should satisfy HealthReporter")
	}
	if _, ok := reporter.(HealthReasoner); ok {
		t.Error("reporterOnly should NOT satisfy HealthReasoner")
	}

	var both any = reporterAndReasoner{}
	r, ok := both.(HealthReasoner)
	if !ok {
		t.Fatal("reporterAndReasoner should satisfy HealthReasoner")
	}
	if got := r.HealthReason(nil); got != "CrashLoopBackOff" {
		t.Errorf("HealthReason = %q, want %q", got, "CrashLoopBackOff")
	}
}

func TestIsFailedPhase(t *testing.T) {
	tests := []struct {
		phase string
		want  bool
	}{
		{"Failed", true},
		{"CrashLoopBackOff", true},
		{"Error", true},
		{"ImagePullBackOff", true},
		{"ErrImagePull", true},
		{"CreateContainerError", true},
		{"CreateContainerConfigError", true},
		{"InvalidImageName", true},
		{"RunContainerError", true},
		{"OOMKilled", true},
		{"Terminating", true},
		{"Init:0/2", true},
		{"Signal:9", true},
		{"ExitCode:1", true},
		{"Running", false},
		{"Pending", false},
		{"Completed", false},
	}
	for _, tt := range tests {
		t.Run(tt.phase, func(t *testing.T) {
			if got := IsFailedPhase(tt.phase); got != tt.want {
				t.Errorf("IsFailedPhase(%q) = %v, want %v", tt.phase, got, tt.want)
			}
		})
	}
}

func TestIsPendingPhase(t *testing.T) {
	tests := []struct {
		phase string
		want  bool
	}{
		{"Pending", true},
		{"Waiting", true},
		{"ContainerCreating", true},
		{"NotReady", true},
		{"Running", false},
		{"CrashLoopBackOff", false},
		{"Completed", false},
	}
	for _, tt := range tests {
		t.Run(tt.phase, func(t *testing.T) {
			if got := IsPendingPhase(tt.phase); got != tt.want {
				t.Errorf("IsPendingPhase(%q) = %v, want %v", tt.phase, got, tt.want)
			}
		})
	}
}
