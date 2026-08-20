package pods

import (
	"fmt"
	"strings"

	"github.com/aohoyd/aku/internal/plugin"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Aggregators discover all three parts of the health triple by type assertion,
// so the compiler has to keep them in step with the interfaces.
var (
	_ plugin.HealthReporter    = (*Plugin)(nil)
	_ plugin.HealthReasoner    = (*Plugin)(nil)
	_ plugin.HealthCategorizer = (*Plugin)(nil)
)

// renderStatus returns the phase string colored for display.
// When the phase is "Running" and notFullyReady is true, it uses
// the failed (red) color instead of the running (green) color.
func renderStatus(phase string, notFullyReady bool) string {
	if phase == "Running" && notFullyReady {
		return plugin.StyledFg(phase, plugin.FgFailed)
	}
	return plugin.RenderStatus(phase)
}

// RowHealth classifies the pod's overall state for whole-row tinting:
// transitional/coming-up phases are Warning (yellow), broken phases — and a
// Running pod whose containers are not all ready — are Error (red), and
// finished or fully-ready pods are Healthy (no tint).
func (p *Plugin) RowHealth(obj *unstructured.Unstructured) plugin.Health {
	phase := extractPodPhase(obj)
	switch {
	case phase == "Succeeded" || phase == "Completed":
		return plugin.Healthy
	case plugin.IsFailedPhase(phase):
		return plugin.Error
	case plugin.IsPendingPhase(phase):
		return plugin.Warning
	case phase == "Running":
		ready, total := readyCount(obj)
		if total > 0 && ready < total {
			return plugin.Error
		}
		return plugin.Healthy
	default:
		return plugin.Healthy
	}
}

// HealthReason implements plugin.HealthReasoner, naming what made the pod
// unhealthy. computePodStatus already produces kubectl's diagnostic phase
// strings — "CrashLoopBackOff", "Init:Error", "ExitCode:137" — so the REASON
// column gets real text for free.
//
// It gates on RowHealth instead of re-deciding which phases count as broken, so
// the two cannot disagree: every phase computePodStatus learns to emit is
// reported with a reason automatically, and nothing RowHealth calls Healthy can
// leak one.
func (p *Plugin) HealthReason(obj *unstructured.Unstructured) string {
	if p.RowHealth(obj) == plugin.Healthy {
		return ""
	}
	phase := extractPodPhase(obj)
	// Reaching here with phase "Running" means RowHealth found a ready
	// shortfall — the only way a Running pod is unhealthy. "Running" alone would
	// say nothing in a REASON column, so report the shortfall itself.
	if phase == "Running" {
		ready, total := readyCount(obj)
		return fmt.Sprintf("NotReady (%d/%d)", ready, total)
	}
	return phase
}

// HealthCategory implements plugin.HealthCategorizer, folding the pod's live
// reason into the stable family the issues queue hashes into a row identity.
//
// It classifies HealthReason's *output* rather than re-deriving anything, which
// is the strongest available form of "the two cannot disagree": the reason
// string is literally the input, so a pod is categorized exactly when it has a
// reason, and that is exactly when RowHealth is non-Healthy.
//
// The ONE thing the reason string cannot answer on its own is which family a
// CrashLoopBackOff belongs to, and that gap re-anchors rows. A container the
// kernel keeps OOM-killing alternates between two reasons as the kubelet
// restarts it: "OOMKilled" the instant it dies (computePodStatus copies a
// terminated container's reason into the phase) and "CrashLoopBackOff" while it
// waits out the back-off. Classified from the string alone those are two
// categories, so the row name flips `pod.ns.api.oom_killed` ↔
// `pod.ns.api.crashloop` mid-incident and the drill-down loses its anchor —
// byte for byte the defect the crash family's own fold exists to prevent. So
// the back-off spelling consults the container's lastState, which is where the
// kubelet keeps the death that caused the back-off, and answers with the family
// that death belongs to. This is a CLASSIFICATION-layer refinement only:
// RowHealth, HealthReason, computePodStatus and the pods STATUS column never
// see it.
func (p *Plugin) HealthCategory(obj *unstructured.Unstructured) plugin.Category {
	reason := p.HealthReason(obj)
	if reason == "" {
		return ""
	}
	if reason == reasonCrashLoopBackOff && lastTerminatedReason(obj) == reasonOOMKilled {
		return plugin.CategoryOOMKilled
	}
	return podCategory(reason)
}

// The two reasons the OOM fold above turns on, spelled once. An init
// container's "Init:CrashLoopBackOff" is deliberately NOT included: it is
// already absorbed whole by CategoryInitContainerFailed, which does not flap
// with the app containers' families.
const (
	reasonCrashLoopBackOff = "CrashLoopBackOff"
	reasonOOMKilled        = "OOMKilled"
)

// lastTerminatedReason returns lastState.terminated.reason for the container
// whose live state computePodStatus reported the pod's phase from, or "" when
// there is no such container or it has no previous termination.
//
// Picking the SAME container computePodStatus did is the whole requirement, so
// this mirrors that loop rather than inventing a rule: it walks
// status.containerStatuses in reverse and overwrites on every status that would
// have set the phase (a waiting state with a reason, or any terminated state),
// so the lowest-indexed such container wins — exactly the container whose reason
// became the pod's. A second, "obvious" rule (first container with a lastState,
// say) would answer for a different container than the reason came from, and the
// pair would disagree on the pods that have more than one.
//
// The statuses are read NoCopy: this runs per crashlooping pod per scan, and
// NestedSlice would deep-copy every container status to read one string off one
// of them. Nothing here writes to the result.
func lastTerminatedReason(obj *unstructured.Unstructured) string {
	statuses, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "status", "containerStatuses")
	if !found {
		return ""
	}
	entries, ok := statuses.([]any)
	if !ok {
		return ""
	}
	last := ""
	for i := len(entries) - 1; i >= 0; i-- {
		cs, ok := entries[i].(map[string]any)
		if !ok {
			continue
		}
		waiting, _, _ := unstructured.NestedString(cs, "state", "waiting", "reason")
		_, terminated, _ := unstructured.NestedFieldNoCopy(cs, "state", "terminated")
		if waiting == "" && !terminated {
			continue
		}
		reason, _, _ := unstructured.NestedString(cs, "lastState", "terminated", "reason")
		last = reason
	}
	return last
}

