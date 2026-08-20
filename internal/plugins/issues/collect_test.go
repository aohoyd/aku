package issues

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/aohoyd/aku/internal/k8s"
	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugin/plugintest"
	"github.com/aohoyd/aku/internal/plugins/pods"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// The three subscribe-only kinds, again as literals rather than read off the
// scan table (see the note on the scanned GVRs in scan_test.go).
var (
	testConfigMapsGVR      = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	testSecretsGVR         = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}
	testServiceAccountsGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "serviceaccounts"}
	testReplicaSetsGVR     = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
)

// detectorPlugin is a ResourcePlugin with a Detector and NO health interfaces:
// the shape the services plugin will take, and the case that proves collect does
// not require the health pair.
type detectorPlugin struct {
	barePlugin
	findings []plugin.Finding
	calls    int
}

func (d *detectorPlugin) Detect(_ plugin.Cluster, _ *unstructured.Unstructured) []plugin.Finding {
	d.calls++
	return d.findings
}

// reporterReasonerPlugin has the health pair but no HealthCategorizer — the
// shape every scanned plugin had before task 2, and the one CategoryUnknown
// exists for. It reports every object as broken, so the fixture it runs on need
// not be.
type reporterReasonerPlugin struct {
	barePlugin
}

func (r *reporterReasonerPlugin) RowHealth(_ *unstructured.Unstructured) plugin.Health {
	return plugin.Warning
}
func (r *reporterReasonerPlugin) HealthReason(_ *unstructured.Unstructured) string {
	return "Suspicious"
}

// podsWithDetector is the real pods plugin (health pair + HealthCategory) with a
// Detector bolted on — the pods plugin exactly as task 11 will leave it. It
// exists to pin the precedence rule: a Detector APPENDS to RowHealth, it does not
// replace it.
type podsWithDetector struct {
	*pods.Plugin
	findings []plugin.Finding
}

func (p *podsWithDetector) Detect(_ plugin.Cluster, _ *unstructured.Unstructured) []plugin.Finding {
	return p.findings
}

func podsWithFindings(t *testing.T, findings ...plugin.Finding) *podsWithDetector {
	t.Helper()
	base, ok := pods.New().(*pods.Plugin)
	if !ok {
		t.Fatalf("pods.New() is not a *pods.Plugin")
	}
	return &podsWithDetector{Plugin: base, findings: findings}
}

// missingSecret is a representative detector finding: replica-invariant message,
// its own fingerprint, a category no health path can produce.
var missingSecret = plugin.Finding{
	Severity:    plugin.Warning,
	Category:    plugin.CategoryMissingConfigRef,
	Reason:      "MissingSecret",
	Message:     `imagePullSecret "regcred" not found`,
	Fingerprint: "MissingSecret|regcred",
}

// collectedFindings flattens the findings out of a collect result, in order.
func collectedFindings(items []collected) []plugin.Finding {
	out := make([]plugin.Finding, 0, len(items))
	for _, c := range items {
		out = append(out, c.finding)
	}
	return out
}

// withUID stamps a uid, which the owner walk cross-checks and the collect memo
// keys on.
func withUID(obj *unstructured.Unstructured, uid string) *unstructured.Unstructured {
	_ = unstructured.SetNestedField(obj.Object, uid, "metadata", "uid")
	return obj
}

// withOwner appends a controller ownerReference.
func withOwner(obj *unstructured.Unstructured, apiVersion, kind, name, uid string) *unstructured.Unstructured {
	_ = unstructured.SetNestedSlice(obj.Object, []any{map[string]any{
		"apiVersion": apiVersion,
		"kind":       kind,
		"name":       name,
		"uid":        uid,
		"controller": true,
	}}, "metadata", "ownerReferences")
	return obj
}

// replicaSet is an intermediate owner hop: no plugin is registered for
// replicasets in these tests, so the walk passes through it to the Deployment.
func replicaSet(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "ReplicaSet", "metadata": objMeta(ns, name),
	}}
}

// countOwnerWalks wraps the real owner walk in a counter, so a test can assert
// how many times a scan pays for it while still exercising the production
// resolution path (a stub that returns a fixed pair would make the memo look
// correct no matter what it caches).
func countOwnerWalks(t *testing.T) *int {
	t.Helper()
	calls := 0
	original := findTopOwner
	findTopOwner = func(cl plugin.Cluster, obj *unstructured.Unstructured) (plugin.ResourcePlugin, *unstructured.Unstructured) {
		calls++
		return original(cl, obj)
	}
	t.Cleanup(func() { findTopOwner = original })
	return &calls
}

