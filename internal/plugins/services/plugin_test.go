package services

import (
	"strings"
	"testing"

	"github.com/aohoyd/aku/internal/k8s"
	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugin/plugintest"
	"github.com/aohoyd/aku/internal/plugins/workload"
	"github.com/charmbracelet/x/ansi"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestServicePluginColumns(t *testing.T) {
	p := New()
	cols := p.Columns()
	if len(cols) != 6 {
		t.Fatalf("expected 6 columns, got %d", len(cols))
	}
}

func TestServicePluginRow(t *testing.T) {
	p := New()
	obj := makeService("my-svc", "ClusterIP", "10.0.0.1", "80/TCP")
	row := p.Row(obj)
	if row[0] != "my-svc" {
		t.Fatalf("expected 'my-svc', got '%s'", row[0])
	}
	if row[1] != "ClusterIP" {
		t.Fatalf("expected 'ClusterIP', got '%s'", row[1])
	}
}

func TestServicePluginName(t *testing.T) {
	p := New()
	if p.Name() != "services" {
		t.Fatalf("expected 'services', got '%s'", p.Name())
	}
}

func TestServicePluginDescribeDocument(t *testing.T) {
	p := New()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{
				"name":              "nginx-svc",
				"namespace":         "default",
				"creationTimestamp": "2026-02-24T10:00:00Z",
				"labels":            map[string]any{"app": "nginx"},
			},
			"spec": map[string]any{
				"type":            "ClusterIP",
				"clusterIP":       "10.96.0.1",
				"selector":        map[string]any{"app": "nginx"},
				"sessionAffinity": "None",
				"ports": []any{
					map[string]any{
						"port":       int64(80),
						"targetPort": int64(8080),
						"protocol":   "TCP",
					},
				},
			},
		},
	}

	c, err := p.Describe(t.Context(), obj)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.Display == "" {
		t.Fatal("display output should not be empty")
	}
	if stripped := ansi.Strip(c.Display); stripped != c.Raw {
		t.Errorf("strip invariant violated: ansi.Strip(c.Display) != raw\nstripped: %q\nraw:      %q", stripped, c.Raw)
	}

	checks := []string{
		"nginx-svc", "default", "ClusterIP", "10.96.0.1",
		"80/TCP", "8080",
		"app=nginx",
		"Session Affinity:", "None",
	}
	for _, want := range checks {
		if !strings.Contains(c.Raw, want) {
			t.Errorf("describe output should contain %q\n\nFull output:\n%s", want, c.Raw)
		}
	}
}

// --- plugin.Detector: the Service no-endpoints check -------------------------

const detectNS = "default"

// detectSelector is the selector every no-endpoints fixture uses, and the label
// set a matching pod carries.
var detectSelector = map[string]string{"app": "api"}

// selectorService builds a Service in detectNS. A nil selector produces a
// selectorless Service (the exempt shape); svcType and clusterIP are set
// verbatim so ExternalName and headless can be built from the same helper.
func selectorService(svcType, clusterIP string, selector map[string]string) *unstructured.Unstructured {
	spec := map[string]any{"type": svcType}
	if clusterIP != "" {
		spec["clusterIP"] = clusterIP
	}
	if selector != nil {
		spec["selector"] = toAnyMap(selector)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata":   map[string]any{"name": "api", "namespace": detectNS},
		"spec":       spec,
	}}
}

// apiService is the ordinary ClusterIP Service selecting app=api.
func apiService() *unstructured.Unstructured {
	return selectorService("ClusterIP", "10.0.0.1", detectSelector)
}

// selectedPod builds a Pod with the given labels and phase. ready is the literal
// status of its Ready condition; the empty string omits status.conditions
// entirely, which is what a pod that has not been probed yet looks like.
func selectedPod(name string, podLabels map[string]string, phase, ready string) *unstructured.Unstructured {
	meta := map[string]any{"name": name, "namespace": detectNS}
	if podLabels != nil {
		meta["labels"] = toAnyMap(podLabels)
	}
	status := map[string]any{"phase": phase}
	if ready != "" {
		status["conditions"] = []any{
			map[string]any{"type": "Initialized", "status": "True"},
			map[string]any{"type": "Ready", "status": ready},
		}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   meta,
		"status":     status,
	}}
}

