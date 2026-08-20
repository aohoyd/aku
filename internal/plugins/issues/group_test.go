package issues

import (
	"fmt"
	"reflect"
	"regexp"
	"testing"

	"github.com/aohoyd/aku/internal/plugin"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// The three findings the identity tests oscillate around. Each is a *family*: the
// reason inside it flaps on every kubelet retry, and identity must not notice.
var (
	crashFinding    = plugin.Finding{Severity: plugin.Error, Category: plugin.CategoryCrashLoop, Reason: "CrashLoopBackOff"}
	degradedFinding = plugin.Finding{Severity: plugin.Warning, Category: plugin.CategoryWorkloadDegraded, Reason: "1/3 ready"}
	unknownFinding  = plugin.Finding{Severity: plugin.Warning, Category: plugin.CategoryUnknown, Reason: "Something"}
)

// selfItem is a finding on an object that is its own subject: a standalone pod, a
// Deployment-level health finding. This is not a special case — it is what "this
// object owns its own problem" looks like.
func selfItem(f plugin.Finding, gvr schema.GroupVersionResource, kind string, obj *unstructured.Unstructured) collected {
	return collected{
		finding: f, member: obj, memberGVR: gvr,
		subject: obj, subjectGVR: gvr, subjectKind: kind,
	}
}

// ownedItem is a finding detected on member but attributed to an owner-collapsed
// subject — the shape collect produces for a pod under a Deployment.
func ownedItem(f plugin.Finding, memberGVR schema.GroupVersionResource, member *unstructured.Unstructured,
	subjectGVR schema.GroupVersionResource, subjKind string, subject *unstructured.Unstructured) collected {
	return collected{
		finding: f, member: member, memberGVR: memberGVR,
		subject: subject, subjectGVR: subjectGVR, subjectKind: subjKind,
	}
}

// podsOf builds n crashlooping pods named <prefix>-NN, all owned by one subject.
func podsOf(f plugin.Finding, prefix string, n int, subject *unstructured.Unstructured) []collected {
	out := make([]collected, 0, n)
	for i := range n {
		pod := crashingPod(subject.GetNamespace(), fmt.Sprintf("%s-%02d", prefix, i))
		out = append(out, ownedItem(f, testPodsGVR, pod, testDeploymentsGVR, "Deployment", subject))
	}
	return out
}

// onlyRow asserts a single grouped row and returns it.
func onlyRow(t *testing.T, rows []grouped) grouped {
	t.Helper()
	if len(rows) != 1 {
		t.Fatalf("group() returned %d rows, want 1: %v", len(rows), rowNames(rows))
	}
	return rows[0]
}

func rowNames(rows []grouped) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.name)
	}
	return out
}

func memberNames(m []memberRef) []string {
	out := make([]string, 0, len(m))
	for _, r := range m {
		out = append(out, r.kind+"/"+r.namespace+"/"+r.name)
	}
	return out
}

// ---------------------------------------------------------------------------
// Identity stability — the direct analogue of radar's identity_stability_test.go.
// Every case below is an input that CHANGES between two polls of an unchanged
// cluster. If any of them reached the hash, the row would be destroyed and
// re-created and any pane drilled into it would lose its anchor.
// ---------------------------------------------------------------------------

// A crashing container's reason oscillates as the kubelet retries it, and an
// image-pull failure flaps across its own family. Category absorbs both.
func TestIdentityIgnoresReasonOscillation(t *testing.T) {
	families := map[plugin.Category][]string{
		plugin.CategoryCrashLoop:       {"CrashLoopBackOff", "Error", "Failed"},
		plugin.CategoryImagePullFailed: {"ImagePullBackOff", "ErrImagePull", "ImageInspectError"},
	}
	for category, reasons := range families {
		t.Run(string(category), func(t *testing.T) {
			pod := crashingPod("default", "api")
			var first grouped
			for i, reason := range reasons {
				f := plugin.Finding{Severity: plugin.Error, Category: category, Reason: reason}
				row := onlyRow(t, group([]collected{selfItem(f, testPodsGVR, "Pod", pod)}))
				if i == 0 {
					first = row
					continue
				}
				if row.id != first.id {
					t.Errorf("reason %q changed the id: %q, want %q", reason, row.id, first.id)
				}
				if row.name != first.name {
					t.Errorf("reason %q changed the row name: %q, want %q", reason, row.name, first.name)
				}
				// The live token still reaches the row — it is displayed, just
				// never hashed.
				if row.reason != reason {
					t.Errorf("reason = %q, want the live token %q", row.reason, reason)
				}
			}
		})
	}
}