// ownerAwareCluster wires a discovery index covering the owner chain, without
// which FindTopOwner cannot resolve a single hop (and every subject collapses
// back onto the member).
func ownerAwareCluster(store *k8s.Store) plugin.Cluster {
	disc := k8s.NewDiscovery()
	disc.Populate([]k8s.APIResource{
		{Name: "pods", APIVersion: "v1", Version: "v1", Kind: "Pod", Namespaced: true, GVR: testPodsGVR},
		{Name: "replicasets", APIVersion: "apps/v1", Group: "apps", Version: "v1", Kind: "ReplicaSet", Namespaced: true, GVR: testReplicaSetsGVR},
		{Name: "deployments", APIVersion: "apps/v1", Group: "apps", Version: "v1", Kind: "Deployment", Namespaced: true, GVR: testDeploymentsGVR},
	})
	return plugintest.NewFakeClusterWithDiscovery(store, disc)
}

// A plain health-reporting kind yields exactly one finding, whose category comes
// from the plugin's HealthCategory — never from a map in this package.
func TestCollectSynthesisesOneFindingFromHealth(t *testing.T) {
	registerKinds(t, allKinds()...)

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", crashingPod("default", "api"))

	got := collect(plugintest.NewFakeCluster(store), "default")
	if len(got) != 1 {
		t.Fatalf("collect() returned %d items, want 1", len(got))
	}
	// Message is deliberately empty on the health-synthesis path: REASON already
	// carries the whole signal, and MESSAGE exists for detector findings that must
	// name the object that is missing.
	want := plugin.Finding{
		Severity: plugin.Error,
		Category: plugin.CategoryCrashLoop,
		Reason:   "CrashLoopBackOff",
	}
	if got[0].finding != want {
		t.Errorf("finding = %+v, want %+v", got[0].finding, want)
	}
	if got[0].memberGVR != testPodsGVR {
		t.Errorf("memberGVR = %v, want %v", got[0].memberGVR, testPodsGVR)
	}
}

// A kind whose plugin implements no HealthCategorizer still produces findings —
// they are classified CategoryUnknown rather than dropped.
func TestCollectUncategorisedHealthFindingIsUnknown(t *testing.T) {
	registerKinds(t, &reporterReasonerPlugin{barePlugin: barePlugin{gvr: testPodsGVR}})

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", healthyPod("default", "api"))

	got := collect(plugintest.NewFakeCluster(store), "default")
	if len(got) != 1 {
		t.Fatalf("collect() returned %d items, want 1", len(got))
	}
	if got[0].finding.Category != plugin.CategoryUnknown {
		t.Errorf("category = %q, want %q", got[0].finding.Category, plugin.CategoryUnknown)
	}
}

// emptyCategorizerPlugin implements HealthCategorizer but classifies nothing —
// the "my reason vocabulary is open-ended and this token is not in it" answer.
// It must land in the queue as Unknown, not vanish.
type emptyCategorizerPlugin struct {
	reporterReasonerPlugin
}

func (e *emptyCategorizerPlugin) HealthCategory(_ *unstructured.Unstructured) plugin.Category {
	return ""
}

func TestCollectEmptyHealthCategoryIsUnknown(t *testing.T) {
	registerKinds(t, &emptyCategorizerPlugin{reporterReasonerPlugin{barePlugin{gvr: testPodsGVR}}})

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", healthyPod("default", "api"))

	got := collect(plugintest.NewFakeCluster(store), "default")
	if len(got) != 1 {
		t.Fatalf("collect() returned %d items, want 1", len(got))
	}
	if got[0].finding.Category != plugin.CategoryUnknown {
		t.Errorf("category = %q, want %q", got[0].finding.Category, plugin.CategoryUnknown)
	}
}

// A Detector-only kind (no RowHealth at all — the shape services takes in task
// 12) contributes one item per returned Finding.
func TestCollectDetectorYieldsOneItemPerFinding(t *testing.T) {
	second := plugin.Finding{Severity: plugin.Error, Category: plugin.CategoryMissingConfigRef, Reason: "MissingConfigMap"}
	det := &detectorPlugin{barePlugin: barePlugin{gvr: testPodsGVR}, findings: []plugin.Finding{missingSecret, second}}
	registerKinds(t, det)

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", healthyPod("default", "api"))

	got := collect(plugintest.NewFakeCluster(store), "default")
	if want := []plugin.Finding{missingSecret, second}; !slices.Equal(collectedFindings(got), want) {
		t.Fatalf("findings = %+v, want %+v", collectedFindings(got), want)
	}
	if det.calls != 1 {
		t.Errorf("Detect called %d times for one object, want 1", det.calls)
	}
}