// readyPod / unreadyPod are the two states the arithmetic turns on.
func readyPod(name string) *unstructured.Unstructured {
	return selectedPod(name, detectSelector, "Running", "True")
}

func unreadyPod(name string) *unstructured.Unstructured {
	return selectedPod(name, detectSelector, "Running", "False")
}

// scaledWorkload builds a Deployment/StatefulSet whose pod template carries
// templateLabels, at the given spec.replicas. replicas < 0 omits the field, the
// shape a workload that never declared a count has.
func scaledWorkload(kind, name string, replicas int64, templateLabels map[string]string) *unstructured.Unstructured {
	spec := map[string]any{
		"template": map[string]any{
			"metadata": map[string]any{"labels": toAnyMap(templateLabels)},
		},
	}
	if replicas >= 0 {
		spec["replicas"] = replicas
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       kind,
		"metadata":   map[string]any{"name": name, "namespace": detectNS},
		"spec":       spec,
	}}
}

func toAnyMap(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// podCluster builds a nil-client cluster whose pods bucket for detectNS is
// marked synced — the coverage state Detect demands before it will say anything
// — and seeded with pods.
func podCluster(pods ...*unstructured.Unstructured) *plugintest.FakeCluster {
	store := k8s.NewStore(nil, "test", nil)
	store.MarkSyncedForTest(workload.PodsGVR, detectNS)
	for _, pod := range pods {
		store.CacheUpsert(workload.PodsGVR, detectNS, pod)
	}
	return plugintest.NewFakeCluster(store)
}

// withCached seeds one more bucket on an existing fake cluster's store.
func withCached(cl *plugintest.FakeCluster, gvr schema.GroupVersionResource, objs ...*unstructured.Unstructured) *plugintest.FakeCluster {
	cl.StoreVal.MarkSyncedForTest(gvr, detectNS)
	for _, obj := range objs {
		cl.StoreVal.CacheUpsert(gvr, detectNS, obj)
	}
	return cl
}

// detect runs the detector and returns its findings.
func detect(t *testing.T, cl plugin.Cluster, svc *unstructured.Unstructured) []plugin.Finding {
	t.Helper()
	d, ok := New().(plugin.Detector)
	if !ok {
		t.Fatalf("services plugin does not implement plugin.Detector")
	}
	return d.Detect(cl, svc)
}

// assertSilent asserts the detector said nothing at all.
func assertSilent(t *testing.T, got []plugin.Finding) {
	t.Helper()
	if len(got) != 0 {
		t.Fatalf("want no findings, got %d: %+v", len(got), got)
	}
}

// assertEndpointFinding checks everything every no-endpoints finding must carry:
// exactly one finding, the service_no_endpoints category, the severity, the
// verbatim reason and message, and a NON-EMPTY fingerprint identifying the
// Service. The fingerprint's two properties — identical across the three causes,
// distinct per Service — are pinned by the dedicated tests below; here it is
// enough that one exists, since an empty one folds two Services owned by one CR
// into a single row.
func assertEndpointFinding(t *testing.T, got []plugin.Finding, severity plugin.Health, reason, message string) plugin.Finding {
	t.Helper()
	if len(got) != 1 {
		t.Fatalf("want exactly 1 finding, got %d: %+v", len(got), got)
	}
	f := got[0]
	if f.Category != plugin.CategoryServiceNoEndpoints {
		t.Errorf("category = %q, want %q", f.Category, plugin.CategoryServiceNoEndpoints)
	}
	if f.Severity != severity {
		t.Errorf("severity = %v, want %v", f.Severity, severity)
	}
	if f.Reason != reason {
		t.Errorf("reason = %q, want %q", f.Reason, reason)
	}
	if f.Message != message {
		t.Errorf("message = %q, want %q", f.Message, message)
	}
	if !f.Valid() {
		t.Errorf("finding is not Valid(): %+v", f)
	}
	if f.Fingerprint == "" {
		t.Error("fingerprint is empty — two Services owned by one subject would fold into one row")
	}
	return f
}

func TestServicePluginImplementsDetector(t *testing.T) {
	if _, ok := New().(plugin.Detector); !ok {
		t.Fatal("services plugin must implement plugin.Detector")
	}
}

// A Service that must never be reported: it is a DNS CNAME and has no endpoints
// by definition, selector or not.
func TestDetectExternalNameExempt(t *testing.T) {
	svc := selectorService("ExternalName", "", detectSelector)
	assertSilent(t, detect(t, podCluster(), svc))
}

// A selectorless Service has its EndpointSlices written by something outside the
// cluster's control, so "no pods match" says nothing about whether it works.
//
// The pod is deliberately UNREADY. labels.SelectorFromSet over an empty set is
// labels.Everything(), so a ready pod would be matched by the fall-through and
// silence the detector via the `ready > 0` branch — the test would then pass
// with the exemption deleted. An unready pod makes the fall-through report
// "0/1 selected pods ready", so the silence can only come from the exemption.
func TestDetectSelectorlessExempt(t *testing.T) {
	svc := selectorService("ClusterIP", "10.0.0.1", nil)
	assertSilent(t, detect(t, podCluster(unreadyPod("api-1")), svc))
}

func TestDetectNoMatchingPods(t *testing.T) {
	cl := podCluster(selectedPod("other-1", map[string]string{"app": "other"}, "Running", "True"))
	got := detect(t, cl, apiService())
	assertEndpointFinding(t, got, plugin.Warning, "No endpoints", `no pods match selector app=api`)
}

// A synced but EMPTY bucket is a real answer, not silence: only an UNSYNCED one
// is unverifiable.
func TestDetectSyncedEmptyPodsBucketReports(t *testing.T) {
	got := detect(t, podCluster(), apiService())
	assertEndpointFinding(t, got, plugin.Warning, "No endpoints", `no pods match selector app=api`)
}

func TestDetectNoReadyPods(t *testing.T) {
	cl := podCluster(unreadyPod("api-1"), unreadyPod("api-2"))
	got := detect(t, cl, apiService())
	assertEndpointFinding(t, got, plugin.Error, "0/2 selected pods ready", `no ready pods match selector app=api`)
}

func TestDetectOneReadyPodIsSilent(t *testing.T) {
	cl := podCluster(unreadyPod("api-1"), readyPod("api-2"))
	assertSilent(t, detect(t, cl, apiService()))
}

// Kubernetes excludes Succeeded pods from EndpointSlices, and a chart sharing
// labels with completed Job pods must not read as an outage.
func TestDetectOnlySucceededPodsIsSilent(t *testing.T) {
	cl := podCluster(
		selectedPod("api-1", detectSelector, "Succeeded", "False"),
		selectedPod("api-2", detectSelector, "Succeeded", "False"),
	)
	assertSilent(t, detect(t, cl, apiService()))
}

// Succeeded pods are excluded from the DENOMINATOR too, so a live pod alongside
// two completed ones reads 0/1 rather than 0/3.
func TestDetectSucceededPodsExcludedFromCount(t *testing.T) {
	cl := podCluster(
		selectedPod("api-done-1", detectSelector, "Succeeded", "False"),
		selectedPod("api-done-2", detectSelector, "Succeeded", "False"),
		unreadyPod("api-1"),
	)
	got := detect(t, cl, apiService())
	assertEndpointFinding(t, got, plugin.Error, "0/1 selected pods ready", `no ready pods match selector app=api`)
}

// Failed pods are the deliberate opposite of Succeeded ones: a Service backed
// only by them is a real outage.
func TestDetectOnlyFailedPodsReports(t *testing.T) {
	cl := podCluster(selectedPod("api-1", detectSelector, "Failed", "False"))
	got := detect(t, cl, apiService())
	assertEndpointFinding(t, got, plugin.Error, "0/1 selected pods ready", `no ready pods match selector app=api`)
}

// Readiness is STRICTLY the Ready condition being True. Everything else — and
// notably a pod carrying no conditions at all — is not ready.
func TestDetectReadinessIsStrictlyTheReadyCondition(t *testing.T) {
	cases := []struct {
		name  string
		ready string
	}{
		{"false", "False"},
		{"unknown", "Unknown"},
		{"no conditions at all", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cl := podCluster(selectedPod("api-1", detectSelector, "Running", tc.ready))
			got := detect(t, cl, apiService())
			assertEndpointFinding(t, got, plugin.Error, "0/1 selected pods ready", `no ready pods match selector app=api`)
		})
	}
}

