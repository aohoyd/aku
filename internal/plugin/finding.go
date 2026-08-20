package plugin

import (
	"crypto/sha256"
	"encoding/hex"
)

// Category is the stable *family* a detected problem belongs to, as opposed to
// Finding.Reason, which is the specific token the cluster happened to report on
// this poll.
//
// The distinction is load-bearing rather than cosmetic, because Category — never
// Reason — is what the issues queue hashes into a row's identity. A crashing
// container oscillates its reason across CrashLoopBackOff → Error → Failed as
// the kubelet restarts it, and an image-pull failure flaps across
// ImagePullBackOff / ErrImagePull / ImageInspectError; if identity keyed on the
// reason, the row would be destroyed and re-created every few seconds and any
// pane drilled into it would lose its anchor. Category absorbs the family so the
// row survives the flapping while REASON still shows the live token.
//
// Values are lower_snake_case and are part of the on-screen contract, not just
// an internal enum: the category is embedded verbatim in a grouped row's name,
// and that name is what re-resolves a drill-down on the next informer tick.
// Changing a value re-anchors the row.
//
// Only the categories reachable from a shipped detector are declared. Declaring
// the rest of the taxonomy up front was considered and rejected: an unreferenced
// constant reads as a detection that exists and does not fire, which is strictly
// worse than an absent one. Add each remaining category in the same change as
// the detector that emits it.
type Category string

const (
	// Container-level problems, all reported by the pods plugin's health path.

	// CategoryCrashLoop is a container the kubelet keeps restarting.
	CategoryCrashLoop Category = "crashloop"
	// CategoryImagePullFailed covers the whole pull family — ImagePullBackOff,
	// ErrImagePull, InvalidImageName, ImageInspectError — which flap between
	// themselves on retries and must therefore share one category.
	CategoryImagePullFailed Category = "image_pull_failed"
	// CategoryContainerWaiting is a container stuck before running for a reason
	// that is not a pull failure: ContainerCreating, CreateContainerConfigError,
	// Pending.
	CategoryContainerWaiting Category = "container_waiting"
	// CategoryReadinessFailed is a pod whose containers are up but not all
	// serving — the "NotReady"/"NotReady (x/y)" reasons, i.e. a readiness probe
	// that is failing.
	//
	// It is deliberately NOT CategoryContainerWaiting, even though both describe
	// a pod that is not working: a waiting container has not been BUILT (a
	// missing ConfigMap, an image still pulling), which is why the issues
	// queue's structural-root dedupe folds container_waiting into a
	// missing-reference row on the same subject. A ready shortfall is the
	// opposite state — every container was built and started — so folding it the
	// same way would attribute a failing probe to whatever reference happened to
	// dangle, and delete the probe row. Keeping it separate is the whole point
	// of the constant.
	CategoryReadinessFailed Category = "readiness_failed"
	// CategoryInitContainerFailed is a pod blocked in its init sequence (Init:*).
	CategoryInitContainerFailed Category = "init_container_failed"
	// CategoryOOMKilled is a container terminated by the kernel OOM killer.
	CategoryOOMKilled Category = "oom_killed"

	// Workload-level problems.

	// CategoryWorkloadDegraded is a Deployment/StatefulSet/DaemonSet short of its
	// desired replicas. It is the parent-side symptom of whatever is wrong with
	// the pods underneath, which is why the dedupe pass may suppress it in favour
	// of a child finding on the same subject.
	CategoryWorkloadDegraded Category = "workload_degraded"

	// Cross-object problems, reported by detectors rather than by a health path.

	// CategoryMissingConfigRef is a reference to an object that does not exist:
	// an imagePullSecret, ConfigMap, Secret, PVC or ServiceAccount named by a pod
	// spec with nothing behind it.
	CategoryMissingConfigRef Category = "missing_config_ref"
	// CategoryServiceNoEndpoints is a Service selecting no ready pods.
	CategoryServiceNoEndpoints Category = "service_no_endpoints"

	// Storage problems.

	// CategoryPVCPending is a PersistentVolumeClaim that has not bound.
	CategoryPVCPending Category = "pvc_pending"
	// CategoryPVCLost is a PersistentVolumeClaim whose volume disappeared.
	CategoryPVCLost Category = "pvc_lost"

	// Node problems.

	// CategoryNodeNotReady is a Node whose Ready condition is not True.
	CategoryNodeNotReady Category = "node_not_ready"

	// Fallback.

	// CategoryUnknown is a genuinely broken object whose reason maps to no
	// defined category. It exists because the reason vocabularies are open-ended
	// — computePodStatus hands through whatever string the kubelet put in a
	// container's state, so a reason nobody has seen yet is always possible — and
	// the honest answer must still produce a row. Returning "" instead would mean
	// "healthy" and would drop the object from the queue.
	//
	// The generated forms ("Init:Signal:9", "ExitCode:137") are NOT examples of
	// this: they are prefix-matched into their families precisely because their
	// numeric tail varies between restarts, which is the identity argument above
	// rather than a classification gap.
	CategoryUnknown Category = "unknown"
)