// THE precedence rule (plan-review correction 1): a Detector APPENDS to
// RowHealth. A crashlooping pod that also has a dangling reference is two
// findings, not one — the fixture task 8's dedupe pass is built on, and the
// property that keeps every crashloop row alive once pods gain Detect.
func TestCollectHealthAndDetectorBothContribute(t *testing.T) {
	registerKinds(t, podsWithFindings(t, missingSecret))

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", crashingPod("default", "api"))

	got := collect(plugintest.NewFakeCluster(store), "default")
	if len(got) != 2 {
		t.Fatalf("collect() returned %d items, want 2 (%+v)", len(got), collectedFindings(got))
	}
	// The health finding comes first, the detector's after it.
	if got[0].finding.Category != plugin.CategoryCrashLoop {
		t.Errorf("first finding = %+v, want the crashloop health finding", got[0].finding)
	}
	if got[1].finding != missingSecret {
		t.Errorf("second finding = %+v, want %+v", got[1].finding, missingSecret)
	}
	// Both are about the same member, so the fold can collapse them onto one subject.
	if got[0].member != got[1].member {
		t.Error("the two findings do not share a member object")
	}
}

// Finding.Valid checks severity only, and collect must actually call it: Healthy
// is the zero value, so a detector that forgets a switch branch emits one.
func TestCollectDropsInvalidDetectorFindings(t *testing.T) {
	healthy := plugin.Finding{Severity: plugin.Healthy, Category: plugin.CategoryMissingConfigRef, Reason: "NotAProblem"}
	det := &detectorPlugin{barePlugin: barePlugin{gvr: testPodsGVR}, findings: []plugin.Finding{healthy, missingSecret}}
	registerKinds(t, det)

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", healthyPod("default", "api"))

	got := collect(plugintest.NewFakeCluster(store), "default")
	if want := []plugin.Finding{missingSecret}; !slices.Equal(collectedFindings(got), want) {
		t.Errorf("findings = %+v, want %+v (the Healthy finding must be dropped)", collectedFindings(got), want)
	}
}

// The other half of Valid's contract: an empty Category is a recoverable
// omission, so the finding is kept and defaulted rather than dropped — losing a
// real problem over a classification gap is the worse failure.
func TestCollectDefaultsEmptyCategoryToUnknown(t *testing.T) {
	uncategorised := plugin.Finding{Severity: plugin.Error, Reason: "SomethingBroke"}
	det := &detectorPlugin{barePlugin: barePlugin{gvr: testPodsGVR}, findings: []plugin.Finding{uncategorised}}
	registerKinds(t, det)

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", healthyPod("default", "api"))

	got := collect(plugintest.NewFakeCluster(store), "default")
	if len(got) != 1 {
		t.Fatalf("collect() returned %d items, want 1", len(got))
	}
	if got[0].finding.Category != plugin.CategoryUnknown {
		t.Errorf("category = %q, want %q", got[0].finding.Category, plugin.CategoryUnknown)
	}
	if got[0].finding.Reason != "SomethingBroke" {
		t.Errorf("reason = %q, want it preserved", got[0].finding.Reason)
	}
}

// A healthy object whose detector finds nothing contributes nothing at all.
func TestCollectHealthyObjectYieldsNothing(t *testing.T) {
	registerKinds(t, podsWithFindings(t))

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", healthyPod("default", "api"))

	if got := collect(plugintest.NewFakeCluster(store), "default"); len(got) != 0 {
		t.Fatalf("collect() returned %d items for a healthy pod, want 0 (%+v)", len(got), collectedFindings(got))
	}
}

// Subscribe-only kinds exist to make RefExists' coverage gate answerable: their
// buckets must be watched, but they are never classified and contribute nothing.
func TestCollectSubscribeOnlyKindsContributeNoFindings(t *testing.T) {
	registerKinds(t, allKinds()...)

	cm := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": objMeta("default", "app-config"),
	}}
	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testConfigMapsGVR, "default", cm)
	store.CacheUpsert(testSecretsGVR, "default", cm)
	store.CacheUpsert(testPodsGVR, "default", crashingPod("default", "api"))

	got := collect(plugintest.NewFakeCluster(store), "default")
	if len(got) != 1 {
		t.Fatalf("collect() returned %d items, want 1 (only the crashing pod) (%+v)", len(got), collectedFindings(got))
	}
	if got[0].memberGVR != testPodsGVR {
		t.Errorf("item memberGVR = %v, want %v", got[0].memberGVR, testPodsGVR)
	}
}

// Plan-review correction 2, and the whole reason subscribeOnly exists: adding a
// kind to the scan table does NOT subscribe it, because classifier resolution
// runs first and `continue`s. ConfigMaps/Secrets/ServiceAccounts implement
// neither health interface and have no plugin registered here at all, so if the
// subscribeOnly branch were placed after that resolution their informers would
// never start and every reference lookup would be unverifiable.
func TestCollectSubscribesRefTargetKindsBeforeClassifierResolution(t *testing.T) {
	registerKinds(t, allKinds()...) // deliberately no configmaps/secrets/serviceaccounts plugin
	store := fakeDynamicStore(t)

	collect(plugintest.NewFakeCluster(store), "default")

	wantSubscribed(t, store, map[schema.GroupVersionResource]string{
		testConfigMapsGVR:      "default",
		testSecretsGVR:         "default",
		testServiceAccountsGVR: "default",
	}, nil)
}