// A pod whose status.conditions holds something that is not a condition object
// must be read as not-ready rather than panicking: the queue is the one view
// where a single malformed cached object must not take the pane down.
func TestDetectMalformedConditionsAreNotReady(t *testing.T) {
	pod := selectedPod("api-1", detectSelector, "Running", "True")
	pod.Object["status"] = map[string]any{
		"phase":      "Running",
		"conditions": []any{"not-a-condition"},
	}
	got := detect(t, podCluster(pod), apiService())
	assertEndpointFinding(t, got, plugin.Error, "0/1 selected pods ready", `no ready pods match selector app=api`)
}

// Service selectors are EQUALITY-only (labels.SelectorFromSet), matching the
// Service API: a pod carrying extra labels matches, one missing a selector key
// does not, and there is no expression syntax to honour.
func TestDetectSelectorMatchingIsEqualityOnly(t *testing.T) {
	svc := selectorService("ClusterIP", "10.0.0.1", map[string]string{"app": "api", "tier": "web"})

	superset := podCluster(selectedPod("api-1", map[string]string{"app": "api", "tier": "web", "pod-template-hash": "7f9c8"}, "Running", "True"))
	assertSilent(t, detect(t, superset, svc))

	subset := podCluster(selectedPod("api-1", map[string]string{"app": "api"}, "Running", "True"))
	got := detect(t, subset, svc)
	assertEndpointFinding(t, got, plugin.Warning, "No endpoints", `no pods match selector app=api,tier=web`)
}