// The pods under a broken workload are replaced while the workload stays broken —
// first within one ReplicaSet, then across a rollout to a new one. The
// owner-collapsed subject is the anchor, so none of that is visible to identity.
func TestIdentityIgnoresPodReplacement(t *testing.T) {
	deploy := healthyDeployment("default", "api")
	var first grouped
	for i, podName := range []string{"api-7d9-aaaaa", "api-7d9-bbbbb", "api-84f-ccccc"} {
		pod := crashingPod("default", podName)
		row := onlyRow(t, group([]collected{
			ownedItem(crashFinding, testPodsGVR, pod, testDeploymentsGVR, "Deployment", deploy),
		}))
		if i == 0 {
			first = row
			continue
		}
		if row.id != first.id || row.name != first.name {
			t.Errorf("pod %q re-anchored the row: id %q name %q, want id %q name %q",
				podName, row.id, row.name, first.id, first.name)
		}
	}
}

// Count, message and severity all churn between polls. None is an identity
// input: severity in particular is MUTATED after classification by the dedupe
// passes, so hashing it would re-anchor a row whenever the mix of findings it
// absorbed shifted.
//
// Timestamps are deliberately NOT asserted here, and the omission is the honest
// one: group reads nothing off an object but its namespace and name, and rowName
// takes only strings, so no field of the subject other than those two can reach
// identity from this function at all — an assertion would pass with the
// implementation deleted. The churn property that IS worth driving over real
// objects (a changed resourceVersion, a changed status) is asserted end to end in
// TestObjectsForRowNamesStableAcrossCalls, where the objects are actually read.
func TestIdentityIgnoresCountMessageAndSeverity(t *testing.T) {
	deploy := healthyDeployment("default", "api")

	warn := plugin.Finding{Severity: plugin.Warning, Category: plugin.CategoryCrashLoop, Reason: "Error", Message: "back-off 10s"}
	lean := group(podsOf(warn, "api-7d9", 1, deploy))

	// A later poll: three members instead of one, a worse severity and a
	// different message.
	worse := plugin.Finding{Severity: plugin.Error, Category: plugin.CategoryCrashLoop, Reason: "CrashLoopBackOff", Message: "back-off 5m0s"}
	fat := group(podsOf(worse, "api-7d9", 3, deploy))

	a, b := onlyRow(t, lean), onlyRow(t, fat)
	if a.id != b.id || a.name != b.name {
		t.Errorf("id/name changed: %q/%q → %q/%q", a.id, a.name, b.id, b.name)
	}
	// The row CONTENT is expected to move; only the identity is pinned.
	if a.count() != 1 || b.count() != 3 {
		t.Errorf("counts = %d, %d, want 1, 3", a.count(), b.count())
	}
	if b.severity != plugin.Error {
		t.Errorf("severity = %v, want Error", b.severity)
	}
}

// Two consecutive scans over an unchanged store must produce byte-identical rows,
// hashes and all. Anything time-, counter- or map-iteration-derived breaks here.
func TestIdentityStableAcrossRepeatedScans(t *testing.T) {
	deploy := healthyDeployment("default", "api")
	items := append(podsOf(crashFinding, "api-7d9", 4, deploy),
		selfItem(degradedFinding, testDeploymentsGVR, "Deployment", deploy),
		selfItem(crashFinding, testPodsGVR, "Pod", crashingPod("other", "standalone")))

	first := group(items)
	for scan := range 5 {
		if got := group(items); !reflect.DeepEqual(got, first) {
			t.Fatalf("scan %d produced different rows:\n got %+v\nwant %+v", scan+2, got, first)
		}
	}
}