// The owner collapse: a pod-level finding is attributed to the Deployment two
// hops up, so one bad reference on a 20-replica Deployment is one row.
func TestCollectSubjectIsOwnerCollapsed(t *testing.T) {
	registerKinds(t, allKinds()...) // no replicasets plugin: the RS is an intermediate hop

	deploy := withUID(healthyDeployment("default", "web"), "deploy-uid")
	rs := withOwner(withUID(&unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "ReplicaSet", "metadata": objMeta("default", "web-7d9c8"),
	}}, "rs-uid"), "apps/v1", "Deployment", "web", "deploy-uid")
	pod := withOwner(withUID(crashingPod("default", "web-7d9c8-aaaaa"), "pod-uid"),
		"apps/v1", "ReplicaSet", "web-7d9c8", "rs-uid")

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", pod)
	store.CacheUpsert(testReplicaSetsGVR, "default", rs)
	store.CacheUpsert(testDeploymentsGVR, "default", deploy)

	got := collect(ownerAwareCluster(store), "default")
	if len(got) != 1 {
		t.Fatalf("collect() returned %d items, want 1 (%+v)", len(got), collectedFindings(got))
	}
	c := got[0]
	// The member is still the pod — DrillDown must reach it — while the subject
	// (what identity and the fold key on) is the Deployment.
	if c.member.GetName() != "web-7d9c8-aaaaa" {
		t.Errorf("member = %q, want the pod", c.member.GetName())
	}
	if c.subject.GetName() != "web" {
		t.Errorf("subject = %q, want the Deployment %q", c.subject.GetName(), "web")
	}
	if c.subjectGVR != testDeploymentsGVR {
		t.Errorf("subjectGVR = %v, want %v", c.subjectGVR, testDeploymentsGVR)
	}
	if c.subjectKind != "Deployment" {
		t.Errorf("subjectKind = %q, want %q", c.subjectKind, "Deployment")
	}
}

// A standalone pod owns its own problem: subject == member, and the kind comes
// from the static scan table rather than obj.GetKind() (a store-cached object is
// not guaranteed to carry one, and an empty kind corrupts the row name).
func TestCollectStandalonePodIsItsOwnSubject(t *testing.T) {
	registerKinds(t, allKinds()...)

	pod := crashingPod("default", "api")
	delete(pod.Object, "kind")

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", pod)

	got := collect(ownerAwareCluster(store), "default")
	if len(got) != 1 {
		t.Fatalf("collect() returned %d items, want 1", len(got))
	}
	c := got[0]
	if c.subject != c.member {
		t.Errorf("subject %v is not the member %v", c.subject, c.member)
	}
	if c.subjectGVR != testPodsGVR {
		t.Errorf("subjectGVR = %v, want %v", c.subjectGVR, testPodsGVR)
	}
	if c.subjectKind != "Pod" {
		t.Errorf("subjectKind = %q, want %q (from the scan table, not obj.GetKind())", c.subjectKind, "Pod")
	}
}

// stubOwner returns a fixed (plugin, object) pair from the owner walk, so the
// subject-kind resolution can be tested without staging a whole owner chain and
// a discovery index that must agree with it.
func stubOwner(t *testing.T, p plugin.ResourcePlugin, obj *unstructured.Unstructured) {
	t.Helper()
	original := findTopOwner
	findTopOwner = func(_ plugin.Cluster, _ *unstructured.Unstructured) (plugin.ResourcePlugin, *unstructured.Unstructured) {
		return p, obj
	}
	t.Cleanup(func() { findTopOwner = original })
}

// Discovery is the preferred source for a subject's Kind, but a cluster whose
// index has not landed yet still has the owner object itself.
func TestCollectSubjectKindFallsBackToTheOwnerObject(t *testing.T) {
	registerKinds(t, allKinds()...)

	owner := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment", "metadata": objMeta("default", "web"),
	}}
	stubOwner(t, &barePlugin{gvr: testDeploymentsGVR}, owner)

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", crashingPod("default", "web-aaaaa"))

	// No discovery on this cluster, so KindForGVR cannot answer.
	got := collect(plugintest.NewFakeCluster(store), "default")
	if len(got) != 1 {
		t.Fatalf("collect() returned %d items, want 1", len(got))
	}
	if got[0].subjectKind != "Deployment" {
		t.Errorf("subjectKind = %q, want %q", got[0].subjectKind, "Deployment")
	}
	if got[0].subject.GetName() != "web" {
		t.Errorf("subject = %q, want the owner", got[0].subject.GetName())
	}
}

