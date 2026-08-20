package issues

import (
	"reflect"
	"slices"
	"testing"

	"github.com/aohoyd/aku/internal/plugin"
)

// Findings the dedupe fixtures are built from. They are declared per-severity
// rather than reused from group_test.go's set because severity is the whole
// subject of half these tests.
var (
	degradedWarn = plugin.Finding{Severity: plugin.Warning, Category: plugin.CategoryWorkloadDegraded, Reason: "0/1 ready"}
	degradedErr  = plugin.Finding{Severity: plugin.Error, Category: plugin.CategoryWorkloadDegraded, Reason: "0/3 ready"}
	crashErr     = plugin.Finding{Severity: plugin.Error, Category: plugin.CategoryCrashLoop, Reason: "CrashLoopBackOff"}
	crashWarn    = plugin.Finding{Severity: plugin.Warning, Category: plugin.CategoryCrashLoop, Reason: "CrashLoopBackOff"}
	waitingErr   = plugin.Finding{Severity: plugin.Error, Category: plugin.CategoryContainerWaiting, Reason: "CreateContainerConfigError"}
	waitingWarn  = plugin.Finding{Severity: plugin.Warning, Category: plugin.CategoryContainerWaiting, Reason: "ContainerCreating"}
	pullErr      = plugin.Finding{Severity: plugin.Error, Category: plugin.CategoryImagePullFailed, Reason: "ImagePullBackOff"}
	pvcWarn      = plugin.Finding{Severity: plugin.Warning, Category: plugin.CategoryPVCPending, Reason: "Pending"}
	missingRefW  = plugin.Finding{Severity: plugin.Warning, Category: plugin.CategoryMissingConfigRef, Reason: "MissingConfigMap", Message: `configMap "app-config" not found`}
)

// categoriesOf is what almost every assertion here compares: dedupe is defined
// entirely in terms of which categories survive on a subject.
func categoriesOf(rows []grouped) []plugin.Category {
	out := make([]plugin.Category, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.category)
	}
	return out
}

func wantCategories(t *testing.T, rows []grouped, want ...plugin.Category) {
	t.Helper()
	got := categoriesOf(rows)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("surviving categories = %v, want %v (rows %v)", got, want, rowNames(rows))
	}
}

func rowFor(t *testing.T, rows []grouped, category plugin.Category) grouped {
	t.Helper()
	for _, r := range rows {
		if r.category == category {
			return r
		}
	}
	t.Fatalf("no %q row among %v", category, categoriesOf(rows))
	return grouped{}
}

// assertUntouched pins the no-mutation contract shared by both passes. radar's
// equivalent compacts in place with in[:0] while its doc comment claims the input
// survives; ours must not inherit that trap, because task 9 hands the same slice
// to two passes in sequence and a test comparing "before" would read the
// after-image.
func assertUntouched(t *testing.T, in, snapshot []grouped) {
	t.Helper()
	if !reflect.DeepEqual(in, snapshot) {
		t.Errorf("pass mutated its input:\n got %+v\nwant %+v", in, snapshot)
	}
}

// ---------------------------------------------------------------------------
// parentRollupOverChild
// ---------------------------------------------------------------------------

// The screenshot bug, exactly: one crashlooping pod renders as its own row AND
// as its DaemonSet's "0/1 ready" row. They are one incident and the queue must
// show one row — the child, which says what is actually wrong.
func TestParentRollupSuppressedByCrashloopingChild(t *testing.T) {
	ds := degradedDaemonSet("default", "fluentd")
	pod := crashingPod("default", "fluentd-abcde")
	rows := group([]collected{
		selfItem(degradedWarn, testDaemonSetsGVR, "DaemonSet", ds),
		ownedItem(crashErr, testPodsGVR, pod, testDaemonSetsGVR, "DaemonSet", ds),
	})
	if len(rows) != 2 {
		t.Fatalf("fixture: group() = %d rows, want the 2 the screenshot shows: %v", len(rows), rowNames(rows))
	}

	got := parentRollupOverChild(rows)
	if len(got) != 1 {
		t.Fatalf("parentRollupOverChild() left %d rows, want 1: %v", len(got), rowNames(got))
	}
	wantCategories(t, got, plugin.CategoryCrashLoop)
}