// The inputs that MUST separate rows. Getting any of these wrong silently drops a
// real problem: two causes on one workload would collapse into one row and only
// one of them would ever be seen.
//
// Driven through group() over real collected items rather than through identityOf
// over hand-written key strings. Hand-written keys would make this a sha256
// collision test — it would still pass with subjectKey rewritten to drop the
// namespace or the resource, because the test itself, not the code, would be
// supplying the separation. Here every discriminator has to survive the whole
// subjectKey → identityOf → rowName path.
func TestIdentityDistinguishes(t *testing.T) {
	deploy := healthyDeployment("default", "api")
	base := onlyRow(t, group([]collected{
		selfItem(crashFinding, testDeploymentsGVR, "Deployment", deploy),
	}))

	refFinding := plugin.Finding{
		Severity: plugin.Warning, Category: plugin.CategoryMissingConfigRef,
		Reason: "MissingSecret", Fingerprint: "MissingSecret|regcred",
	}
	// Same category and subject as refFinding, different fingerprint: the case
	// that keeps a workload missing both a ConfigMap and a Secret at two rows.
	otherRef := refFinding
	otherRef.Fingerprint = "MissingConfigMap|app-config"

	cases := []struct {
		name string
		item collected
	}{
		{"different category", selfItem(refFinding, testDeploymentsGVR, "Deployment", deploy)},
		{"different fingerprint", selfItem(otherRef, testDeploymentsGVR, "Deployment", deploy)},
		{"different subject name", selfItem(crashFinding, testDeploymentsGVR, "Deployment",
			healthyDeployment("default", "web"))},
		{"different subject namespace", selfItem(crashFinding, testDeploymentsGVR, "Deployment",
			healthyDeployment("other", "api"))},
		{"different subject kind", selfItem(crashFinding, testStatefulSetsGVR, "StatefulSet",
			degradedStatefulSet("default", "api"))},
	}

	// Both the ID (the fold key) and the row name (the drill-down contract) have
	// to separate: a shared ID merges two incidents into one row, and a shared
	// name resolves a drilled pane to the wrong one.
	ids := map[string]string{base.id: "base"}
	names := map[string]string{base.name: "base"}
	for _, tc := range cases {
		row := onlyRow(t, group([]collected{tc.item}))
		if prev, dup := ids[row.id]; dup {
			t.Errorf("%s collides with %s on id %q", tc.name, prev, row.id)
		}
		if prev, dup := names[row.name]; dup {
			t.Errorf("%s collides with %s on row name %q", tc.name, prev, row.name)
		}
		ids[row.id] = tc.name
		names[row.name] = tc.name
	}
}

// The same name in two different namespaces is two subjects, end to end.
func TestIdentitySeparatesNamespaces(t *testing.T) {
	rows := group([]collected{
		selfItem(crashFinding, testPodsGVR, "Pod", crashingPod("default", "api")),
		selfItem(crashFinding, testPodsGVR, "Pod", crashingPod("other", "api")),
	})
	if len(rows) != 2 {
		t.Fatalf("group() returned %d rows, want 2: %v", len(rows), rowNames(rows))
	}
	if rows[0].id == rows[1].id {
		t.Errorf("both namespaces hashed to %q", rows[0].id)
	}
}

// subjectKey is what makes the ID globally unique, so it must separate every
// coordinate of an object's identity — and deliberately NOT its apiVersion, which
// moves under the object when a CRD graduates.
func TestSubjectKey(t *testing.T) {
	key := subjectKey(testDeploymentsGVR, "default", "api")
	if want := "apps|deployments|default|api"; key != want {
		t.Errorf("subjectKey = %q, want %q", key, want)
	}
	if core := subjectKey(testPodsGVR, "default", "api"); core != "|pods|default|api" {
		t.Errorf("core-group subjectKey = %q, want %q", core, "|pods|default|api")
	}
	// v1beta1 → v1 must not re-anchor a row.
	v1beta1 := schema.GroupVersionResource{Group: "apps", Version: "v1beta1", Resource: "deployments"}
	if got := subjectKey(v1beta1, "default", "api"); got != key {
		t.Errorf("version leaked into the key: %q != %q", got, key)
	}
}