// An owner nobody can name would produce a row name like ".default.web", and the
// row name is the entire drill-down contract — so the subject degrades to the
// member, which the scan table can always name.
func TestCollectFallsBackToMemberWhenOwnerKindIsUnnameable(t *testing.T) {
	registerKinds(t, allKinds()...)

	owner := &unstructured.Unstructured{Object: map[string]any{"metadata": objMeta("default", "web")}}
	stubOwner(t, &barePlugin{gvr: testDeploymentsGVR}, owner)

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", crashingPod("default", "web-aaaaa"))

	got := collect(plugintest.NewFakeCluster(store), "default")
	if len(got) != 1 {
		t.Fatalf("collect() returned %d items, want 1", len(got))
	}
	if got[0].subject != got[0].member {
		t.Errorf("subject = %q, want the member (the owner has no nameable kind)", got[0].subject.GetName())
	}
	if got[0].subjectKind != "Pod" || got[0].subjectGVR != testPodsGVR {
		t.Errorf("subject = %q/%v, want Pod/%v", got[0].subjectKind, got[0].subjectGVR, testPodsGVR)
	}
}

// The owner walk subscribes buckets and reads the store on every hop, and it
// runs on every informer tick, so resolving it once per finding would multiply
// that cost by the number of findings on the object. collect enforces that
// structurally — it resolves after an object's findings are known, once for all
// of them — so three findings on one pod are still one walk.
func TestCollectMemoisesOwnerLookupPerMember(t *testing.T) {
	registerKinds(t, podsWithFindings(t, missingSecret,
		plugin.Finding{Severity: plugin.Error, Category: plugin.CategoryMissingConfigRef, Reason: "MissingConfigMap"}))

	calls := map[string]int{}
	original := findTopOwner
	findTopOwner = func(_ plugin.Cluster, obj *unstructured.Unstructured) (plugin.ResourcePlugin, *unstructured.Unstructured) {
		calls[obj.GetName()]++
		return nil, nil
	}
	t.Cleanup(func() { findTopOwner = original })

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", withUID(crashingPod("default", "api"), "api-uid"))
	store.CacheUpsert(testPodsGVR, "default", withUID(crashingPod("default", "web"), "web-uid"))

	// Three findings per pod (one health + two detector), six items in total.
	if got := collect(plugintest.NewFakeCluster(store), "default"); len(got) != 6 {
		t.Fatalf("collect() returned %d items, want 6", len(got))
	}
	want := map[string]int{"api": 1, "web": 1}
	for name, wantCalls := range want {
		if calls[name] != wantCalls {
			t.Errorf("FindTopOwner called %d times for %q, want %d", calls[name], name, wantCalls)
		}
	}
	if len(calls) != len(want) {
		t.Errorf("FindTopOwner called for %v, want exactly %v", calls, want)
	}
}

// THE property the memo exists for, and the one a member-keyed cache cannot
// have: collect visits each member exactly once, so keying on the member makes
// the cache write-only. Fifty pods of one ReplicaSet share one direct owner and
// therefore one top owner, so the scan must pay for exactly ONE multi-hop walk —
// not fifty, each of which subscribes and reads a bucket per hop on every
// informer tick.
func TestCollectResolvesOneOwnerWalkForFiftySiblings(t *testing.T) {
	registerKinds(t, allKinds()...) // no replicasets plugin: the RS is an intermediate hop

	deploy := withUID(healthyDeployment("default", "web"), "deploy-uid")
	rs := withOwner(withUID(replicaSet("default", "web-7d9c8"), "rs-uid"),
		"apps/v1", "Deployment", "web", "deploy-uid")

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testReplicaSetsGVR, "default", rs)
	store.CacheUpsert(testDeploymentsGVR, "default", deploy)
	for i := range 50 {
		pod := withOwner(withUID(crashingPod("default", fmt.Sprintf("web-7d9c8-%02d", i)), fmt.Sprintf("pod-uid-%02d", i)),
			"apps/v1", "ReplicaSet", "web-7d9c8", "rs-uid")
		store.CacheUpsert(testPodsGVR, "default", pod)
	}

	calls := countOwnerWalks(t)
	got := collect(ownerAwareCluster(store), "default")
	if len(got) != 50 {
		t.Fatalf("collect() returned %d items, want 50", len(got))
	}
	for _, c := range got {
		if c.subject.GetName() != "web" || c.subjectKind != "Deployment" {
			t.Fatalf("subject for %q = %q/%q, want web/Deployment", c.member.GetName(), c.subject.GetName(), c.subjectKind)
		}
	}
	if *calls != 1 {
		t.Errorf("FindTopOwner called %d times for 50 pods of one ReplicaSet, want 1", *calls)
	}
}