// Easy to assume otherwise: a headless Service still has EndpointSlices and
// still selects pods, so it is NOT exempt.
func TestDetectHeadlessServiceIsNotExempt(t *testing.T) {
	svc := selectorService("ClusterIP", "None", detectSelector)
	got := detect(t, podCluster(), svc)
	assertEndpointFinding(t, got, plugin.Warning, "No endpoints", `no pods match selector app=api`)
}

// A workload deliberately scaled to zero is benign, and is recognised from its
// pod TEMPLATE labels — so it works with no pods present at all, which is
// exactly the state a scaled-to-zero workload is in.
func TestDetectScaledToZeroWorkload(t *testing.T) {
	cases := []struct {
		kind string
		gvr  schema.GroupVersionResource
	}{
		{"Deployment", workload.DeploymentsGVR},
		{"StatefulSet", workload.StatefulSetsGVR},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			cl := withCached(podCluster(), tc.gvr, scaledWorkload(tc.kind, "api", 0, detectSelector))
			got := detect(t, cl, apiService())
			assertEndpointFinding(t, got, plugin.Warning, "Backing workload scaled to 0",
				tc.kind+` "api" is scaled to 0`)
		})
	}
}

// The gate is spec.replicas == 0 and nothing else — never a "could be scaled to
// zero" capability. A workload at 1 replica with no pods is a real outage.
func TestDetectWorkloadAtNonZeroReplicasIsNotBenign(t *testing.T) {
	cases := []struct {
		name     string
		replicas int64
	}{
		{"one replica", 1},
		{"no replicas field", -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cl := withCached(podCluster(), workload.DeploymentsGVR,
				scaledWorkload("Deployment", "api", tc.replicas, detectSelector))
			got := detect(t, cl, apiService())
			assertEndpointFinding(t, got, plugin.Warning, "No endpoints", `no pods match selector app=api`)
		})
	}
}

// The tiebreak, actually contested. Every other scale-to-zero test seeds exactly
// one matching workload, so scaledToZero's `best == "" || name < best` never has
// two candidates to choose between and the ordering it documents is unexercised.
//
// Two candidates is an ordinary shape — a Deployment and the StatefulSet that
// replaced it sharing labels during a migration, or two Deployments behind one
// Service — and the store's buckets come back in map order, so without the
// ordering the MESSAGE cell would flicker between two true sentences under a
// stationary cursor on successive informer ticks. The identity does not move with
// it (all three no-endpoints causes share the one per-Service fingerprint), which
// is why this is a display-stability property rather than a drill-down one.
//
// Repeated because one pass could agree with map order by luck.
func TestDetectScaledToZeroPicksTheSameWinnerEveryTime(t *testing.T) {
	cl := withCached(podCluster(), workload.DeploymentsGVR,
		scaledWorkload("Deployment", "web", 0, detectSelector),
		scaledWorkload("Deployment", "api", 0, detectSelector))
	withCached(cl, workload.StatefulSetsGVR,
		scaledWorkload("StatefulSet", "aaa-first-alphabetically", 0, detectSelector))

	for range 20 {
		got := detect(t, cl, apiService())
		// "Deployment" sorts before "StatefulSet", and "api" before "web" —
		// lexicographic over the whole rendered name, not per kind.
		assertEndpointFinding(t, got, plugin.Warning, "Backing workload scaled to 0",
			`Deployment "api" is scaled to 0`)
	}
}