// The row name is the whole drill-down contract: resolveSnapSourceObject
// (internal/app/app.go) re-resolves a drilled pane's source by matching this
// string alone.
func TestRowName(t *testing.T) {
	fp8 := regexp.MustCompile(`^[0-9a-f]{8}$`)

	cases := []struct {
		name        string
		kind        string
		namespace   string
		object      string
		category    plugin.Category
		fingerprint string
		want        string
	}{
		{"namespaced", "Pod", "default", "api", plugin.CategoryCrashLoop, "", "pod.default.api.crashloop"},
		{"cluster-scoped drops the namespace segment", "Node", "", "node-1", plugin.CategoryNodeNotReady, "", "node.node-1.node_not_ready"},
		// Task 9 replaces this call site; until then newRow passes no
		// category and must keep producing today's names byte for byte.
		{"no category", "Pod", "default", "api", "", "", "pod.default.api"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := rowName(tc.kind, tc.namespace, tc.object, tc.category, tc.fingerprint); got != tc.want {
				t.Errorf("rowName = %q, want %q", got, tc.want)
			}
		})
	}

	// A fingerprint is hashed rather than embedded: it is an opaque detector
	// string that may carry separators, spaces or an object name.
	withFP := rowName("Deployment", "default", "web", plugin.CategoryMissingConfigRef, "MissingSecret|regcred")
	const prefix = "deployment.default.web.missing_config_ref."
	if len(withFP) != len(prefix)+8 || withFP[:len(prefix)] != prefix || !fp8.MatchString(withFP[len(prefix):]) {
		t.Fatalf("rowName with a fingerprint = %q, want %q + 8 hex", withFP, prefix)
	}
	if again := rowName("Deployment", "default", "web", plugin.CategoryMissingConfigRef, "MissingSecret|regcred"); again != withFP {
		t.Errorf("fingerprint tag is not deterministic: %q != %q", again, withFP)
	}
	other := rowName("Deployment", "default", "web", plugin.CategoryMissingConfigRef, "MissingConfigMap|app-config")
	if other == withFP {
		t.Errorf("two fingerprints produced the same row name %q", withFP)
	}
}

// ---------------------------------------------------------------------------
// Grouping and fold
// ---------------------------------------------------------------------------

// THE headline assertion of the whole plan: 50 crashlooping pods of one Deployment
// are ONE incident, not 50 rows.
func TestGroupFoldsFiftyCrashloopingPodsIntoOneRow(t *testing.T) {
	deploy := healthyDeployment("default", "web")

	row := onlyRow(t, group(podsOf(crashFinding, "web-7d9c8", 50, deploy)))
	if row.count() != 50 {
		t.Errorf("count = %d, want 50", row.count())
	}
	if row.subject != deploy || row.subjectKind != "Deployment" || row.subjectGVR != testDeploymentsGVR {
		t.Errorf("subject = %q/%q, want the Deployment", row.subjectKind, row.subject.GetName())
	}
	if want := "deployment.default.web.crashloop"; row.name != want {
		t.Errorf("row name = %q, want %q", row.name, want)
	}
	if row.severity != plugin.Error || row.category != plugin.CategoryCrashLoop {
		t.Errorf("severity/category = %v/%q, want Error/crashloop", row.severity, row.category)
	}
	// Every member is reachable: DrillDown re-fetches from this list.
	if len(row.members) != 50 {
		t.Fatalf("members = %d, want all 50 (the list is deliberately uncapped)", len(row.members))
	}
}

// COUNT is the FAN-OUT — members that are not the subject — not the number of
// findings. A Deployment's own finding is the row header, so it adds nothing:
// counting items instead would report 3 here and claim a third pod that does not
// exist.
func TestGroupSubjectLevelFindingAddsNoCount(t *testing.T) {
	deploy := healthyDeployment("default", "web")
	// The shared category is what puts the Deployment's own finding in the same
	// bucket as its pods'; the fold key is the ID and nothing else.
	items := append(podsOf(crashFinding, "web-7d9c8", 2, deploy),
		selfItem(crashFinding, testDeploymentsGVR, "Deployment", deploy))

	row := onlyRow(t, group(items))
	if row.count() != 2 {
		t.Errorf("count = %d, want 2 (the subject's own finding is the header, not a member)", row.count())
	}
	if got := memberNames(row.members); len(got) != 2 {
		t.Errorf("members = %v, want only the two pods", got)
	}
}

// A standalone pod is its own subject, so it has a fan-out of zero and no members
// at all — DrillDown reads the subject directly in that case.
func TestGroupStandalonePodHasNoMembers(t *testing.T) {
	pod := crashingPod("default", "api")

	row := onlyRow(t, group([]collected{selfItem(crashFinding, testPodsGVR, "Pod", pod)}))
	if row.count() != 0 || len(row.members) != 0 {
		t.Errorf("count/members = %d/%v, want 0/none", row.count(), memberNames(row.members))
	}
	if want := "pod.default.api.crashloop"; row.name != want {
		t.Errorf("row name = %q, want %q", row.name, want)
	}
}