// podCategory maps one computePodStatus reason to its family.
//
// The vocabulary is open-ended by construction — the reason is whatever the
// kubelet put in a container's waiting/terminated state, plus the generated
// forms "Init:Signal:9", "Init:ExitCode:1", "Init:0/2", "Signal:9" and
// "ExitCode:137" — so this is deliberately NOT an exhaustive table. It names the
// families worth folding on and answers CategoryUnknown for everything else,
// which still produces a row: "" would mean healthy and would drop a genuinely
// broken pod out of the queue.
//
// Prefix matches come first and carry the generated forms, whose numeric tails
// move between restarts. Every case below is chosen for ONE property: the whole
// set of reasons a single incident can present as must answer the same category,
// because the issues row's name embeds it and a flip re-anchors the drill-down.
func podCategory(reason string) plugin.Category {
	switch {
	// Any Init: form at all. Prefix-matched because the suffix carries the
	// specific init failure, which flaps (Init:Error → Init:CrashLoopBackOff)
	// while the pod stays stuck in the same place for the same reason.
	case strings.HasPrefix(reason, "Init:"):
		return plugin.CategoryInitContainerFailed
	// Covers both the bare "NotReady" computePodStatus writes and the
	// "NotReady (2/3)" shortfall HealthReason appends counts to; the counts
	// change as containers come and go, so the prefix is what is stable.
	//
	// Its OWN family, not container_waiting. Both spellings are produced only
	// for a pod whose containers are up — a ready shortfall on a Running pod,
	// or a Completed-plus-Running pod with no Ready condition — so a missing
	// ConfigMap/Secret/imagePullSecret structurally cannot be the cause: the
	// container was already built. Sharing container_waiting handed the
	// readiness row to the issues queue's structural-root fold, which deleted
	// it and relabelled the incident as the dangling reference. That is
	// misattribution, and worse than the duplication the fold exists to remove.
	case strings.HasPrefix(reason, "NotReady"):
		return plugin.CategoryReadinessFailed
	// The unlabelled terminations: the kubelet reported no reason, so
	// computePodStatus fell back to the raw signal or exit code. Same family as
	// the labelled "Error" below — it is the same container dying, just without a
	// word for it — and the number varies between restarts, so prefix-matching is
	// what keeps the row name still.
	case strings.HasPrefix(reason, "Signal:"), strings.HasPrefix(reason, "ExitCode:"):
		return plugin.CategoryCrashLoop
	}

	switch reason {
	// The crash family. All five spellings — the waiting "CrashLoopBackOff", the
	// terminated "Error", the pod-level "Failed", and the two generated forms
	// above — are ONE incident seen at different instants, and the kubelet
	// oscillates between them while the container restarts. They must share a
	// category or the row's identity (whose name embeds it) dies mid-incident,
	// which is the exact failure Category exists to prevent.
	//
	// This is a deliberate reversal of an earlier reading that "one nonzero exit
	// is not yet a restart loop": true as a severity judgement, but category is
	// not one — it is the family key that must not move while the reason flaps.
	// A terminated pod that is not a pull failure, an OOM kill or a scheduling
	// problem has the crash as its closest runtime family.
	case reasonCrashLoopBackOff, "Error", "Failed":
		return plugin.CategoryCrashLoop
	// The whole pull family shares one category because the kubelet flaps
	// between these on every retry. ImageInspectError is listed for
	// completeness though it is currently unreachable here: plugin
	// IsFailedPhase does not classify it, so RowHealth calls such a pod
	// Healthy and no reason is ever produced for it.
	case "ImagePullBackOff", "ErrImagePull", "InvalidImageName", "ImageInspectError":
		return plugin.CategoryImagePullFailed
	// Its own family, and disjoint from the crash case above by exact match
	// rather than by ordering: computePodStatus copies a terminated container's
	// reason straight into the phase, so an OOM kill arrives here as the literal
	// "OOMKilled" and never as "Error". The OTHER half of the same incident —
	// the same container waiting out its back-off, which reports
	// "CrashLoopBackOff" like any other crash — cannot be told apart from this
	// string and is folded one layer up, in HealthCategory, by reading the
	// container's lastState. (That is also what radar does, via its separate
	// LastTerminatedReason field.)
	case reasonOOMKilled:
		return plugin.CategoryOOMKilled
	case "CreateContainerConfigError", "CreateContainerError", "RunContainerError",
		"ContainerCreating", "Pending":
		return plugin.CategoryContainerWaiting
	default:
		// Notably includes "Terminating": a pod on its way out is not waiting to
		// start and is not looping, so borrowing either family would misreport it
		// and there is no terminating family to put it in. (Terminating pods are
		// filtered out of the issues queue upstream anyway.)
		return plugin.CategoryUnknown
	}
}

// readyCount returns (ready, total) container counts from the pod object.
func readyCount(obj *unstructured.Unstructured) (int, int) {
	containers, _, _ := unstructured.NestedSlice(obj.Object, "spec", "containers")
	total := len(containers)

	containerStatuses, found, _ := unstructured.NestedSlice(obj.Object, "status", "containerStatuses")
	if !found {
		return 0, total
	}

	ready := 0
	for _, cs := range containerStatuses {
		csMap, ok := cs.(map[string]any)
		if !ok {
			continue
		}
		isReady, _, _ := unstructured.NestedBool(csMap, "ready")
		if isReady {
			ready++
		}
	}
	return ready, total
}
