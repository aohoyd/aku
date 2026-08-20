package issues

import "github.com/aohoyd/aku/internal/plugin"

// The dedupe stage: two passes that collapse rows describing ONE incident from
// two angles into the single row that explains it.
//
// Both passes are pure functions over []grouped — no store, no clock, no
// registry — and both are keyed on the SUBJECT, i.e. on exactly the string the
// row's identity hashes over (see rowSubjectKey). Neither pass mutates its
// input: they return a fresh slice and, where a row changes, a modified COPY of
// it. That is a deliberate departure from radar's equivalent, which compacts in
// place with `in[:0]` while its doc comment claims the input survives; here the
// two passes are chained, and a caller comparing "before" against "after" would
// otherwise be comparing the after-image with itself.
//
// Neither pass touches a row's id or name. Severity is deliberately not an
// identity input (see group's doc comment), which is precisely what lets the
// second pass promote a surviving row without re-anchoring a pane drilled into
// it.

// parentRollupCategories are the workload-level rollups: a parent restating, in
// aggregate, that something is wrong with the children underneath it. They carry
// no information a child symptom does not, which is why a child at sufficient
// severity replaces them.
//
// rollout_stalled and job_failed are unreachable in phases A+B — no shipped
// detector emits them — and are spelled as literals because internal/plugin
// declares a Category constant only in the change that ships its detector (an
// unreferenced constant reads as a detection that exists and never fires). The
// set is stated whole anyway: the moment Phase C adds those detectors their
// rollups would otherwise duplicate every child symptom underneath them, and
// that failure is invisible in review — it looks like an omission in a file
// nobody re-opens. Replace the literals with the constants when they land.
var parentRollupCategories = map[plugin.Category]bool{
	plugin.CategoryWorkloadDegraded:    true,
	plugin.Category("rollout_stalled"): true,
	plugin.Category("job_failed"):      true,
}

// childCategories are the pod-level problems that can EXPLAIN a parent rollup:
// if a Deployment is short of replicas and its pods are crashlooping, the
// crashloop is why. Each of these is detected on a pod and attributed (via the
// owner collapse in collect) to the same subject as the rollup, which is what
// makes the subject-keyed comparison below meaningful.
//
// missing_config_ref belongs here even though it is also the structural ROOT of
// the second pass, and the two roles do not conflict: a dangling reference is
// what is wrong with the pods, so it is the cause a degraded workload should
// show instead of its own replica arithmetic. Today the queue rarely sees the
// combination — the reference cases we detect sit on workloads at full replicas,
// which produce no rollup at all — but "degraded AND holding a dangling
// reference" is an entirely ordinary state and the duplicate would show up the
// first time a user hits it.
//
// pvc_pending is a child here while being a deliberate NON-fold in the second
// pass, which is not an inconsistency: an unbound volume genuinely explains why
// a workload has no running replicas (pass 1), yet a missing ConfigMap does not
// explain an unbound volume (pass 2). The two passes ask different questions.
//
// readiness_failed is a child too: a Deployment short of READY replicas and a
// pod whose probe is failing are the same shortfall counted twice, and the probe
// is the half that says why. It is the one child that is deliberately NOT a
// symptom in the second pass — see symptomCategories.
//
// high_restart is spelled as a literal for the same reason rollout_stalled and
// job_failed are above: no shipped detector emits it, so internal/plugin declares
// no constant for it yet. Stating it here anyway costs nothing and means the
// restart detector cannot land without its rollup suppression already in place —
// swap it for the constant in the change that ships that detector.
//
// More of the categories this set should eventually hold have no detector, and
// therefore no plugin.Category constant, yet: liveness_probe_failed,
// unschedulable, quota_exceeded, admission_webhook_blocking,
// pod_security_violation, rbac_forbidden and volume_mount_failed. Each arrives
// with its detector, and adding it to this set is part of shipping it.
var childCategories = map[plugin.Category]bool{
	plugin.CategoryCrashLoop:           true,
	plugin.CategoryImagePullFailed:     true,
	plugin.CategoryContainerWaiting:    true,
	plugin.CategoryReadinessFailed:     true,
	plugin.CategoryInitContainerFailed: true,
	plugin.CategoryOOMKilled:           true,
	plugin.Category("high_restart"):    true,
	plugin.CategoryMissingConfigRef:    true,
	plugin.CategoryPVCPending:          true,
}