// Two categories on one subject are two incidents. They are also two DIFFERENT
// row names, which is exactly why the name carries the category: matching on
// <kind>.<ns>.<name> alone would make these two rows indistinguishable to
// resolveSnapSourceObject.
func TestGroupSameSubjectDifferentCategoriesAreTwoRows(t *testing.T) {
	deploy := healthyDeployment("default", "web")
	missing := plugin.Finding{Severity: plugin.Warning, Category: plugin.CategoryMissingConfigRef, Reason: "MissingSecret"}

	rows := group([]collected{
		ownedItem(crashFinding, testPodsGVR, crashingPod("default", "web-aaaaa"), testDeploymentsGVR, "Deployment", deploy),
		ownedItem(missing, testPodsGVR, crashingPod("default", "web-aaaaa"), testDeploymentsGVR, "Deployment", deploy),
	})
	if len(rows) != 2 {
		t.Fatalf("group() returned %d rows, want 2: %v", len(rows), rowNames(rows))
	}
	want := []string{"deployment.default.web.crashloop", "deployment.default.web.missing_config_ref"}
	if got := rowNames(rows); !reflect.DeepEqual(got, want) {
		t.Errorf("row names = %v, want %v", got, want)
	}
}

// Same subject, same category, two different CAUSES: a workload missing both a
// ConfigMap and a Secret. Without the fingerprint in the hash one of the two
// causes is silently dropped, and the user never learns about it.
func TestGroupFingerprintSeparatesTwoCausesOnOneSubject(t *testing.T) {
	deploy := healthyDeployment("default", "web")
	pod := crashingPod("default", "web-aaaaa")
	missing := func(reason, fp string) plugin.Finding {
		return plugin.Finding{Severity: plugin.Warning, Category: plugin.CategoryMissingConfigRef, Reason: reason, Fingerprint: fp}
	}

	rows := group([]collected{
		ownedItem(missing("MissingConfigMap", "MissingConfigMap|app-config"), testPodsGVR, pod, testDeploymentsGVR, "Deployment", deploy),
		ownedItem(missing("MissingSecret", "MissingSecret|regcred"), testPodsGVR, pod, testDeploymentsGVR, "Deployment", deploy),
	})
	if len(rows) != 2 {
		t.Fatalf("group() returned %d rows, want 2 (one per cause): %v", len(rows), rowNames(rows))
	}
	if rows[0].id == rows[1].id {
		t.Errorf("both causes hashed to %q", rows[0].id)
	}
	// Both names share the subject+category prefix and are separated by the
	// fingerprint tag alone.
	const prefix = "deployment.default.web.missing_config_ref."
	for _, r := range rows {
		if len(r.name) != len(prefix)+8 || r.name[:len(prefix)] != prefix {
			t.Errorf("row name = %q, want %q + a fingerprint tag", r.name, prefix)
		}
	}
}

// Members of different kinds DO fold together when they resolve to the same
// subject and category. This is intentional (radar behaves the same way): the row
// is about the subject, and the mixed member list is what DrillDown falls back
// from — not a bug to be fixed by splitting the row.
func TestGroupDifferentKindsSameSubjectFoldTogether(t *testing.T) {
	sts := degradedStatefulSet("default", "db")

	rows := group([]collected{
		ownedItem(unknownFinding, testPodsGVR, crashingPod("default", "db-0"), testStatefulSetsGVR, "StatefulSet", sts),
		ownedItem(unknownFinding, testPVCsGVR, lostPVC("default", "data-db-0"), testStatefulSetsGVR, "StatefulSet", sts),
	})
	row := onlyRow(t, rows)
	if row.count() != 2 {
		t.Errorf("count = %d, want 2", row.count())
	}
	want := []string{"PersistentVolumeClaim/default/data-db-0", "Pod/default/db-0"}
	if got := memberNames(row.members); !reflect.DeepEqual(got, want) {
		t.Errorf("members = %v, want %v", got, want)
	}
}