// A scaled-to-zero workload the Service does not select explains nothing.
func TestDetectScaledToZeroWorkloadMustMatchTheSelector(t *testing.T) {
	cl := withCached(podCluster(), workload.DeploymentsGVR,
		scaledWorkload("Deployment", "other", 0, map[string]string{"app": "other"}))
	got := detect(t, cl, apiService())
	assertEndpointFinding(t, got, plugin.Warning, "No endpoints", `no pods match selector app=api`)
}

// An unsynced pods bucket is unverifiable, not empty: every Service in the
// cluster would otherwise report an outage for a user who cannot list pods.
func TestDetectUnsyncedPodsBucketIsSilent(t *testing.T) {
	store := k8s.NewStore(nil, "test", nil)
	assertSilent(t, detect(t, plugintest.NewFakeCluster(store), apiService()))
}

// The issues pane runs in All-Namespaces mode, where every namespaced kind is
// cached in the "" bucket keyed namespace/name. The lookup must find the pods
// there and must not leak a same-labelled pod from another namespace.
func TestDetectReadsTheAllNamespacesBucket(t *testing.T) {
	store := k8s.NewStore(nil, "test", nil)
	store.MarkSyncedForTest(workload.PodsGVR, "")
	store.CacheUpsert(workload.PodsGVR, "", readyPod("api-1"))
	assertSilent(t, detect(t, plugintest.NewFakeCluster(store), apiService()))

	foreign := selectedPod("api-1", detectSelector, "Running", "True")
	foreign.SetNamespace("other")
	other := k8s.NewStore(nil, "test", nil)
	other.MarkSyncedForTest(workload.PodsGVR, "")
	other.CacheUpsert(workload.PodsGVR, "", foreign)
	got := detect(t, plugintest.NewFakeCluster(other), apiService())
	assertEndpointFinding(t, got, plugin.Warning, "No endpoints", `no pods match selector app=api`)
}

// The fingerprint feeds the row's identity, and the row NAME carries it — so a
// fingerprint that moved with the pod count would re-anchor the row (and lose
// any drill-down into it) every time a replica appeared or vanished. REASON is
// display-only and may carry the live count.
func TestDetectFingerprintIsInvariantToThePodCount(t *testing.T) {
	one := detect(t, podCluster(unreadyPod("api-1")), apiService())
	three := detect(t, podCluster(unreadyPod("api-1"), unreadyPod("api-2"), unreadyPod("api-3")), apiService())

	if len(one) != 1 || len(three) != 1 {
		t.Fatalf("want one finding each, got %d and %d", len(one), len(three))
	}
	if one[0].Reason == three[0].Reason {
		t.Errorf("reason should carry the live count, got %q for both", one[0].Reason)
	}
	if one[0].Fingerprint != three[0].Fingerprint {
		t.Errorf("fingerprint moved with the pod count: %q vs %q", one[0].Fingerprint, three[0].Fingerprint)
	}
	if one[0].Message != three[0].Message {
		t.Errorf("message moved with the pod count: %q vs %q", one[0].Message, three[0].Message)
	}
}

// The property worth pinning is the INVERSE of what this test asserted when it
// was written ("the three causes must be distinguishable by fingerprint").
//
// A fingerprint keeps two findings that share a subject and category apart, and
// Detect returns at most one finding — so the three causes are mutually
// exclusive on a Service and never need keeping apart. Discriminating them
// therefore bought nothing and cost the row's identity: the grouped row's name
// embeds the fingerprint, so each transition destroyed and re-created the row.
// Both transitions occur inside one incident, and the two tests below walk them.
//
// The fingerprint identifies the SERVICE instead, which is invariant across the
// causes and is what the next test is about.
func TestDetectFingerprintDoesNotVaryAcrossCauses(t *testing.T) {
	none := detect(t, podCluster(), apiService())
	unready := detect(t, podCluster(unreadyPod("api-1")), apiService())
	zero := detect(t, withCached(podCluster(), workload.DeploymentsGVR,
		scaledWorkload("Deployment", "api", 0, detectSelector)), apiService())

	reasons := map[string]bool{}
	fingerprints := map[string]bool{}
	for _, got := range [][]plugin.Finding{none, unready, zero} {
		if len(got) != 1 {
			t.Fatalf("want one finding, got %d", len(got))
		}
		fingerprints[got[0].Fingerprint] = true
		reasons[got[0].Reason] = true
	}
	if len(fingerprints) != 1 {
		t.Errorf("the three causes produced %d distinct fingerprints, want 1: %v", len(fingerprints), fingerprints)
	}
	// The causes stay distinguishable where it is free — REASON is displayed and
	// never hashed — so folding them in identity loses no information on screen.
	if len(reasons) != 3 {
		t.Errorf("the three causes produced %d distinct reasons, want 3: %v", len(reasons), reasons)
	}
}

