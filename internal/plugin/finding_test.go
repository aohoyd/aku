package plugin

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// detectorOnly implements Detector and neither health interface — the shape of a
// plugin whose problems are purely cross-object (services: "no ready endpoints"
// cannot be answered from the Service alone, so there is nothing for RowHealth
// to report).
type detectorOnly struct{}

func (detectorOnly) Detect(_ Cluster, _ *unstructured.Unstructured) []Finding {
	return []Finding{{
		Severity: Warning,
		Category: CategoryServiceNoEndpoints,
		Reason:   "NoReadyEndpoints",
		Message:  "no ready endpoints",
	}}
}

// categorizerOnly implements HealthCategory alone. A real plugin must pair it
// with HealthReporter/HealthReasoner, but the assertion here is that the
// interface is independent and discovered on its own.
type categorizerOnly struct{}

func (categorizerOnly) HealthCategory(_ *unstructured.Unstructured) Category {
	return CategoryCrashLoop
}

// healthAndDetector implements the full triple plus Detector: the shape a pod
// plugin takes once it can report both a health finding and dangling-reference
// findings about the same object. The append-not-replace rule presupposes that
// one type can carry both contracts at once, so pin that it compiles.
type healthAndDetector struct {
	detectorOnly
	categorizerOnly
}

func (healthAndDetector) RowHealth(_ *unstructured.Unstructured) Health { return Error }
func (healthAndDetector) HealthReason(_ *unstructured.Unstructured) string {
	return "CrashLoopBackOff"
}

// TestDetectorTypeAssertion pins that Detector is an optional interface found by
// type assertion (never registered), independent of the health interfaces.
func TestDetectorTypeAssertion(t *testing.T) {
	var d any = detectorOnly{}
	det, ok := d.(Detector)
	if !ok {
		t.Fatal("detectorOnly should satisfy Detector")
	}
	if _, ok := d.(HealthReporter); ok {
		t.Error("detectorOnly should NOT satisfy HealthReporter")
	}
	if _, ok := d.(HealthCategorizer); ok {
		t.Error("detectorOnly should NOT satisfy HealthCategorizer")
	}

	got := det.Detect(nil, nil)
	if len(got) != 1 {
		t.Fatalf("Detect returned %d findings, want 1", len(got))
	}
	if got[0].Category != CategoryServiceNoEndpoints {
		t.Errorf("Category = %q, want %q", got[0].Category, CategoryServiceNoEndpoints)
	}
}

// TestHealthCategorizerTypeAssertion pins the same for HealthCategorizer: a
// plugin may report health without classifying it, so callers must probe for
// each half separately.
func TestHealthCategorizerTypeAssertion(t *testing.T) {
	var c any = categorizerOnly{}
	hc, ok := c.(HealthCategorizer)
	if !ok {
		t.Fatal("categorizerOnly should satisfy HealthCategorizer")
	}
	if _, ok := c.(Detector); ok {
		t.Error("categorizerOnly should NOT satisfy Detector")
	}
	if got := hc.HealthCategory(nil); got != CategoryCrashLoop {
		t.Errorf("HealthCategory = %q, want %q", got, CategoryCrashLoop)
	}

	// reporterOnly (health_test.go) reports health but classifies nothing.
	var reporter any = reporterOnly{}
	if _, ok := reporter.(HealthCategorizer); ok {
		t.Error("reporterOnly should NOT satisfy HealthCategorizer")
	}
}

// TestOneTypeCarriesBothContracts pins that the health triple and Detector
// coexist on a single plugin. Detect APPENDS to RowHealth rather than replacing
// it, so a crashlooping pod that also names a missing Secret must be able to
// contribute both — a contract that is unimplementable if the interfaces are
// mutually exclusive.
func TestOneTypeCarriesBothContracts(t *testing.T) {
	var p any = healthAndDetector{}
	for _, tc := range []struct {
		name string
		ok   bool
	}{
		{"HealthReporter", func() bool { _, ok := p.(HealthReporter); return ok }()},
		{"HealthReasoner", func() bool { _, ok := p.(HealthReasoner); return ok }()},
		{"HealthCategorizer", func() bool { _, ok := p.(HealthCategorizer); return ok }()},
		{"Detector", func() bool { _, ok := p.(Detector); return ok }()},
	} {
		if !tc.ok {
			t.Errorf("healthAndDetector should satisfy %s", tc.name)
		}
	}
}

// TestFindingValid pins the rejection rule: Healthy is not a finding. Collectors
// drop anything Valid rejects rather than trusting detectors, because Healthy is
// the zero value of Health and so a forgotten switch branch produces one.
func TestFindingValid(t *testing.T) {
	tests := []struct {
		name string
		f    Finding
		want bool
	}{
		{"healthy severity rejected", Finding{Severity: Healthy, Category: CategoryCrashLoop, Reason: "CrashLoopBackOff"}, false},
		{"zero value rejected", Finding{}, false},
		{"warning accepted", Finding{Severity: Warning, Category: CategoryMissingConfigRef, Reason: "MissingSecret"}, true},
		{"error accepted", Finding{Severity: Error, Category: CategoryCrashLoop, Reason: "CrashLoopBackOff"}, true},
		// Category is deliberately not part of the check: an unclassified finding
		// is recoverable (the collector substitutes CategoryUnknown), whereas
		// dropping it would lose a real problem over a classification gap.
		{"empty category still valid", Finding{Severity: Error}, true},
		{"empty message still valid", Finding{Severity: Warning, Category: CategoryWorkloadDegraded, Reason: "1/3 ready"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.f.Valid(); got != tt.want {
				t.Errorf("Finding.Valid() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestCategoryValues pins the wire strings. Category is embedded verbatim in an
// issues row name, and the row name is the entire drill-down contract, so a typo
// here silently re-anchors a pane rather than failing to compile.
func TestCategoryValues(t *testing.T) {
	tests := []struct {
		got  Category
		want string
	}{
		{CategoryCrashLoop, "crashloop"},
		{CategoryImagePullFailed, "image_pull_failed"},
		{CategoryContainerWaiting, "container_waiting"},
		{CategoryReadinessFailed, "readiness_failed"},
		{CategoryInitContainerFailed, "init_container_failed"},
		{CategoryOOMKilled, "oom_killed"},
		{CategoryWorkloadDegraded, "workload_degraded"},
		{CategoryMissingConfigRef, "missing_config_ref"},
		{CategoryServiceNoEndpoints, "service_no_endpoints"},
		{CategoryPVCPending, "pvc_pending"},
		{CategoryPVCLost, "pvc_lost"},
		{CategoryNodeNotReady, "node_not_ready"},
		{CategoryUnknown, "unknown"},
	}
	seen := make(map[Category]bool, len(tests))
	for _, tt := range tests {
		if string(tt.got) != tt.want {
			t.Errorf("Category = %q, want %q", tt.got, tt.want)
		}
		if seen[tt.got] {
			t.Errorf("duplicate Category value %q", tt.got)
		}
		seen[tt.got] = true
	}
}