// parentRollupOverChild drops a workload-level rollup when a child symptom on
// the same subject already explains it at no lower severity. It is the pass that
// fixes the duplicate the issues queue ships with today: one crashlooping pod
// currently renders BOTH as a Pod row and as its DaemonSet's "0/1 ready" row,
// which is one incident printed twice.
//
// # The severity gate is the load-bearing half
//
// Suppression requires the child to be at least as severe as the parent. Without
// that, a Deployment reported Error would vanish behind a Warning child and the
// queue's worst row would silently become a Warning — the incident downgraded,
// not deduplicated. Equality still suppresses (both Error is the common case);
// the gate exists to prevent a downgrade, not to demand the child be strictly
// worse.
//
// A subject with no child symptom at all falls out of the gate for free: the
// zero value of Health is Healthy, which is below every severity a Finding may
// carry (Finding.Valid admits only Warning and Error), so the comparison is
// false and the rollup survives.
func parentRollupOverChild(rows []grouped) []grouped {
	// Worst child symptom per subject. Built in a first pass because a child may
	// appear after its parent in the slice — group orders by row name, and the
	// category is the row name's last segment.
	childMax := map[string]plugin.Health{}
	for _, r := range rows {
		if !childCategories[r.category] {
			continue
		}
		if key := rowSubjectKey(r); r.severity > childMax[key] {
			childMax[key] = r.severity
		}
	}

	out := make([]grouped, 0, len(rows))
	for _, r := range rows {
		if parentRollupCategories[r.category] && childMax[rowSubjectKey(r)] >= r.severity {
			continue
		}
		out = append(out, r)
	}
	return out
}

// structuralRootCategories are the causes that explain a symptom rather than
// being one: something the pod references does not exist, so the kubelet cannot
// build the container. Fixing the root clears the symptom; fixing the symptom is
// not even a thing you can do.
var structuralRootCategories = map[plugin.Category]bool{
	plugin.CategoryMissingConfigRef: true,
}

// symptomCategories are the categories a structural root absorbs: the ways a
// container that cannot be built presents. Both entries are the same kubelet
// state seen on different containers — CreateContainerConfigError on an app
// container is container_waiting, the identical failure on an init container
// arrives as Init:CreateContainerConfigError and the pods plugin categorises it
// by that Init: prefix — so folding one and not the other would split one
// incident across two rows purely by which container happened to start first.
//
// The exclusions below are decisions, not gaps:
//
//   - image_pull_failed is NOT folded under a missing imagePullSecret. A missing
//     pull secret does not surface as ImagePullBackOff — the kubelet reports
//     CreateContainerConfigError for the secret itself — so an ImagePullBackOff
//     standing next to a missing-ref row is more often an independent failure
//     (wrong tag, unreachable registry, rate limit). Folding it would hide a
//     second, real problem behind a row that does not explain it.
//
//   - pvc_pending is NOT folded. An unbound PVC blocks SCHEDULING, while a
//     missing ConfigMap blocks container creation; they stop the pod at
//     different stages and fixing the reference does not clear the volume. Two
//     incidents, two rows.
//
//   - readiness_failed is NOT folded, and it is the exclusion this set exists to
//     make possible. A ready shortfall is reported only for a pod whose
//     containers are RUNNING, so a missing reference cannot have caused it — the
//     container was already built. While the two shared one category, a workload
//     that both named a deleted regcred (Warning) and failed its readiness probe
//     (Error) lost the probe row entirely and had the reference row promoted to
//     Error in its place, showing "MissingImagePullSecret" for a probe failure.
var symptomCategories = map[plugin.Category]bool{
	plugin.CategoryContainerWaiting:    true,
	plugin.CategoryInitContainerFailed: true,
}