// COUNT is a count of RESOURCES, not of findings. Two findings on one pod that
// land in the same group (same category, same fingerprint) are one member — the
// fan-out is "how many things are affected".
func TestGroupDedupesMembersOnTheSameResource(t *testing.T) {
	deploy := healthyDeployment("default", "web")
	pod := crashingPod("default", "web-aaaaa")
	// Same category and fingerprint, different reasons: one poll caught the pod
	// mid-flap and reported both tokens.
	first := plugin.Finding{Severity: plugin.Error, Category: plugin.CategoryCrashLoop, Reason: "CrashLoopBackOff"}
	second := plugin.Finding{Severity: plugin.Error, Category: plugin.CategoryCrashLoop, Reason: "Error"}

	row := onlyRow(t, group([]collected{
		ownedItem(first, testPodsGVR, pod, testDeploymentsGVR, "Deployment", deploy),
		ownedItem(second, testPodsGVR, pod, testDeploymentsGVR, "Deployment", deploy),
	}))
	if row.count() != 1 {
		t.Errorf("count = %d, want 1 (two findings, one resource)", row.count())
	}
}

// Members are sorted by (namespace, name, kind). The sort is what makes the
// stored list — and Describe.s printed prefix of it — stable between polls.
func TestGroupMembersAreSorted(t *testing.T) {
	deploy := healthyDeployment("default", "web")
	// Deliberately out of order on every key, including two members that differ
	// only in kind.
	items := []collected{
		ownedItem(unknownFinding, testPodsGVR, crashingPod("default", "b"), testDeploymentsGVR, "Deployment", deploy),
		ownedItem(unknownFinding, testPodsGVR, crashingPod("other", "a"), testDeploymentsGVR, "Deployment", deploy),
		ownedItem(unknownFinding, testPodsGVR, crashingPod("default", "a"), testDeploymentsGVR, "Deployment", deploy),
		ownedItem(unknownFinding, testPVCsGVR, lostPVC("default", "a"), testDeploymentsGVR, "Deployment", deploy),
	}

	row := onlyRow(t, group(items))
	want := []string{
		"PersistentVolumeClaim/default/a",
		"Pod/default/a",
		"Pod/default/b",
		"Pod/other/a",
	}
	if got := memberNames(row.members); !reflect.DeepEqual(got, want) {
		t.Errorf("members = %v, want %v", got, want)
	}
	// The GVR travels with the ref: DrillDown re-fetches each member live rather
	// than trusting the copy embedded in the row.
	if row.members[0].gvr != testPVCsGVR {
		t.Errorf("member gvr = %v, want %v", row.members[0].gvr, testPVCsGVR)
	}
}

// A store-cached object is not guaranteed to carry a kind, and a blank one would
// make the member sort non-total (and Describe print "/default/api").
func TestGroupMemberKindFallsBackToTheGVRResource(t *testing.T) {
	deploy := healthyDeployment("default", "web")
	pod := crashingPod("default", "web-aaaaa")
	delete(pod.Object, "kind")

	row := onlyRow(t, group([]collected{
		ownedItem(crashFinding, testPodsGVR, pod, testDeploymentsGVR, "Deployment", deploy),
	}))
	if got := memberNames(row.members); !reflect.DeepEqual(got, []string{"pods/default/web-aaaaa"}) {
		t.Errorf("members = %v, want the GVR resource as the kind", got)
	}
}

// Representative selection must be a TOTAL order. A comparator with ties makes the
// displayed REASON/MESSAGE flicker between polls as map iteration reshuffles the
// input — far more visible in a TUI, which redraws in place, than in a web app.
func TestGroupRepresentativeIsATotalOrder(t *testing.T) {
	deploy := healthyDeployment("default", "web")
	pods := []*unstructured.Unstructured{
		crashingPod("default", "web-aaaaa"),
		crashingPod("default", "web-bbbbb"),
		crashingPod("default", "web-ccccc"),
	}
	// Same category and fingerprint, so all three fold into one row; different
	// severities and reasons, so exactly one of them can be the representative.
	findings := []plugin.Finding{
		{Severity: plugin.Warning, Category: plugin.CategoryCrashLoop, Reason: "Error", Message: "back-off 10s"},
		{Severity: plugin.Error, Category: plugin.CategoryCrashLoop, Reason: "CrashLoopBackOff", Message: "back-off 5m0s"},
		{Severity: plugin.Error, Category: plugin.CategoryCrashLoop, Reason: "CrashLoopBackOff", Message: "back-off 1m0s"},
	}
	build := func(order []int) []collected {
		out := make([]collected, 0, len(order))
		for _, i := range order {
			out = append(out, ownedItem(findings[i], testPodsGVR, pods[i], testDeploymentsGVR, "Deployment", deploy))
		}
		return out
	}

	first := group(build([]int{0, 1, 2}))
	for _, order := range [][]int{{2, 1, 0}, {1, 0, 2}} {
		if got := group(build(order)); !reflect.DeepEqual(got, first) {
			t.Fatalf("input order %v produced different rows:\n got %+v\nwant %+v", order, got, first)
		}
	}
	// Severity wins first, then the lexicographic tail: of the two Errors,
	// web-bbbbb sorts before web-ccccc.
	row := onlyRow(t, first)
	if row.severity != plugin.Error || row.reason != "CrashLoopBackOff" || row.message != "back-off 5m0s" {
		t.Errorf("representative = %v/%q/%q, want Error/CrashLoopBackOff/\"back-off 5m0s\"",
			row.severity, row.reason, row.message)
	}
}