// The load-bearing half. A Deployment reported Error while the only child
// symptom is a Warning is NOT one incident the child explains: suppressing the
// parent would silently downgrade the queue's worst row to a Warning, and the
// user would never see the Error at all.
func TestParentRollupSurvivesLowerSeverityChild(t *testing.T) {
	dep := degradedDeployment("default", "api")
	pod := crashingPod("default", "api-7d9-aaaaa")
	rows := group([]collected{
		selfItem(degradedErr, testDeploymentsGVR, "Deployment", dep),
		ownedItem(crashWarn, testPodsGVR, pod, testDeploymentsGVR, "Deployment", dep),
	})

	got := parentRollupOverChild(rows)
	wantCategories(t, got, plugin.CategoryWorkloadDegraded, plugin.CategoryCrashLoop)
}

// Equal severities are the common case (both Error) and the child still wins:
// the gate exists to stop a DOWNGRADE, not to demand the child be strictly worse.
func TestParentRollupSuppressedByEqualSeverityChild(t *testing.T) {
	dep := degradedDeployment("default", "api")
	pod := crashingPod("default", "api-7d9-aaaaa")
	rows := group([]collected{
		selfItem(degradedErr, testDeploymentsGVR, "Deployment", dep),
		ownedItem(crashErr, testPodsGVR, pod, testDeploymentsGVR, "Deployment", dep),
	})

	wantCategories(t, parentRollupOverChild(rows), plugin.CategoryCrashLoop)
}

// A degraded workload whose pods hold a dangling reference must show the
// REFERENCE, not the replica arithmetic: the missing object is the cause and the
// only one of the two rows that says what to fix. Both are Warning here, which
// is the severity pairing the shipped detectors actually produce, so this also
// exercises the equal-severity edge on the pass's most likely real input.
func TestParentRollupSuppressedByMissingConfigRefChild(t *testing.T) {
	dep := degradedDeployment("default", "api")
	pod := crashingPod("default", "api-7d9-aaaaa")
	rows := group([]collected{
		selfItem(degradedWarn, testDeploymentsGVR, "Deployment", dep),
		ownedItem(missingRefW, testPodsGVR, pod, testDeploymentsGVR, "Deployment", dep),
	})
	if len(rows) != 2 {
		t.Fatalf("fixture: group() = %d rows, want 2: %v", len(rows), rowNames(rows))
	}

	got := parentRollupOverChild(rows)
	if len(got) != 1 {
		t.Fatalf("parentRollupOverChild() left %d rows, want 1: %v", len(got), rowNames(got))
	}
	wantCategories(t, got, plugin.CategoryMissingConfigRef)
}

// The suppression is keyed on the SUBJECT, so a crashloop somewhere else in the
// namespace says nothing about this Deployment and must not hide its rollup.
func TestParentRollupNotSuppressedByChildOnDifferentSubject(t *testing.T) {
	dep := degradedDeployment("default", "api")
	other := degradedDeployment("default", "worker")
	pod := crashingPod("default", "worker-7d9-aaaaa")
	rows := group([]collected{
		selfItem(degradedWarn, testDeploymentsGVR, "Deployment", dep),
		ownedItem(crashErr, testPodsGVR, pod, testDeploymentsGVR, "Deployment", other),
	})

	got := parentRollupOverChild(rows)
	wantCategories(t, got, plugin.CategoryWorkloadDegraded, plugin.CategoryCrashLoop)
	if r := rowFor(t, got, plugin.CategoryWorkloadDegraded); r.subject.GetName() != "api" {
		t.Errorf("surviving rollup is for %q, want the untouched %q", r.subject.GetName(), "api")
	}
}

// Same subject, same namespace, same name — but a different KIND is a different
// subject, because subjectKey carries the GVR. A degraded Deployment must not be
// hidden by a crashloop under a StatefulSet that happens to share its name.
func TestParentRollupKeysOnSubjectGVRNotJustName(t *testing.T) {
	dep := degradedDeployment("default", "api")
	sts := degradedStatefulSet("default", "api")
	pod := crashingPod("default", "api-0")
	rows := group([]collected{
		selfItem(degradedWarn, testDeploymentsGVR, "Deployment", dep),
		ownedItem(crashErr, testPodsGVR, pod, testStatefulSetsGVR, "StatefulSet", sts),
	})

	wantCategories(t, parentRollupOverChild(rows), plugin.CategoryWorkloadDegraded, plugin.CategoryCrashLoop)
}