// The other half of the fingerprint's contract, and the reason it is not empty:
// the row's subject is not necessarily the Service. Two Services owned by one CR
// (CNPG's `-rw`/`-ro` pair, an operator's per-role Services) share a subjectKey
// and a category, so with no fingerprint they collapse onto one row that shows
// one Service's message on behalf of the other. Same name, same fingerprint;
// different name or namespace, different fingerprint.
func TestDetectFingerprintIdentifiesTheService(t *testing.T) {
	rw := apiService()
	rw.SetName("db-rw")
	ro := apiService()
	ro.SetName("db-ro")
	otherNS := apiService()
	otherNS.SetName("db-rw")
	otherNS.SetNamespace("other")

	fp := func(svc *unstructured.Unstructured) string {
		got := detect(t, podCluster(), svc)
		if len(got) != 1 {
			t.Fatalf("%s: want one finding, got %d", svc.GetName(), len(got))
		}
		return got[0].Fingerprint
	}

	if fp(rw) != fp(apiServiceNamed("db-rw")) {
		t.Error("the same Service produced two fingerprints across scans")
	}
	if fp(rw) == fp(ro) {
		t.Errorf("two Services share fingerprint %q — they would fold onto one row under a common owner", fp(rw))
	}
	// otherNS is silent in its own namespace (the pods bucket there is unsynced),
	// so compare the construction directly rather than through Detect.
	if serviceFP(rw) == serviceFP(otherNS) {
		t.Error("two same-named Services in different namespaces share a fingerprint")
	}
}

// apiServiceNamed is apiService under another name.
func apiServiceNamed(name string) *unstructured.Unstructured {
	svc := apiService()
	svc.SetName(name)
	return svc
}

// serviceFP reaches the production construction directly, for the one assertion
// that cannot go through Detect (a Service in a namespace whose pods bucket is
// not synced is deliberately silent).
func serviceFP(svc *unstructured.Unstructured) string {
	return finding(svc, plugin.Warning, "x", "y")[0].Fingerprint
}

// The row NAME is the drill-down contract, and it embeds the fingerprint. Walk
// one Service through all three causes — the transitions a single incident
// really makes — and the name must not move.
//
//   - NoEndpoints → NoReadyEndpoints: the last pod is rescheduled, so the
//     selector goes from matching nothing to matching one unready pod.
//   - NoReadyEndpoints/NoEndpoints → ScaledToZero: scaledToZero's coverage is
//     deliberately ungated, so the same Service reports NoEndpoints until the
//     deployments bucket syncs and ScaledToZero afterwards — a transition that
//     happens at warm-up on every single scan of a scaled-down workload.
func TestDetectRowNameSurvivesTheCauseTransitions(t *testing.T) {
	svc := apiService()
	ticks := []struct {
		name string
		cl   plugin.Cluster
	}{
		{"no pods at all", podCluster()},
		{"one unready pod", podCluster(unreadyPod("api-1"))},
		{"backing workload scaled to zero", withCached(podCluster(), workload.DeploymentsGVR,
			scaledWorkload("Deployment", "api", 0, detectSelector))},
	}

	want := ""
	for i, tick := range ticks {
		got := detect(t, tick.cl, svc)
		if len(got) != 1 {
			t.Fatalf("%s: want one finding, got %d", tick.name, len(got))
		}
		name := rowNameFor(svc, got[0])
		if i == 0 {
			want = name
			continue
		}
		if name != want {
			t.Errorf("%s: row name = %q, want %q — the cause transition re-anchored the Service's row",
				tick.name, name, want)
		}
	}
}