// betterRepresentative is asserted directly as well, because the fold only ever
// exercises the branches its fixtures happen to reach, and a comparator that
// falls through to `return false` for two distinct inputs is not total.
func TestBetterRepresentativeIsAntisymmetric(t *testing.T) {
	deploy := healthyDeployment("default", "web")
	item := func(f plugin.Finding, gvr schema.GroupVersionResource, member *unstructured.Unstructured) collected {
		return ownedItem(f, gvr, member, testDeploymentsGVR, "Deployment", deploy)
	}
	warn := plugin.Finding{Severity: plugin.Warning, Category: plugin.CategoryCrashLoop, Reason: "Error"}
	bad := plugin.Finding{Severity: plugin.Error, Category: plugin.CategoryCrashLoop, Reason: "Error"}

	cases := []struct {
		name    string
		a, b    collected
		aWins   bool
		ordered bool // false ⇒ a and b are interchangeable
	}{
		{"severity beats everything", item(bad, testPodsGVR, crashingPod("default", "zzz")), item(warn, testPodsGVR, crashingPod("default", "aaa")), true, true},
		{"api group", item(warn, testPVCsGVR, lostPVC("default", "a")), item(warn, testDaemonSetsGVR, degradedDaemonSet("default", "a")), true, true},
		{"kind", item(warn, testPVCsGVR, lostPVC("default", "a")), item(warn, testPodsGVR, crashingPod("default", "a")), true, true},
		{"namespace", item(warn, testPodsGVR, crashingPod("default", "z")), item(warn, testPodsGVR, crashingPod("other", "a")), true, true},
		{"name", item(warn, testPodsGVR, crashingPod("default", "a")), item(warn, testPodsGVR, crashingPod("default", "b")), true, true},
		{"reason", item(plugin.Finding{Severity: plugin.Warning, Reason: "A"}, testPodsGVR, crashingPod("default", "a")),
			item(plugin.Finding{Severity: plugin.Warning, Reason: "B"}, testPodsGVR, crashingPod("default", "a")), true, true},
		{"message", item(plugin.Finding{Severity: plugin.Warning, Reason: "A", Message: "a"}, testPodsGVR, crashingPod("default", "a")),
			item(plugin.Finding{Severity: plugin.Warning, Reason: "A", Message: "b"}, testPodsGVR, crashingPod("default", "a")), true, true},
		{"identical", item(warn, testPodsGVR, crashingPod("default", "a")), item(warn, testPodsGVR, crashingPod("default", "a")), false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := betterRepresentative(tc.a, tc.b); got != tc.aWins {
				t.Errorf("betterRepresentative(a, b) = %v, want %v", got, tc.aWins)
			}
			// Antisymmetry: at most one direction may win, and for ordered pairs
			// exactly one must.
			if got := betterRepresentative(tc.b, tc.a); got != (tc.ordered && !tc.aWins) {
				t.Errorf("betterRepresentative(b, a) = %v, want %v", got, tc.ordered && !tc.aWins)
			}
		})
	}
}

// group is a pure function over collect's output, and collect's "scanned nothing"
// answer is an empty slice. Rows must come back empty and non-nil so ObjectsFor's
// nil-vs-empty contract survives the pipeline.
func TestGroupEmptyInput(t *testing.T) {
	for _, in := range [][]collected{nil, {}} {
		if got := group(in); got == nil || len(got) != 0 {
			t.Errorf("group(%v) = %v, want an empty non-nil slice", in, got)
		}
	}
}