// The four dedupe sets, restated as literals rather than read off the maps, for
// the same reason TestScanTable restates the scan table: the table-driven tests
// below iterate the very maps they claim to guard, so deleting an entry deletes a
// subtest and the suite still passes. Membership is the contract — dropping
// missing_config_ref from childCategories reinstates the duplicate-row screenshot
// bug, and dropping a parent rollup silently stops it from ever being suppressed
// — so it is pinned here, once, where a change has to be deliberate.
//
// Categories with no shipped detector are spelled as literals in the source for
// the reason stated on parentRollupCategories (an unreferenced constant reads as
// a detection that exists and does not fire), so they are literals here too.
func TestDedupeSetMembership(t *testing.T) {
	tests := []struct {
		name string
		got  map[plugin.Category]bool
		want []plugin.Category
	}{
		{"parentRollupCategories", parentRollupCategories, []plugin.Category{
			plugin.CategoryWorkloadDegraded,
			plugin.Category("rollout_stalled"),
			plugin.Category("job_failed"),
		}},
		{"childCategories", childCategories, []plugin.Category{
			plugin.CategoryCrashLoop,
			plugin.CategoryImagePullFailed,
			plugin.CategoryContainerWaiting,
			plugin.CategoryReadinessFailed,
			plugin.CategoryInitContainerFailed,
			plugin.CategoryOOMKilled,
			plugin.Category("high_restart"),
			plugin.CategoryMissingConfigRef,
			plugin.CategoryPVCPending,
		}},
		{"structuralRootCategories", structuralRootCategories, []plugin.Category{
			plugin.CategoryMissingConfigRef,
		}},
		// readiness_failed is deliberately absent: a ready shortfall is reported
		// only for a pod whose containers are RUNNING, so a missing reference
		// cannot have caused it. Folding it misattributed probe failures to
		// whatever reference happened to dangle.
		{"symptomCategories", symptomCategories, []plugin.Category{
			plugin.CategoryContainerWaiting,
			plugin.CategoryInitContainerFailed,
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			want := make(map[plugin.Category]bool, len(tc.want))
			for _, c := range tc.want {
				want[c] = true
			}
			if !reflect.DeepEqual(tc.got, want) {
				t.Errorf("%s =\n%v\nwant\n%v", tc.name, tc.got, want)
			}
		})
	}
}

// Every parent category behaves identically. This iterates the set, so it is a
// BEHAVIOUR test and not a membership one — a category deleted from the map just
// deletes a subtest here. TestDedupeSetMembership above is what makes the
// membership itself a failing assertion; the two are needed together.
func TestParentRollupCoversEveryParentCategory(t *testing.T) {
	for category := range parentRollupCategories {
		t.Run(string(category), func(t *testing.T) {
			dep := degradedDeployment("default", "api")
			pod := crashingPod("default", "api-7d9-aaaaa")
			parent := plugin.Finding{Severity: plugin.Warning, Category: category, Reason: "whatever"}
			rows := group([]collected{
				selfItem(parent, testDeploymentsGVR, "Deployment", dep),
				ownedItem(crashErr, testPodsGVR, pod, testDeploymentsGVR, "Deployment", dep),
			})

			wantCategories(t, parentRollupOverChild(rows), plugin.CategoryCrashLoop)
		})
	}
}

// Every child category can explain a rollup on its own. Like the parent table
// above this iterates the set and therefore proves BEHAVIOUR, not membership: a
// category silently missing from childCategories resurrects the duplicate row
// this pass exists to remove, and it is TestDedupeSetMembership that catches the
// deletion.
func TestParentRollupSuppressedByEveryChildCategory(t *testing.T) {
	for category := range childCategories {
		t.Run(string(category), func(t *testing.T) {
			dep := degradedDeployment("default", "api")
			pod := crashingPod("default", "api-7d9-aaaaa")
			child := plugin.Finding{Severity: plugin.Error, Category: category, Reason: "whatever"}
			rows := group([]collected{
				selfItem(degradedWarn, testDeploymentsGVR, "Deployment", dep),
				ownedItem(child, testPodsGVR, pod, testDeploymentsGVR, "Deployment", dep),
			})

			wantCategories(t, parentRollupOverChild(rows), category)
		})
	}
}