// Finding is one detected problem about one object: what is wrong, how bad it
// is, and enough *stable* information for the issues pipeline to fold it
// together with the same problem observed on the object's siblings.
//
// A Finding is always a problem — Healthy is not a finding; see Valid. Findings
// reach the queue from two sources that append rather than compete: one
// synthesised from HealthReporter/HealthReasoner/HealthCategorizer when a row is
// non-Healthy, plus every Finding the kind's Detector returns.
//
// Two of the fields carry hard invariance contracts (Message and Fingerprint).
// They are documented separately below because they are constrained for
// different reasons and violating either fails differently.
type Finding struct {
	// Severity is how bad the problem is. Only Warning and Error are meaningful;
	// a Finding whose Severity is Healthy is not reportable — see Valid.
	//
	// Severity is deliberately NOT an identity input: the dedupe passes promote a
	// surviving row to the maximum severity it absorbed, so it is mutated after
	// classification and would re-anchor the row every time the mix of absorbed
	// findings shifted.
	Severity Health

	// Category is the problem family, and the only classification that feeds the
	// row's identity hash. Leave it empty only when no defined Category fits; the
	// collector substitutes CategoryUnknown rather than dropping the finding.
	Category Category

	// Reason is the short machine-ish token rendered in the REASON column, under
	// the same rules as HealthReason: "CrashLoopBackOff", "MissingSecret",
	// "0/3 selected pods ready" — not a sentence, not punctuated.
	//
	// Reason is displayed but never hashed into identity, because it flaps within
	// a family; that is exactly what Category exists to absorb.
	Reason string

	// Message is the human sentence rendered in the MESSAGE column, e.g.
	// `imagePullSecret "regcred" not found`. It may be "": the health-synthesis
	// path leaves it empty because REASON already carries the whole signal there,
	// and MESSAGE exists for detector findings that must name the object that is
	// missing or misconfigured.
	//
	// Message MUST be replica-invariant — byte-identical for every replica
	// sharing the cause — for two independent reasons, and both bite:
	//
	//   - The fold renders ONE member's message on behalf of the entire group, so
	//     a message naming a specific pod is a false statement about the other
	//     N-1 members.
	//   - The conventional Fingerprint is `<Reason>|<hash(Message)>`, so a
	//     per-pod message silently becomes a per-pod fingerprint, and the fold
	//     stops folding.
	//
	// Naming a container is fine (every replica runs the same containers). Naming
	// the pod, its node, an IP, a UID, a timestamp or a restart count is not.
	Message string

	// Fingerprint discriminates two findings that share a Category on the same
	// subject, so a workload missing both a ConfigMap and a Secret produces two
	// rows instead of silently dropping one. "" means "fold by category alone",
	// which is what the health-synthesis path and any single-cause detector want.
	//
	// Fingerprint MUST be byte-identical across replicas sharing the cause. This
	// is not the display concern Message has but an identity one: the row ID
	// hashes (subject, category, fingerprint), so a fingerprint that varies per
	// pod turns N replicas of one problem into N rows — precisely the fan-out the
	// fold exists to collapse. The conventional construction
	// `<Reason>|<hash(Message)>` inherits Message's invariance rule above, so
	// getting Message right is usually enough to get this right too.
	Fingerprint string
}

// Valid reports whether f is a reportable problem, i.e. whether its Severity is
// Warning or Error.
//
// Healthy is not a finding. The issues queue lists only broken things, so a
// Healthy finding would render as a row asserting that nothing is wrong, and it
// would still consume an identity and a COUNT slot in whatever group it folded
// into — inflating the fan-out of a real problem with members that do not have
// it.
//
// Collectors MUST drop findings that fail this check rather than trusting
// detectors never to emit one. Healthy is the zero value of Health, so a
// detector that computes severity in a switch over cluster state emits a Healthy
// finding from any branch it forgot, and "forgot a case" is indistinguishable
// from "deliberately healthy" at the call site.
//
// Valid deliberately does NOT require a non-empty Category. An empty Category is
// a recoverable omission — the collector substitutes CategoryUnknown — whereas
// rejecting the finding would lose a real problem over a classification gap.
func (f Finding) Valid() bool {
	return f.Severity == Warning || f.Severity == Error
}

// FingerprintOf builds the conventional <Reason>|<hash(message)> Fingerprint.
// It discriminates two findings that share a subject and category — a workload
// missing both a ConfigMap and a Secret is two rows, not one with the other
// silently dropped — and it is replica-invariant exactly because the message is.
//
// Both arguments must therefore be free of anything that moves while the cause
// does not: a pod name, a replica count, a timestamp. A detector whose REASON
// carries a live count (the services no-endpoints check does) must pass a stable
// family token here instead of the displayed reason, or the row re-anchors every
// time the count changes.
//
// It lives beside Finding rather than with any one detector because the contract
// it implements is documented on Fingerprint above; it is the only construction of
// a Finding.Fingerprint in the tree, so every detector spells the shape the same
// way.
func FingerprintOf(reason, message string) string {
	sum := sha256.Sum256([]byte(message))
	return reason + "|" + hex.EncodeToString(sum[:8])
}