// The other half of the key: siblings collapse, strangers do not. Two pods under
// two different ReplicaSets have two different subjects and must each pay for
// their own walk — a key coarse enough to make the previous test pass by
// accident (a per-scan singleton, say) would misattribute one of these.
func TestCollectResolvesOncePerDistinctOwner(t *testing.T) {
	registerKinds(t, allKinds()...)

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testDeploymentsGVR, "default", withUID(healthyDeployment("default", "web"), "web-deploy-uid"))
	store.CacheUpsert(testDeploymentsGVR, "default", withUID(healthyDeployment("default", "api"), "api-deploy-uid"))
	store.CacheUpsert(testReplicaSetsGVR, "default", withOwner(withUID(replicaSet("default", "web-rs"), "web-rs-uid"),
		"apps/v1", "Deployment", "web", "web-deploy-uid"))
	store.CacheUpsert(testReplicaSetsGVR, "default", withOwner(withUID(replicaSet("default", "api-rs"), "api-rs-uid"),
		"apps/v1", "Deployment", "api", "api-deploy-uid"))
	store.CacheUpsert(testPodsGVR, "default", withOwner(withUID(crashingPod("default", "web-rs-aaaaa"), "web-pod-uid"),
		"apps/v1", "ReplicaSet", "web-rs", "web-rs-uid"))
	store.CacheUpsert(testPodsGVR, "default", withOwner(withUID(crashingPod("default", "api-rs-bbbbb"), "api-pod-uid"),
		"apps/v1", "ReplicaSet", "api-rs", "api-rs-uid"))

	calls := countOwnerWalks(t)
	got := collect(ownerAwareCluster(store), "default")
	if len(got) != 2 {
		t.Fatalf("collect() returned %d items, want 2", len(got))
	}
	if want := map[string]string{"web-rs-aaaaa": "web", "api-rs-bbbbb": "api"}; !subjectsMatch(got, want) {
		t.Errorf("subjects = %v, want %v", subjectNames(got), want)
	}
	if *calls != 2 {
		t.Errorf("FindTopOwner called %d times for two distinct owners, want 2", *calls)
	}
}

// Ownerless members are their own subject, and an owner-keyed memo must not give
// them a shared slot: they have no owner to key on, so the second one would
// otherwise inherit the first as its subject. Asserting the SUBJECTS, not just
// the call count, is the point — a shared slot is invisible in the count.
func TestCollectOwnerlessMembersAreEachTheirOwnSubject(t *testing.T) {
	registerKinds(t, allKinds()...)

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", withUID(crashingPod("default", "api"), "api-uid"))
	store.CacheUpsert(testPodsGVR, "default", withUID(crashingPod("default", "web"), "web-uid"))

	got := collect(ownerAwareCluster(store), "default")
	if len(got) != 2 {
		t.Fatalf("collect() returned %d items, want 2", len(got))
	}
	for _, c := range got {
		if c.subject != c.member {
			t.Errorf("subject of %q is %q, want the member itself", c.member.GetName(), c.subject.GetName())
		}
	}
}

// An ownerReference is not guaranteed to carry a uid (fixtures and hand-written
// manifests routinely omit it), so the key falls back to a composite. A blank
// key would collapse every uid-less-owner member in the scan onto whichever
// subject resolved first — here, both pods would be attributed to one Deployment.
func TestCollectOwnerRefsWithoutUIDsDoNotCollide(t *testing.T) {
	registerKinds(t, allKinds()...)

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testDeploymentsGVR, "default", withUID(healthyDeployment("default", "web"), "web-deploy-uid"))
	store.CacheUpsert(testDeploymentsGVR, "default", withUID(healthyDeployment("default", "api"), "api-deploy-uid"))
	store.CacheUpsert(testReplicaSetsGVR, "default", withOwner(replicaSet("default", "web-rs"),
		"apps/v1", "Deployment", "web", "web-deploy-uid"))
	store.CacheUpsert(testReplicaSetsGVR, "default", withOwner(replicaSet("default", "api-rs"),
		"apps/v1", "Deployment", "api", "api-deploy-uid"))
	// Distinct owner names, both with an EMPTY owner uid.
	store.CacheUpsert(testPodsGVR, "default", withOwner(withUID(crashingPod("default", "web-rs-aaaaa"), "web-pod-uid"),
		"apps/v1", "ReplicaSet", "web-rs", ""))
	store.CacheUpsert(testPodsGVR, "default", withOwner(withUID(crashingPod("default", "api-rs-bbbbb"), "api-pod-uid"),
		"apps/v1", "ReplicaSet", "api-rs", ""))

	got := collect(ownerAwareCluster(store), "default")
	if len(got) != 2 {
		t.Fatalf("collect() returned %d items, want 2", len(got))
	}
	if want := map[string]string{"web-rs-aaaaa": "web", "api-rs-bbbbb": "api"}; !subjectsMatch(got, want) {
		t.Errorf("subjects = %v, want %v (uid-less ownerRefs must not share a memo key)", subjectNames(got), want)
	}
}