// The parent is one row and is suppressed once; every child is a separate
// incident under it and every one of them survives. This is the shape a rollout
// gone wrong actually has.
func TestParentRollupSuppressedOnceAndEveryChildSurvives(t *testing.T) {
	dep := degradedDeployment("default", "api")
	pod := crashingPod("default", "api-7d9-aaaaa")
	rows := group([]collected{
		selfItem(degradedWarn, testDeploymentsGVR, "Deployment", dep),
		ownedItem(crashErr, testPodsGVR, pod, testDeploymentsGVR, "Deployment", dep),
		ownedItem(pullErr, testPodsGVR, pod, testDeploymentsGVR, "Deployment", dep),
		ownedItem(waitingErr, testPodsGVR, pod, testDeploymentsGVR, "Deployment", dep),
	})
	if len(rows) != 4 {
		t.Fatalf("fixture: group() = %d rows, want 4: %v", len(rows), rowNames(rows))
	}

	wantCategories(t, parentRollupOverChild(rows),
		plugin.CategoryCrashLoop, plugin.CategoryImagePullFailed, plugin.CategoryContainerWaiting)
}

// A row that is neither a parent rollup nor a child symptom is not this pass's
// business and must come out byte-identical.
func TestParentRollupLeavesUnrelatedRowsAlone(t *testing.T) {
	pvc := lostPVC("default", "data")
	rows := group([]collected{selfItem(pvcWarn, testPVCsGVR, "PersistentVolumeClaim", pvc)})

	got := parentRollupOverChild(rows)
	if !reflect.DeepEqual(got, rows) {
		t.Errorf("parentRollupOverChild() = %+v, want the input unchanged %+v", got, rows)
	}
}

func TestParentRollupDoesNotMutateInput(t *testing.T) {
	ds := degradedDaemonSet("default", "fluentd")
	pod := crashingPod("default", "fluentd-abcde")
	rows := group([]collected{
		selfItem(degradedWarn, testDaemonSetsGVR, "DaemonSet", ds),
		ownedItem(crashErr, testPodsGVR, pod, testDaemonSetsGVR, "DaemonSet", ds),
	})
	snapshot := slices.Clone(rows)

	parentRollupOverChild(rows)

	assertUntouched(t, rows, snapshot)
}

func TestParentRollupOnEmptyInput(t *testing.T) {
	if got := parentRollupOverChild(nil); len(got) != 0 {
		t.Errorf("parentRollupOverChild(nil) = %v, want empty", rowNames(got))
	}
}

// ---------------------------------------------------------------------------
// structuralRootOverSymptom
// ---------------------------------------------------------------------------

// A container stuck in CreateContainerConfigError BECAUSE a ConfigMap is missing
// is not a second incident: the missing ref is the root and the waiting
// container is how it presents. The root survives, promoted to the severity it
// absorbed so folding a symptom can never lower the queue's worst row.
func TestStructuralRootAbsorbsContainerWaiting(t *testing.T) {
	pod := crashingPod("default", "api-7d9-aaaaa")
	rows := group([]collected{
		selfItem(missingRefW, testPodsGVR, "Pod", pod),
		selfItem(waitingErr, testPodsGVR, "Pod", pod),
	})
	before := rowFor(t, rows, plugin.CategoryMissingConfigRef)

	got := structuralRootOverSymptom(rows)
	if len(got) != 1 {
		t.Fatalf("structuralRootOverSymptom() left %d rows, want 1: %v", len(got), rowNames(got))
	}
	root := rowFor(t, got, plugin.CategoryMissingConfigRef)
	if root.severity != plugin.Error {
		t.Errorf("root severity = %v, want %v (promoted to the symptom it absorbed)", root.severity, plugin.Error)
	}
	// Severity is deliberately not an identity input (see group's doc comment),
	// precisely so this promotion cannot re-anchor a drilled-in pane.
	if root.id != before.id || root.name != before.name {
		t.Errorf("promotion re-anchored the row: id %q→%q, name %q→%q", before.id, root.id, before.name, root.name)
	}
}

// The same fold on an init container. Init:CreateContainerConfigError is the
// identical kubelet failure as the case above, categorised differently only
// because the pods plugin reads the Init: prefix — so it must fold identically,
// promotion included. Otherwise one incident splits across two rows depending on
// which container happened to reach the missing reference first.
func TestStructuralRootAbsorbsInitContainerFailed(t *testing.T) {
	pod := crashingPod("default", "api-7d9-aaaaa")
	initErr := plugin.Finding{Severity: plugin.Error, Category: plugin.CategoryInitContainerFailed, Reason: "Init:CreateContainerConfigError"}
	rows := group([]collected{
		selfItem(missingRefW, testPodsGVR, "Pod", pod),
		selfItem(initErr, testPodsGVR, "Pod", pod),
	})
	before := rowFor(t, rows, plugin.CategoryMissingConfigRef)

	got := structuralRootOverSymptom(rows)
	if len(got) != 1 {
		t.Fatalf("structuralRootOverSymptom() left %d rows, want 1: %v", len(got), rowNames(got))
	}
	root := rowFor(t, got, plugin.CategoryMissingConfigRef)
	if root.severity != plugin.Error {
		t.Errorf("root severity = %v, want %v (promoted to the symptom it absorbed)", root.severity, plugin.Error)
	}
	if root.id != before.id || root.name != before.name {
		t.Errorf("promotion re-anchored the row: id %q→%q, name %q→%q", before.id, root.id, before.name, root.name)
	}
}