// structuralRootOverSymptom folds a symptom row into the structural cause that
// explains it, on the same subject, and promotes the surviving root to the
// maximum severity it absorbed.
//
// The promotion is not decoration: without it, folding an Error
// CreateContainerConfigError into a Warning missing-ref row would take the
// incident OFF the top of a queue sorted by severity, which is the same silent
// downgrade the first pass's severity gate exists to prevent. Here it is fixed
// by raising the survivor rather than by declining to fold, because unlike the
// parent/child case the root genuinely is the better row to show — it names the
// object to create.
//
// When a subject carries several roots (a workload missing both a ConfigMap and
// a Secret is two rows, discriminated by fingerprint) every one of them is
// promoted. Nothing in the data says which root the waiting container is stuck
// on — quite possibly both — so attributing the absorbed severity to one of them
// would be a guess.
func structuralRootOverSymptom(rows []grouped) []grouped {
	// A symptom is only folded when a root is present to fold it INTO, so the
	// roots have to be known before any symptom is judged.
	hasRoot := map[string]bool{}
	for _, r := range rows {
		if structuralRootCategories[r.category] {
			hasRoot[rowSubjectKey(r)] = true
		}
	}
	absorbed := map[string]plugin.Health{}
	for _, r := range rows {
		key := rowSubjectKey(r)
		if symptomCategories[r.category] && hasRoot[key] && r.severity > absorbed[key] {
			absorbed[key] = r.severity
		}
	}

	out := make([]grouped, 0, len(rows))
	for _, r := range rows {
		key := rowSubjectKey(r)
		if symptomCategories[r.category] && hasRoot[key] {
			continue
		}
		// r is a copy of the input element, so this writes to the output row
		// only; the caller's slice keeps its severities.
		if structuralRootCategories[r.category] && absorbed[key] > r.severity {
			r.severity = absorbed[key]
		}
		out = append(out, r)
	}
	return out
}

// dedupe runs both passes in the ONE order that composes. It is the last stage of
// the pipeline — collect → group → dedupe → row-build; there is no sort stage,
// since ui.ResourceList.SetObjects re-sorts every row set it is given.
//
// parentRollupOverChild runs FIRST. It READS child rows as evidence and leaves
// them in place, whereas structuralRootOverSymptom REMOVES them: reversed, a
// degraded Deployment whose pods are stuck on a missing ConfigMap loses its
// container_waiting row to the structural fold before the rollup is judged, and
// if the surviving root is not itself a child category the rollup comes back as
// exactly the duplicate row this stage exists to remove.
//
// As the sets currently stand the two orders happen to agree, because every
// symptom category is also a child category and so is the structural root — so
// the promotion hands the absorbed severity to a row the first pass still counts.
// That is a property of the membership, not of the passes, and it stops holding
// the moment a structural root is added to only one of the two sets, which is
// the state every new root category starts in. Both facts are pinned by tests
// (TestDedupeOrderCommutesWithTheCurrentSets and
// TestDedupeOrderIsParentRollupFirst) so neither can rot silently.
//
// Either way round, the canonical incident leaves one row: the missing
// reference, promoted to the severity of everything folded under it.
func dedupe(rows []grouped) []grouped {
	return structuralRootOverSymptom(parentRollupOverChild(rows))
}

// rowSubjectKey is the dedupe key for both passes: the same subjectKey the row's
// identity hashes over, never the subject's Kind or its display name. It has to
// be the identical comparison — a second, subtly different one is how a row ends
// up matching against itself, or how two same-named subjects of different kinds
// silently suppress each other.
func rowSubjectKey(g grouped) string {
	return subjectKey(g.subjectGVR, g.subject.GetNamespace(), g.subject.GetName())
}