// The negative cache entry, which is where an owner-keyed memo is easiest to get
// wrong: two siblings share a key, the walk resolves nothing for the first (no
// discovery here, so FindTopOwner gives up immediately), and caching that
// fallback verbatim would hand the SECOND pod the FIRST pod as its subject. Each
// must still be its own subject — while the walk is still paid for only once.
func TestCollectSiblingsWithUnresolvableOwnerAreEachTheirOwnSubject(t *testing.T) {
	registerKinds(t, allKinds()...)

	store := k8s.NewStore(nil, "test", nil)
	for _, name := range []string{"web-rs-aaaaa", "web-rs-bbbbb"} {
		store.CacheUpsert(testPodsGVR, "default", withOwner(withUID(crashingPod("default", name), name+"-uid"),
			"apps/v1", "ReplicaSet", "web-rs", "rs-uid"))
	}

	calls := countOwnerWalks(t)
	got := collect(plugintest.NewFakeCluster(store), "default") // no discovery: the walk resolves nothing
	if len(got) != 2 {
		t.Fatalf("collect() returned %d items, want 2", len(got))
	}
	for _, c := range got {
		if c.subject != c.member {
			t.Errorf("subject of %q is %q, want the member itself", c.member.GetName(), c.subject.GetName())
		}
		if c.subjectKind != "Pod" || c.subjectGVR != testPodsGVR {
			t.Errorf("subject of %q = %q/%v, want Pod/%v", c.member.GetName(), c.subjectKind, c.subjectGVR, testPodsGVR)
		}
	}
	if *calls != 1 {
		t.Errorf("FindTopOwner called %d times for two siblings, want 1", *calls)
	}
}

// subjectNames maps each member name to its subject's name.
func subjectNames(items []collected) map[string]string {
	out := map[string]string{}
	for _, c := range items {
		out[c.member.GetName()] = c.subject.GetName()
	}
	return out
}

func subjectsMatch(items []collected, want map[string]string) bool {
	return maps.Equal(subjectNames(items), want)
}

// Objects with no uid must not collapse into one memo entry: the fallback key is
// the member's identity, not the empty uid string.
func TestCollectMemoDistinguishesUIDLessMembers(t *testing.T) {
	registerKinds(t, allKinds()...)

	var seen []string
	original := findTopOwner
	findTopOwner = func(_ plugin.Cluster, obj *unstructured.Unstructured) (plugin.ResourcePlugin, *unstructured.Unstructured) {
		seen = append(seen, obj.GetNamespace()+"/"+obj.GetName())
		return nil, nil
	}
	t.Cleanup(func() { findTopOwner = original })

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "", crashingPod("default", "api")) // no uid
	store.CacheUpsert(testPodsGVR, "", crashingPod("other", "api"))   // same name, other namespace

	got := collect(plugintest.NewFakeCluster(store), "")
	if len(got) != 2 {
		t.Fatalf("collect() returned %d items, want 2", len(got))
	}
	slices.Sort(seen)
	if want := []string{"default/api", "other/api"}; !slices.Equal(seen, want) {
		t.Errorf("owner lookups = %v, want %v (uid-less members must not share a memo key)", seen, want)
	}
}

// The one deliberate divergence from RowHealth, carried into collect unchanged:
// a terminating pod is Error/Terminating and must still be skipped, or every
// rollout floods the queue.
func TestCollectSkipsTerminatingPods(t *testing.T) {
	registerKinds(t, allKinds()...)

	pod := crashingPod("default", "api")
	_ = unstructured.SetNestedField(pod.Object, "2026-08-17T11:00:00Z", "metadata", "deletionTimestamp")

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", pod)

	if got := collect(plugintest.NewFakeCluster(store), "default"); len(got) != 0 {
		t.Fatalf("terminating pod produced %d items, want 0", len(got))
	}
}

// A Detector must not resurrect a terminating pod either: the skip precedes both
// finding sources.
func TestCollectSkipsTerminatingPodsBeforeDetect(t *testing.T) {
	det := &detectorPlugin{barePlugin: barePlugin{gvr: testPodsGVR}, findings: []plugin.Finding{missingSecret}}
	registerKinds(t, det)

	pod := healthyPod("default", "api")
	_ = unstructured.SetNestedField(pod.Object, "2026-08-17T11:00:00Z", "metadata", "deletionTimestamp")

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testPodsGVR, "default", pod)

	if got := collect(plugintest.NewFakeCluster(store), "default"); len(got) != 0 {
		t.Fatalf("terminating pod produced %d items, want 0", len(got))
	}
	if det.calls != 0 {
		t.Errorf("Detect called %d times on a terminating pod, want 0", det.calls)
	}
}