// rowNameFor reproduces issues.rowName's inputs for a Service finding: the row
// name is <kind>.<ns>.<name>.<category>[.<fp8>], and only the fingerprint
// segment can vary between the causes here. Spelled out rather than imported
// because internal/plugins/issues imports this package.
func rowNameFor(svc *unstructured.Unstructured, f plugin.Finding) string {
	name := "service." + svc.GetNamespace() + "." + svc.GetName() + "." + string(f.Category)
	if f.Fingerprint != "" {
		name += "." + f.Fingerprint
	}
	return name
}

// Every Service in one scan shares ONE read of the pods bucket, which is the
// difference between O(services) and O(services × pods) pointer copies per
// informer tick — on the Bubble Tea update goroutine, on every
// ResourceUpdatedMsg.
//
// "One read" is asserted behaviourally rather than by counting: after the first
// Detect, a ready pod is written straight into the store. A second Detect on the
// SAME scan-scoped cluster must not see it (it is answering from the snapshot
// the first one took), while a Detect on the undecorated cluster must — which is
// what proves the store really changed and the first assertion is not vacuous.
func TestDetectSharesOnePodBucketReadPerScan(t *testing.T) {
	cl := podCluster(unreadyPod("api-1"))
	scoped := plugin.WithScanCache(cl, &plugin.ScanCache{})

	assertEndpointFinding(t, detect(t, scoped, apiService()), plugin.Error,
		"0/1 selected pods ready", `no ready pods match selector app=api`)

	// A pod appearing mid-scan: the bucket now holds a ready endpoint.
	cl.StoreVal.CacheUpsert(workload.PodsGVR, detectNS, readyPod("api-2"))

	assertEndpointFinding(t, detect(t, scoped, apiService()), plugin.Error,
		"0/1 selected pods ready", `no ready pods match selector app=api`)
	assertSilent(t, detect(t, cl, apiService()))
}

// The same sharing covers the two workload buckets scaledToZero reads, which are
// two more full-bucket Lists per Service without it.
func TestDetectSharesTheWorkloadBucketReadsPerScan(t *testing.T) {
	cl := withCached(podCluster(), workload.DeploymentsGVR,
		scaledWorkload("Deployment", "api", 0, detectSelector))
	scoped := plugin.WithScanCache(cl, &plugin.ScanCache{})

	assertEndpointFinding(t, detect(t, scoped, apiService()), plugin.Warning,
		"Backing workload scaled to 0", `Deployment "api" is scaled to 0`)

	// Scaling it back up mid-scan changes nothing for this scan's remaining
	// Services; the next tick builds a fresh cache and picks it up.
	cl.StoreVal.CacheUpsert(workload.DeploymentsGVR, detectNS,
		scaledWorkload("Deployment", "api", 1, detectSelector))

	assertEndpointFinding(t, detect(t, scoped, apiService()), plugin.Warning,
		"Backing workload scaled to 0", `Deployment "api" is scaled to 0`)
	assertEndpointFinding(t, detect(t, cl, apiService()), plugin.Warning,
		"No endpoints", `no pods match selector app=api`)
}

// A Detector called with no scan cache — from a test, or from any future caller
// that is not the issues scan — reads the store live. The decoration is an
// optimisation, never a behaviour.
func TestDetectWithoutAScanCacheReadsTheStoreLive(t *testing.T) {
	cl := podCluster(unreadyPod("api-1"))

	assertEndpointFinding(t, detect(t, cl, apiService()), plugin.Error,
		"0/1 selected pods ready", `no ready pods match selector app=api`)
	cl.StoreVal.CacheUpsert(workload.PodsGVR, detectNS, readyPod("api-2"))
	assertSilent(t, detect(t, cl, apiService()))
}

func TestDetectNilGuards(t *testing.T) {
	assertSilent(t, detect(t, podCluster(), nil))
	assertSilent(t, detect(t, nil, apiService()))
	assertSilent(t, detect(t, plugintest.NewFakeCluster(nil), apiService()))
}

func makeService(name, svcType, clusterIP, ports string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata": map[string]any{
				"name":              name,
				"namespace":         "default",
				"creationTimestamp": "2024-01-01T00:00:00Z",
			},
			"spec": map[string]any{
				"type":      svcType,
				"clusterIP": clusterIP,
				"ports": []any{
					map[string]any{
						"port":     int64(80),
						"protocol": "TCP",
					},
				},
			},
		},
	}
}