// Promotion is a maximum, not an assignment: a root that is already worse than
// what it absorbs keeps its own severity.
func TestStructuralRootKeepsHigherOwnSeverity(t *testing.T) {
	pod := crashingPod("default", "api-7d9-aaaaa")
	rootErr := plugin.Finding{Severity: plugin.Error, Category: plugin.CategoryMissingConfigRef, Reason: "MissingSecret", Message: `secret "creds" not found`}
	rows := group([]collected{
		selfItem(rootErr, testPodsGVR, "Pod", pod),
		selfItem(waitingWarn, testPodsGVR, "Pod", pod),
	})

	got := structuralRootOverSymptom(rows)
	if root := rowFor(t, got, plugin.CategoryMissingConfigRef); root.severity != plugin.Error {
		t.Errorf("root severity = %v, want %v", root.severity, plugin.Error)
	}
}

// Deliberate non-fold #1. A missing imagePullSecret does NOT surface as
// ImagePullBackOff — the kubelet reports CreateContainerConfigError for the
// missing secret itself — so a pull failure standing next to a missing pull
// secret is more often an independent problem (wrong tag, unreachable registry,
// rate limit). Folding it would hide a real second failure behind a ref row that
// does not explain it.
func TestStructuralRootDoesNotFoldImagePullFailed(t *testing.T) {
	pod := crashingPod("default", "api-7d9-aaaaa")
	pullSecretRef := plugin.Finding{Severity: plugin.Warning, Category: plugin.CategoryMissingConfigRef, Reason: "MissingImagePullSecret", Message: `imagePullSecret "regcred" not found`}
	rows := group([]collected{
		selfItem(pullSecretRef, testPodsGVR, "Pod", pod),
		selfItem(pullErr, testPodsGVR, "Pod", pod),
	})

	got := structuralRootOverSymptom(rows)
	wantCategories(t, got, plugin.CategoryMissingConfigRef, plugin.CategoryImagePullFailed)
	// And the root must not have been promoted by a symptom it did not absorb.
	if root := rowFor(t, got, plugin.CategoryMissingConfigRef); root.severity != plugin.Warning {
		t.Errorf("root severity = %v, want the unpromoted %v", root.severity, plugin.Warning)
	}
}

// Deliberate non-fold #3, and the reason plugin.CategoryReadinessFailed exists
// as its own category at all.
//
// The repro is ordinary: a workload whose pods name a deleted `regcred` (a
// Warning missing_config_ref) and whose pods are Running-but-not-Ready (an Error
// readiness shortfall). While the readiness reason shared container_waiting,
// this pass DELETED the readiness row and promoted the pull-secret row to Error
// in its place — so the user was shown "MissingImagePullSecret" for a failing
// probe. That is misattribution, which is worse than the duplication the fold
// exists to remove: a missing reference cannot cause a ready shortfall, because
// the containers are already built and running.
func TestStructuralRootDoesNotFoldReadinessFailed(t *testing.T) {
	pod := crashingPod("default", "api-7d9-aaaaa")
	pullSecretRef := plugin.Finding{Severity: plugin.Warning, Category: plugin.CategoryMissingConfigRef, Reason: "MissingImagePullSecret", Message: `imagePullSecret "regcred" not found`}
	readiness := plugin.Finding{Severity: plugin.Error, Category: plugin.CategoryReadinessFailed, Reason: "NotReady (0/1)"}
	rows := group([]collected{
		selfItem(pullSecretRef, testPodsGVR, "Pod", pod),
		selfItem(readiness, testPodsGVR, "Pod", pod),
	})

	got := structuralRootOverSymptom(rows)
	wantCategories(t, got, plugin.CategoryMissingConfigRef, plugin.CategoryReadinessFailed)
	if root := rowFor(t, got, plugin.CategoryMissingConfigRef); root.severity != plugin.Warning {
		t.Errorf("ref row severity = %v, want the unpromoted %v — it absorbed a symptom it does not explain",
			root.severity, plugin.Warning)
	}
	if probe := rowFor(t, got, plugin.CategoryReadinessFailed); probe.reason != "NotReady (0/1)" {
		t.Errorf("readiness row reason = %q, want %q", probe.reason, "NotReady (0/1)")
	}
}