// allNamespacesOnly is unchanged by the pipeline: a namespaced pane asks about
// one namespace, and nodes/PVCs do not answer it.
func TestCollectAllNamespacesOnlyKinds(t *testing.T) {
	registerKinds(t, allKinds()...)

	store := k8s.NewStore(nil, "test", nil)
	store.CacheUpsert(testNodesGVR, "", notReadyNode("node-1"))
	store.CacheUpsert(testPVCsGVR, "", lostPVC("default", "data"))

	if got := collect(plugintest.NewFakeCluster(store), "default"); len(got) != 0 {
		t.Fatalf("namespaced pane collected %d items from nodes/PVCs, want 0", len(got))
	}

	got := collect(plugintest.NewFakeCluster(store), "")
	if len(got) != 2 {
		t.Fatalf("all-namespaces pane collected %d items, want 2", len(got))
	}
	kinds := []string{}
	for _, c := range got {
		kinds = append(kinds, c.subjectKind)
	}
	slices.Sort(kinds)
	if want := []string{"Node", "PersistentVolumeClaim"}; !slices.Equal(kinds, want) {
		t.Errorf("subject kinds = %v, want %v", kinds, want)
	}
}

// cacheProbePlugin is a Detector-only kind that asks a whole-BUCKET question
// through plugin.CachedObjects — the read path every cross-object detector uses
// — and writes into that bucket on its first call only. The pod count it records
// per call is the only way to observe the scan's ScanCache from outside
// internal/plugin: a memo hit and a live re-read return the same objects unless
// the bucket moved underneath them.
type cacheProbePlugin struct {
	barePlugin
	store *k8s.Store
	// seen holds the number of pods observed, one entry per Detect call.
	seen []int
}

func (p *cacheProbePlugin) Detect(cl plugin.Cluster, _ *unstructured.Unstructured) []plugin.Finding {
	pods, _ := plugin.CachedObjects(cl, testPodsGVR, "default")
	p.seen = append(p.seen, len(pods))
	if len(p.seen) == 1 {
		p.store.CacheUpsert(testPodsGVR, "default", healthyPod("default", "written-mid-scan"))
	}
	return nil
}

// The ScanCache wiring itself: collect must DECORATE the cluster it hands to
// detectors, not merely be capable of it.
//
// Every other test of the cache builds the decorated cluster in its own body, so
// all of them pass with `plugin.WithScanCache` deleted from collect — the
// O(services × pods) re-List comes back and nothing in any row changes. This test
// observes the decoration through ObjectsFor instead: two Services in one scan
// ask the same bucket question, a pod is written into that bucket between them,
// and the second reader must still see the first one's snapshot.
//
// The second half pins the other direction: the cache is scan-SCOPED, so a later
// ObjectsFor sees the write. A cache hoisted to a package var would freeze the
// queue on the first tick's data for the rest of the session.
func TestObjectsForSharesOneBucketSnapshotPerScan(t *testing.T) {
	store := k8s.NewStore(nil, "test", nil)
	probe := &cacheProbePlugin{barePlugin: barePlugin{gvr: testServicesGVR}, store: store}
	registerKinds(t, probe)

	store.MarkSyncedForTest(testPodsGVR, "default")
	store.CacheUpsert(testPodsGVR, "default", healthyPod("default", "api"))
	store.CacheUpsert(testServicesGVR, "default", selectorService("default", "db-rw", map[string]any{"role": "primary"}))
	store.CacheUpsert(testServicesGVR, "default", selectorService("default", "db-ro", map[string]any{"role": "replica"}))

	cl := plugintest.NewFakeCluster(store)
	New().ObjectsFor(cl, "default")
	if want := []int{1, 1}; !slices.Equal(probe.seen, want) {
		t.Fatalf("pods seen per Detect = %v, want %v: both Services must answer from one bucket snapshot", probe.seen, want)
	}

	New().ObjectsFor(cl, "default")
	if want := []int{1, 1, 2, 2}; !slices.Equal(probe.seen, want) {
		t.Errorf("pods seen per Detect = %v, want %v: the next scan must see the write", probe.seen, want)
	}
}

// A degraded connection supplies no cluster (or no store): collect returns nil
// rather than panicking, and ObjectsFor's nil-vs-empty contract depends on it.
func TestCollectNilClusterAndStore(t *testing.T) {
	registerKinds(t, allKinds()...)

	if got := collect(nil, ""); got != nil {
		t.Errorf("collect(nil, \"\") = %+v, want nil", got)
	}
	if got := collect(plugintest.NewFakeCluster(nil), "default"); got != nil {
		t.Errorf("collect(storeless cluster) = %+v, want nil", got)
	}
}