// The other half of the same decision: readiness_failed IS a pass-1 child. A
// Deployment short of READY replicas and a pod whose probe is failing are one
// incident counted twice, and the probe is the half that says why.
func TestParentRollupSuppressedByReadinessFailedChild(t *testing.T) {
	deploy := degradedDeployment("default", "web")
	pod := crashingPod("default", "web-7d9-aaaaa")
	readiness := plugin.Finding{Severity: plugin.Error, Category: plugin.CategoryReadinessFailed, Reason: "NotReady (0/1)"}
	rows := group([]collected{
		ownedItem(degradedWarn, testDeploymentsGVR, deploy, testDeploymentsGVR, "Deployment", deploy),
		ownedItem(readiness, testPodsGVR, pod, testDeploymentsGVR, "Deployment", deploy),
	})

	wantCategories(t, parentRollupOverChild(rows), plugin.CategoryReadinessFailed)
}

// Deliberate non-fold #2. A pending PVC blocks SCHEDULING; a missing ConfigMap
// blocks container creation. They stop the pod at different stages, so they are
// two incidents and fixing the ref does not clear the PVC.
func TestStructuralRootDoesNotFoldPVCPending(t *testing.T) {
	pod := crashingPod("default", "api-7d9-aaaaa")
	rows := group([]collected{
		selfItem(missingRefW, testPodsGVR, "Pod", pod),
		selfItem(pvcWarn, testPodsGVR, "Pod", pod),
	})

	wantCategories(t, structuralRootOverSymptom(rows),
		plugin.CategoryMissingConfigRef, plugin.CategoryPVCPending)
}

// With nothing to explain it, the symptom is the whole story and survives
// untouched — including its severity, which nothing promoted.
func TestSymptomSurvivesWithoutStructuralRoot(t *testing.T) {
	pod := crashingPod("default", "api-7d9-aaaaa")
	rows := group([]collected{selfItem(waitingErr, testPodsGVR, "Pod", pod)})

	got := structuralRootOverSymptom(rows)
	if !reflect.DeepEqual(got, rows) {
		t.Errorf("structuralRootOverSymptom() = %+v, want the input unchanged %+v", got, rows)
	}
}

// The fold is keyed on the subject: a missing ref on one pod explains nothing
// about a different pod that happens to be waiting.
func TestStructuralRootDoesNotFoldSymptomOnDifferentSubject(t *testing.T) {
	a := crashingPod("default", "api-7d9-aaaaa")
	b := crashingPod("default", "api-7d9-bbbbb")
	rows := group([]collected{
		selfItem(missingRefW, testPodsGVR, "Pod", a),
		selfItem(waitingErr, testPodsGVR, "Pod", b),
	})

	got := structuralRootOverSymptom(rows)
	wantCategories(t, got, plugin.CategoryMissingConfigRef, plugin.CategoryContainerWaiting)
	if root := rowFor(t, got, plugin.CategoryMissingConfigRef); root.severity != plugin.Warning {
		t.Errorf("root severity = %v, want the unpromoted %v — it absorbed nothing", root.severity, plugin.Warning)
	}
}

// Two roots on one subject (a workload missing both a ConfigMap and a Secret are
// two rows, discriminated by fingerprint) both survive, and both carry the
// absorbed severity: nothing in the data says which root the waiting container
// is stuck on, so attributing the promotion to one of them would be a guess.
func TestStructuralRootPromotesEveryRootOnTheSubject(t *testing.T) {
	pod := crashingPod("default", "api-7d9-aaaaa")
	cm := plugin.Finding{Severity: plugin.Warning, Category: plugin.CategoryMissingConfigRef, Reason: "MissingConfigMap", Fingerprint: "MissingConfigMap|cm"}
	sec := plugin.Finding{Severity: plugin.Warning, Category: plugin.CategoryMissingConfigRef, Reason: "MissingSecret", Fingerprint: "MissingSecret|sec"}
	rows := group([]collected{
		selfItem(cm, testPodsGVR, "Pod", pod),
		selfItem(sec, testPodsGVR, "Pod", pod),
		selfItem(waitingErr, testPodsGVR, "Pod", pod),
	})
	if len(rows) != 3 {
		t.Fatalf("fixture: group() = %d rows, want 3 (two fingerprints + the symptom): %v", len(rows), rowNames(rows))
	}

	got := structuralRootOverSymptom(rows)
	if len(got) != 2 {
		t.Fatalf("structuralRootOverSymptom() left %d rows, want 2: %v", len(got), rowNames(got))
	}
	for _, r := range got {
		if r.severity != plugin.Error {
			t.Errorf("root %q severity = %v, want the absorbed %v", r.name, r.severity, plugin.Error)
		}
	}
}

func TestStructuralRootDoesNotMutateInput(t *testing.T) {
	pod := crashingPod("default", "api-7d9-aaaaa")
	rows := group([]collected{
		selfItem(missingRefW, testPodsGVR, "Pod", pod),
		selfItem(waitingErr, testPodsGVR, "Pod", pod),
	})
	snapshot := slices.Clone(rows)

	structuralRootOverSymptom(rows)

	// The promotion is the mutation most likely to leak: it writes a field on a
	// row rather than dropping one, so an in-place implementation would silently
	// rewrite the caller's severities even for rows it kept.
	assertUntouched(t, rows, snapshot)
}

func TestStructuralRootOnEmptyInput(t *testing.T) {
	if got := structuralRootOverSymptom(nil); len(got) != 0 {
		t.Errorf("structuralRootOverSymptom(nil) = %v, want empty", rowNames(got))
	}
}

// ---------------------------------------------------------------------------
// Composition — the order the two passes run in
// ---------------------------------------------------------------------------

// A degraded Deployment whose pods cannot start because a ConfigMap is missing
// is ONE incident with three rows' worth of evidence, and the queue should show
// the one row that says how to fix it.
func TestDedupeComposesToTheSingleMostExplanatoryRow(t *testing.T) {
	dep := degradedDeployment("default", "api")
	pod := crashingPod("default", "api-7d9-aaaaa")
	rows := group([]collected{
		selfItem(degradedWarn, testDeploymentsGVR, "Deployment", dep),
		ownedItem(waitingErr, testPodsGVR, pod, testDeploymentsGVR, "Deployment", dep),
		ownedItem(missingRefW, testPodsGVR, pod, testDeploymentsGVR, "Deployment", dep),
	})
	if len(rows) != 3 {
		t.Fatalf("fixture: group() = %d rows, want 3: %v", len(rows), rowNames(rows))
	}

	got := dedupe(rows)
	if len(got) != 1 {
		t.Fatalf("dedupe() left %d rows, want 1: %v", len(got), rowNames(got))
	}
	root := got[0]
	if root.category != plugin.CategoryMissingConfigRef {
		t.Fatalf("surviving category = %q, want %q", root.category, plugin.CategoryMissingConfigRef)
	}
	if root.severity != plugin.Error {
		t.Errorf("surviving severity = %v, want %v (promoted through the fold)", root.severity, plugin.Error)
	}
}

// With the sets as they ship, the two passes happen to COMMUTE on the canonical
// fixture, and that is worth pinning because it is a coincidence of the current
// membership rather than a property of the passes: every symptom category is
// also a child category and so is the structural root, so pass 2's promotion
// hands the absorbed severity to a row pass 1 still counts as evidence. Nothing
// is lost either way round — today.
func TestDedupeOrderCommutesWithTheCurrentSets(t *testing.T) {
	rows := degradedWorkloadStuckOnMissingRef()

	forward := dedupe(rows)
	reversed := parentRollupOverChild(structuralRootOverSymptom(rows))

	if !reflect.DeepEqual(forward, reversed) {
		t.Fatalf("orders disagree:\nforward  %v\nreversed %v", rowNames(forward), rowNames(reversed))
	}
	if len(forward) != 1 {
		t.Fatalf("dedupe() left %d rows, want 1: %v", len(forward), rowNames(forward))
	}
}

// Why dedupe nevertheless runs parentRollupOverChild FIRST, pinned as a test
// rather than trusted to a comment: the commutation above rests entirely on the
// structural root also being a child category, and a root that is NOT one breaks
// it. pass 1 READS child rows as evidence and leaves them in place; pass 2
// REMOVES them. Reversed, the symptom that justified suppressing the rollup is
// already folded into a root that pass 1 does not recognise, so the rollup
// survives as exactly the duplicate this stage exists to remove.
//
// The scenario is simulated by dropping missing_config_ref from childCategories
// for the duration — which is precisely the state every future structural root
// starts in, before someone remembers to add it to both sets.
func TestDedupeOrderIsParentRollupFirst(t *testing.T) {
	withoutChildCategory(t, plugin.CategoryMissingConfigRef)
	rows := degradedWorkloadStuckOnMissingRef()

	reversed := parentRollupOverChild(structuralRootOverSymptom(rows))
	if len(reversed) != 2 {
		t.Fatalf("reversed order left %d rows, want the 2 that motivate the chosen order: %v", len(reversed), rowNames(reversed))
	}
	wantCategories(t, reversed, plugin.CategoryWorkloadDegraded, plugin.CategoryMissingConfigRef)

	if got := dedupe(rows); len(got) != 1 {
		t.Fatalf("dedupe() left %d rows, want 1: %v", len(got), rowNames(got))
	}
}

// degradedWorkloadStuckOnMissingRef is the canonical three-row incident: a
// Deployment short of replicas, its pods waiting, and the dangling reference
// that is why.
func degradedWorkloadStuckOnMissingRef() []grouped {
	dep := degradedDeployment("default", "api")
	pod := crashingPod("default", "api-7d9-aaaaa")
	return group([]collected{
		selfItem(degradedWarn, testDeploymentsGVR, "Deployment", dep),
		ownedItem(waitingErr, testPodsGVR, pod, testDeploymentsGVR, "Deployment", dep),
		ownedItem(missingRefW, testPodsGVR, pod, testDeploymentsGVR, "Deployment", dep),
	})
}

// withoutChildCategory removes one entry from the package-level set for one
// test. The sets are package vars rather than parameters — they are policy, not
// configuration — so simulating a different membership means editing and
// restoring them, which is safe here only because Go runs a package's tests
// sequentially by default.
func withoutChildCategory(t *testing.T, category plugin.Category) {
	t.Helper()
	if !childCategories[category] {
		t.Fatalf("%q is not in childCategories; this test no longer simulates anything", category)
	}
	delete(childCategories, category)
	t.Cleanup(func() { childCategories[category] = true })
}

// dedupe preserves the order group established, so the deterministic-output
// property task 7 built survives the stage.
func TestDedupePreservesRowOrder(t *testing.T) {
	pod := crashingPod("default", "api-7d9-aaaaa")
	other := crashingPod("other", "web-1")
	rows := group([]collected{
		selfItem(crashErr, testPodsGVR, "Pod", pod),
		selfItem(pvcWarn, testPVCsGVR, "PersistentVolumeClaim", lostPVC("default", "data")),
		selfItem(crashErr, testPodsGVR, "Pod", other),
	})

	got := dedupe(rows)
	if !slices.Equal(rowNames(got), rowNames(rows)) {
		t.Errorf("dedupe() reordered rows: %v, want %v", rowNames(got), rowNames(rows))
	}
}

func TestDedupeDoesNotMutateInput(t *testing.T) {
	dep := degradedDeployment("default", "api")
	pod := crashingPod("default", "api-7d9-aaaaa")
	rows := group([]collected{
		selfItem(degradedWarn, testDeploymentsGVR, "Deployment", dep),
		ownedItem(waitingErr, testPodsGVR, pod, testDeploymentsGVR, "Deployment", dep),
		ownedItem(missingRefW, testPodsGVR, pod, testDeploymentsGVR, "Deployment", dep),
	})
	snapshot := slices.Clone(rows)

	dedupe(rows)

	assertUntouched(t, rows, snapshot)
}

// The two sets must not overlap: a category that is both a parent rollup and a
// child symptom would suppress itself the moment two subjects shared it.
func TestParentAndChildCategorySetsAreDisjoint(t *testing.T) {
	for category := range parentRollupCategories {
		if childCategories[category] {
			t.Errorf("%q is in both parentRollupCategories and childCategories", category)
		}
	}
	for category := range structuralRootCategories {
		if symptomCategories[category] {
			t.Errorf("%q is in both structuralRootCategories and symptomCategories", category)
		}
	}
}

// A subject is nothing but the pair the ID hashes over, and rowSubjectKey must
// be that identical comparison — a second, subtly different one is how a row
// ends up deduping against itself.
func TestRowSubjectKeyMatchesTheIdentityKey(t *testing.T) {
	dep := degradedDeployment("default", "api")
	rows := group([]collected{selfItem(degradedWarn, testDeploymentsGVR, "Deployment", dep)})

	want := subjectKey(testDeploymentsGVR, "default", "api")
	if got := rowSubjectKey(rows[0]); got != want {
		t.Errorf("rowSubjectKey() = %q, want %q", got, want)
	}
}
