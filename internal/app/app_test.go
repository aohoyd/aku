package app

import (
	"context"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/aohoyd/aku/internal/cluster"
	"github.com/aohoyd/aku/internal/config"
	"github.com/aohoyd/aku/internal/k8s"
	"github.com/aohoyd/aku/internal/layout"
	"github.com/aohoyd/aku/internal/msgs"
	"github.com/aohoyd/aku/internal/notify"
	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugins/apiresources"
	"github.com/aohoyd/aku/internal/plugins/deployments"
	"github.com/aohoyd/aku/internal/plugins/issues"
	"github.com/aohoyd/aku/internal/plugins/notifications"
	akupods "github.com/aohoyd/aku/internal/plugins/pods"
	"github.com/aohoyd/aku/internal/plugins/portforwards"
	"github.com/aohoyd/aku/internal/plugins/services"
	"github.com/aohoyd/aku/internal/portforward"
	"github.com/aohoyd/aku/internal/render"
	"github.com/aohoyd/aku/internal/theme"
	"github.com/aohoyd/aku/internal/ui"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func TestThemeColorOrNil(t *testing.T) {
	if got := themeColorOrNil(theme.Color("")); got != nil {
		t.Fatalf("empty theme.Color should map to nil, got %v", got)
	}
	if got := themeColorOrNil(theme.Color("#0000AA")); got == nil {
		t.Fatal("non-empty theme.Color should map to a non-nil color.Color")
	}
}

func TestViewBackgroundUnsetByDefault(t *testing.T) {
	saved := theme.Background
	defer func() { theme.Background = saved }()

	theme.Background = ""
	a := newTestApp()
	if v := a.View(); v.BackgroundColor != nil {
		t.Fatalf("View().BackgroundColor should be nil when theme.Background is empty, got %v", v.BackgroundColor)
	}
}

func TestViewBackgroundSetWhenThemed(t *testing.T) {
	saved := theme.Background
	defer func() { theme.Background = saved }()

	theme.Background = theme.Color("#0000AA")
	a := newTestApp()
	v := a.View()
	if v.BackgroundColor == nil {
		t.Fatal("View().BackgroundColor should be non-nil when theme.Background is set")
	}
	wantR, wantG, wantB, wantA := theme.Color("#0000AA").RGBA()
	gotR, gotG, gotB, gotA := v.BackgroundColor.RGBA()
	if gotR != wantR || gotG != wantG || gotB != wantB || gotA != wantA {
		t.Fatalf("View().BackgroundColor RGBA = (%d,%d,%d,%d), want (%d,%d,%d,%d)",
			gotR, gotG, gotB, gotA, wantR, wantG, wantB, wantA)
	}
}

func TestViewForegroundUnsetByDefault(t *testing.T) {
	saved := theme.Foreground
	defer func() { theme.Foreground = saved }()

	theme.Foreground = ""
	a := newTestApp()
	if v := a.View(); v.ForegroundColor != nil {
		t.Fatalf("View().ForegroundColor should be nil when theme.Foreground is empty, got %v", v.ForegroundColor)
	}
}

func TestViewForegroundSetWhenThemed(t *testing.T) {
	saved := theme.Foreground
	defer func() { theme.Foreground = saved }()

	theme.Foreground = theme.Color("#C8C093")
	a := newTestApp()
	v := a.View()
	if v.ForegroundColor == nil {
		t.Fatal("View().ForegroundColor should be non-nil when theme.Foreground is set")
	}
	wantR, wantG, wantB, wantA := theme.Color("#C8C093").RGBA()
	gotR, gotG, gotB, gotA := v.ForegroundColor.RGBA()
	if gotR != wantR || gotG != wantG || gotB != wantB || gotA != wantA {
		t.Fatalf("View().ForegroundColor RGBA = (%d,%d,%d,%d), want (%d,%d,%d,%d)",
			gotR, gotG, gotB, gotA, wantR, wantG, wantB, wantA)
	}
}

// ktuiIssuesGVR is the synthetic GVR of the issues queue, the first
// ClusterPopulating plugin. It is spelled out here rather than imported because
// the plugin is not registered with the app yet.
var ktuiIssuesGVR = schema.GroupVersionResource{Group: "_ktui", Version: "v1", Resource: "issues"}

var populateTestPodsGVR = schema.GroupVersionResource{Version: "v1", Resource: "pods"}

// clusterPopulatingMock stands in for the issues plugin: a ResourcePlugin whose
// rows come from plugin.ClusterPopulating rather than from an informer. It
// records every (cluster, namespace) pair ObjectsFor is called with so tests can
// pin what the app threads through, which is the whole point of the interface.
type clusterPopulatingMock struct {
	mockPlugin
	objs     []*unstructured.Unstructured
	gotNS    []string
	gotStore []*k8s.Store
}

func (m *clusterPopulatingMock) ObjectsFor(cl plugin.Cluster, ns string) []*unstructured.Unstructured {
	m.gotNS = append(m.gotNS, ns)
	m.gotStore = append(m.gotStore, plugin.StoreOf(cl))
	return m.objs
}

// issueRowFor builds a synthetic issues row shaped like the real one: the row
// name is the derived <kind>.<ns>.<name> composite, and kind/apiVersion are the
// SOURCE object's, which is exactly the triple resolveSnapSourceObject matches.
func issueRowFor(kind, apiVersion, ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata": map[string]any{
			"name":      kind + "." + ns + "." + name,
			"namespace": ns,
		},
	}}
}

// TestResolveSnapSourceObjectClusterPopulating pins the drill-down refresh
// contract for a ClusterPopulating source: the frame's source row is re-resolved
// by name+kind+apiVersion out of a fresh ObjectsFor scan, and that scan is run
// with the pane's cluster and the frame's SAVED namespace (snap.Namespace), the
// same bucket key the store branch of the same function uses.
func TestResolveSnapSourceObjectClusterPopulating(t *testing.T) {
	a := newTestApp()

	want := issueRowFor("Pod", "v1", "default", "api-7f9c8")
	other := issueRowFor("Deployment", "apps/v1", "default", "web")
	p := &clusterPopulatingMock{
		mockPlugin: mockPlugin{name: "issues", gvr: ktuiIssuesGVR},
		objs:       []*unstructured.Unstructured{other, want},
	}

	store := k8s.NewStore(nil, "live", nil)
	cl := cluster.New("live", "", nil, store, nil, nil)

	snap := ui.NavSnapshot{
		Plugin:           p,
		Namespace:        "default",
		ParentName:       want.GetName(),
		ParentKind:       "Pod",
		ParentAPIVersion: "v1",
	}

	got := a.resolveSnapSourceObject(cl, snap)
	if got != want {
		t.Fatalf("resolveSnapSourceObject = %v, want the %q row", got, want.GetName())
	}
	if len(p.gotNS) != 1 || p.gotNS[0] != "default" {
		t.Fatalf("ObjectsFor namespaces = %v, want exactly one call with %q", p.gotNS, "default")
	}
	if len(p.gotStore) != 1 || p.gotStore[0] != store {
		t.Fatalf("ObjectsFor got store %v, want the pane cluster's store %v", p.gotStore, store)
	}

	// Kind is part of the match, not decoration: a same-named row of another kind
	// must not resolve.
	snap.ParentKind = "Deployment"
	if got := a.resolveSnapSourceObject(cl, snap); got != nil {
		t.Fatalf("resolveSnapSourceObject with mismatched kind = %v, want nil", got)
	}
}

// TestNewStartupClusterPopulatingPaneSeeded covers the `aku -r issues` startup
// path: the pane is seeded from plugin.Populate, and NO informer is started for
// the synthetic _ktui GVR (which names no real resource, so an informer over it
// could only fail — and the ObjectsFor call is what subscribes the GVRs the queue
// actually scans). The pods pane in the same App is the control: it proves the
// store really does register subscriptions here, so the negative assertion is not
// vacuous.
func TestNewStartupClusterPopulatingPaneSeeded(t *testing.T) {
	km := config.DefaultKeymap()
	cfg := config.DefaultConfig()
	plugin.Reset()
	t.Cleanup(plugin.Reset)

	// A non-nil dynamic client is what makes IsSubscribed meaningful: Store.Subscribe
	// hits its nil-client guard and returns BEFORE registering an informer, so on a
	// nil-client store IsSubscribed reads false whether or not Subscribe ran.
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{populateTestPodsGVR: "PodList"},
	)
	client := &k8s.Client{Dynamic: dyn, Typed: fake.NewSimpleClientset(), Namespace: "default", Context: "live"}
	store := k8s.NewStore(dyn, "live", nil)
	mgr := cluster.NewManager(nil, "", 0)
	mgr.Register(cluster.New("live", "", client, store, k8s.NewDiscovery(), nil))

	rows := []*unstructured.Unstructured{
		issueRowFor("Pod", "v1", "default", "api-7f9c8"),
		issueRowFor("Deployment", "apps/v1", "default", "web"),
	}
	issues := &clusterPopulatingMock{
		mockPlugin: mockPlugin{name: "issues", gvr: ktuiIssuesGVR},
		objs:       rows,
	}
	pods := &mockPlugin{name: "pods", gvr: populateTestPodsGVR}
	plugin.Register(issues)
	plugin.Register(pods)

	specs := []ResourceSpec{
		{Plugin: issues, Namespace: "default"},
		{Plugin: pods, Namespace: "default"},
	}
	a := New(mgr, km, cfg, nil, nil, nil, specs, nil, layout.OrientationVertical, "live")

	split := a.layout.SplitAt(0)
	if split == nil {
		t.Fatal("expected a startup split for the issues spec")
	}
	if split.Len() != len(rows) {
		t.Fatalf("issues pane has %d rows, want %d (pane was not seeded from ObjectsFor)", split.Len(), len(rows))
	}
	if len(issues.gotNS) != 1 || issues.gotNS[0] != "default" {
		t.Fatalf("ObjectsFor namespaces = %v, want exactly one call with %q", issues.gotNS, "default")
	}
	if len(issues.gotStore) != 1 || issues.gotStore[0] != store {
		t.Fatalf("ObjectsFor got store %v, want the startup cluster's store %v", issues.gotStore, store)
	}
	if store.IsSubscribed(ktuiIssuesGVR, "default") {
		t.Fatalf("startup subscribed an informer for the synthetic GVR; subscriptions: %v", store.SubscriptionKeys())
	}
	if !store.IsSubscribed(populateTestPodsGVR, "default") {
		t.Fatal("startup did not subscribe the real pods GVR — the _ktui assertion above would be vacuous")
	}
}

// twoContextApp builds a paneless App knowing two connected contexts, "A" and
// "B", each backed by its own nil-client store. It leaves the plugin registry
// reset so callers register exactly the plugins their case needs, and adds no
// splits (New only auto-creates a pods pane when a "pods" plugin is registered,
// which it is not here).
func twoContextApp(t *testing.T) (App, *k8s.Store, *k8s.Store) {
	t.Helper()
	plugin.Reset()
	t.Cleanup(plugin.Reset)

	storeA := k8s.NewStore(nil, "A", nil)
	storeB := k8s.NewStore(nil, "B", nil)
	mgr := cluster.NewManager(nil, "", 0)
	mgr.Register(cluster.New("A", "", nil, storeA, nil, nil))
	mgr.Register(cluster.New("B", "", nil, storeB, nil, nil))

	a := New(mgr, config.DefaultKeymap(), config.DefaultConfig(), nil, nil, nil,
		nil, nil, layout.OrientationVertical, "A")
	if a.layout.SplitCount() != 0 {
		t.Fatalf("twoContextApp expected no initial splits, got %d", a.layout.SplitCount())
	}
	return a, storeA, storeB
}

// deliverUpdate runs one k8s.ResourceUpdatedMsg through App.Update, the way an
// informer tick reaches the app in production.
func deliverUpdate(t *testing.T, a App, gvr schema.GroupVersionResource, ns, ctxName string) App {
	t.Helper()
	m, _ := a.Update(k8s.ResourceUpdatedMsg{GVR: gvr, Namespace: ns, Context: ctxName})
	next, ok := m.(App)
	if !ok {
		t.Fatalf("Update returned %T, want App", m)
	}
	return next
}

// TestResourceUpdateRescansClusterPopulatingPane is what makes the issues queue
// live: a ClusterPopulating pane's rows are derived from OTHER kinds' caches, so
// its own GVR never appears on an update message and UpdateSplitObjects can never
// repaint it. The pane must instead be re-scanned from the informer tick, with
// its own cluster and its own effective namespace.
//
// The second phase pins the deliberate "re-scan on ANY GVR" decision: an update
// whose GVR resolves to no registered plugin at all still triggers a re-scan, so
// the call cannot be tucked inside the plugin.ByGVR branch above it.
func TestResourceUpdateRescansClusterPopulatingPane(t *testing.T) {
	a, storeA, _ := twoContextApp(t)

	rows := []*unstructured.Unstructured{
		issueRowFor("Pod", "v1", "default", "api-7f9c8"),
		issueRowFor("Deployment", "apps/v1", "default", "web"),
	}
	issuesMock := &clusterPopulatingMock{
		mockPlugin: mockPlugin{name: "issues", gvr: ktuiIssuesGVR},
		objs:       rows,
	}
	plugin.Register(issuesMock)
	plugin.Register(&mockPlugin{name: "pods", gvr: populateTestPodsGVR})

	a.layout.AddSplit(issuesMock, "default", "A")
	split := a.layout.SplitAt(0)
	if split.Len() != 0 {
		t.Fatalf("fixture bug: pane starts with %d rows, want 0", split.Len())
	}

	a = deliverUpdate(t, a, populateTestPodsGVR, "default", "A")

	if split.Len() != len(rows) {
		t.Fatalf("pane has %d rows after a scanned-GVR update, want %d (no re-scan happened)", split.Len(), len(rows))
	}
	if len(issuesMock.gotNS) != 1 || issuesMock.gotNS[0] != "default" {
		t.Fatalf("ObjectsFor namespaces = %v, want exactly one call with %q", issuesMock.gotNS, "default")
	}
	if len(issuesMock.gotStore) != 1 || issuesMock.gotStore[0] != storeA {
		t.Fatalf("ObjectsFor got store %v, want the pane cluster's store %v", issuesMock.gotStore, storeA)
	}

	// An update for a GVR no plugin owns must still re-scan: the queue's rows can
	// change because of a kind whose plugin the registry happens not to have.
	unowned := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"}
	if _, ok := plugin.ByGVR(unowned); ok {
		t.Fatal("fixture bug: the supposedly unowned GVR resolves to a plugin")
	}
	a = deliverUpdate(t, a, unowned, "default", "A")
	if len(issuesMock.gotNS) != 2 {
		t.Fatalf("ObjectsFor called %d times, want 2 — an update with no owning plugin skipped the re-scan", len(issuesMock.gotNS))
	}
}

// TestResourceUpdateFromOtherContextLeavesPaneAlone pins the multi-cluster
// guarantee for the re-scan path, matching UpdateSplitObjects' strict context
// equality: a tick from cluster A must never re-scan (or repaint) a pane pinned
// to cluster B, whose store knows nothing about A's objects.
func TestResourceUpdateFromOtherContextLeavesPaneAlone(t *testing.T) {
	a, _, _ := twoContextApp(t)

	stale := issueRowFor("Pod", "v1", "default", "stale")
	issuesMock := &clusterPopulatingMock{
		mockPlugin: mockPlugin{name: "issues", gvr: ktuiIssuesGVR},
		objs: []*unstructured.Unstructured{
			issueRowFor("Pod", "v1", "default", "fresh-1"),
			issueRowFor("Pod", "v1", "default", "fresh-2"),
		},
	}
	plugin.Register(issuesMock)
	plugin.Register(&mockPlugin{name: "pods", gvr: populateTestPodsGVR})

	a.layout.AddSplit(issuesMock, "default", "B")
	split := a.layout.SplitAt(0)
	split.SetObjects([]*unstructured.Unstructured{stale})

	a = deliverUpdate(t, a, populateTestPodsGVR, "default", "A")

	if len(issuesMock.gotNS) != 0 {
		t.Fatalf("ObjectsFor was called %d time(s) for a pane on another context: %v", len(issuesMock.gotNS), issuesMock.gotNS)
	}
	if split.Len() != 1 || split.Selected().GetName() != stale.GetName() {
		t.Fatalf("pane on context B was repainted by a context-A update: %d rows", split.Len())
	}
}

// TestResourceUpdateLeavesNonClusterPopulatingPanesAlone guards the hot
// ResourceUpdatedMsg path against collateral damage. Two panes, neither of which
// the re-scan may touch:
//
//   - a plain plugin (neither ClusterPopulating nor SelfPopulating), which owns
//     rows nothing in this path knows how to produce;
//   - a SelfPopulating plugin, which is the real regression risk: routing the
//     re-scan through plugin.Populate instead of a bare ClusterPopulating
//     assertion would silently start repainting every synthetic pane
//     (aku-messages, portforwards, api-resources) on every informer tick.
//
// Both panes carry a GVR other than the updated one, so UpdateSplitObjects has no
// claim on them either and any change is attributable to the re-scan.
func TestResourceUpdateLeavesNonClusterPopulatingPanesAlone(t *testing.T) {
	a, _, _ := twoContextApp(t)

	plainGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	plain := &mockPlugin{name: "deployments", gvr: plainGVR}
	selfPop := &mockSelfPopulatingPlugin{
		mockPlugin: mockPlugin{name: "aku-messages", gvr: schema.GroupVersionResource{Group: "_ktui", Version: "v1", Resource: "messages"}},
		objs: []*unstructured.Unstructured{
			issueRowFor("Pod", "v1", "default", "msg-1"),
			issueRowFor("Pod", "v1", "default", "msg-2"),
		},
	}
	plugin.Register(plain)
	plugin.Register(selfPop)
	plugin.Register(&mockPlugin{name: "pods", gvr: populateTestPodsGVR})

	sentinel := issueRowFor("Deployment", "apps/v1", "default", "untouched")
	a.layout.AddSplit(plain, "default", "A")
	a.layout.AddSplit(selfPop, "default", "A")
	plainSplit, selfPopSplit := a.layout.SplitAt(0), a.layout.SplitAt(1)
	plainSplit.SetObjects([]*unstructured.Unstructured{sentinel})
	selfPopSplit.SetObjects(nil)

	a = deliverUpdate(t, a, populateTestPodsGVR, "default", "A")

	if plainSplit.Len() != 1 || plainSplit.Selected().GetName() != sentinel.GetName() {
		t.Fatalf("plain-plugin pane changed: %d rows", plainSplit.Len())
	}
	if selfPopSplit.Len() != 0 {
		t.Fatalf("SelfPopulating pane was repainted by the re-scan (%d rows); the re-scan must assert ClusterPopulating only, not fall back to plugin.Populate", selfPopSplit.Len())
	}
}

// A nil scan result must leave a populated pane exactly as it is. nil means the
// plugin could not scan (no cluster in the manager, a store swapped out mid-re-dial,
// a degraded connection) — "no data yet", not "nothing is broken" — so blanking the
// pane would report a healthy cluster while resources are on fire. This matches
// refreshParentWardSplit/refreshNodeWardSplit and deliberately differs from the
// child-ward drill path, which does push an empty child set.
func TestRefreshClusterPopulatingSplitsKeepsRowsOnNilScan(t *testing.T) {
	a, _, _ := twoContextApp(t)

	issuesMock := &clusterPopulatingMock{
		mockPlugin: mockPlugin{name: "issues", gvr: ktuiIssuesGVR},
		objs:       nil, // the degraded answer
	}
	plugin.Register(issuesMock)

	existing := issueRowFor("Pod", "v1", "default", "api-7f9c8")
	a.layout.AddSplit(issuesMock, "default", "A")
	split := a.layout.SplitAt(0)
	split.SetObjects([]*unstructured.Unstructured{existing})

	a = a.refreshClusterPopulatingSplits("A")

	if len(issuesMock.gotNS) != 1 {
		t.Fatalf("ObjectsFor called %d times, want 1", len(issuesMock.gotNS))
	}
	if split.Len() != 1 || split.Selected().GetName() != existing.GetName() {
		t.Fatalf("a nil scan blanked a populated pane: %d rows", split.Len())
	}

	// An empty NON-nil slice is the other answer — "scanned, nothing is broken" —
	// and must clear the pane.
	issuesMock.objs = []*unstructured.Unstructured{}
	a = a.refreshClusterPopulatingSplits("A")
	if split.Len() != 0 {
		t.Fatalf("an empty (non-nil) scan left %d rows, want 0", split.Len())
	}
}

// TestRefreshClusterPopulatingSplitsSkipsDrillDown isolates the in-drill-down
// guard itself. It is unreachable with the real issues plugin — after PushNav a
// drilled pane's Plugin() is the CHILD plugin, which is not ClusterPopulating, so
// the type assertion already refuses — so the only way to observe the guard is a
// pane whose child plugin is also ClusterPopulating. Without it, the re-scan and
// refreshDrillDownSplits (which run on the same message) would both write the
// pane, and the drilled view would be silently clobbered.
func TestRefreshClusterPopulatingSplitsSkipsDrillDown(t *testing.T) {
	a, _, _ := twoContextApp(t)

	child := &clusterPopulatingMock{
		mockPlugin: mockPlugin{name: "issues-child", gvr: ktuiIssuesGVR},
		objs:       []*unstructured.Unstructured{issueRowFor("Pod", "v1", "default", "should-not-appear")},
	}
	parent := &clusterPopulatingMock{
		mockPlugin: mockPlugin{name: "issues", gvr: ktuiIssuesGVR},
		objs:       []*unstructured.Unstructured{issueRowFor("Pod", "v1", "default", "root")},
	}
	plugin.Register(parent)

	a.layout.AddSplit(parent, "default", "A")
	split := a.layout.SplitAt(0)
	drilled := issueRowFor("Pod", "v1", "default", "drilled")
	split.PushNav(child, []*unstructured.Unstructured{drilled}, "pod.default.root", "", "", "", ui.NavChild)

	a = a.refreshClusterPopulatingSplits("A")

	if len(child.gotNS) != 0 || len(parent.gotNS) != 0 {
		t.Fatalf("re-scan ran on a drilled pane (child calls %v, parent calls %v)", child.gotNS, parent.gotNS)
	}
	if split.Len() != 1 || split.Selected().GetName() != drilled.GetName() {
		t.Fatalf("drilled view was clobbered: %d rows, selected %v", split.Len(), split.Selected())
	}
}

// TestResourceUpdateRefreshesDrilledIssuesPane is the nav-stack invariant case
// from CLAUDE.md, driven end to end through the REAL issues plugin: a pane drilled
// out of the queue into the offending Pod must be rebuilt by
// refreshDrillDownSplits (NavChild → resolveSnapSourceObject → issues.DrillDown)
// and left alone by the re-scan, which would otherwise replace the single-pod
// child view with the whole queue.
//
// resolveSnapSourceObject matches the frame's source by name only here, because an
// issues row carries no top-level kind/apiVersion — so the derived
// <kind>.<ns>.<name>.<category> row name is the entire drill-down contract. The
// name is subject-derived: this pod is standalone, so it is its own subject.
func TestResourceUpdateRefreshesDrilledIssuesPane(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)

	podsPlugin := akupods.New()
	issuesPlugin := issues.New()
	plugin.Register(podsPlugin)
	plugin.Register(issuesPlugin)

	pod := appTestCrashingPod("default", "api-7f9c8")
	store := k8s.NewStore(nil, "A", nil)
	store.CacheUpsert(populateTestPodsGVR, "default", pod)

	mgr := cluster.NewManager(nil, "", 0)
	mgr.Register(cluster.New("A", "", nil, store, nil, nil))
	a := New(mgr, config.DefaultKeymap(), config.DefaultConfig(), nil, nil, nil,
		[]ResourceSpec{{Plugin: issuesPlugin, Namespace: "default"}}, nil, layout.OrientationVertical, "A")

	split := a.layout.SplitAt(0)
	if split == nil || split.Len() != 1 {
		t.Fatalf("issues pane was not seeded with the one finding; got %v", split)
	}
	row := split.Selected()
	if row.GetName() != "pod.default.api-7f9c8.crashloop" {
		t.Fatalf("row name = %q, want the derived composite", row.GetName())
	}

	// Enter, as handleEnterDetail does it: the row's own name/uid/kind/apiVersion.
	// Children are left empty so only a real refresh can fill the pane.
	split.PushNav(podsPlugin, nil, row.GetName(), string(row.GetUID()), row.GetAPIVersion(), row.GetKind(), ui.NavChild)
	if split.Len() != 0 {
		t.Fatalf("fixture bug: drilled pane starts with %d rows, want 0", split.Len())
	}

	a = deliverUpdate(t, a, populateTestPodsGVR, "default", "A")

	if !split.InDrillDown() {
		t.Fatal("pane left the drill-down")
	}
	if split.Plugin() != podsPlugin {
		t.Fatalf("pane plugin = %v, want the pods child plugin", split.Plugin().Name())
	}
	if split.Len() != 1 {
		t.Fatalf("drilled pane has %d rows after the update, want 1 (the source pod)", split.Len())
	}
	if got := split.Selected().GetName(); got != "api-7f9c8" {
		t.Fatalf("drilled pane shows %q, want the real pod name (the queue clobbered the child view?)", got)
	}

	// And explicitly: the re-scan on its own leaves the drilled pane untouched.
	a = a.refreshClusterPopulatingSplits("A")
	if split.Len() != 1 || split.Selected().GetName() != "api-7f9c8" {
		t.Fatalf("refreshClusterPopulatingSplits clobbered the drilled pane: %d rows", split.Len())
	}
}

// TestResourceUpdateRefreshesDrilledGroupedIssuesPane is the FOLDED counterpart of
// the test above, and the one that exercises the grouped row model end to end
// through the app: three crashlooping pods under one Deployment (via a ReplicaSet
// the walk must hop through) are ONE queue row subjected to the Deployment, and
// drilling it must reach all three pods — not the Deployment, and not one pod.
//
// The drill contract is what makes this an app-layer test rather than a plugin one.
// resolveSnapSourceObject re-resolves the frame's source among the freshly rescanned
// queue rows by metadata.name ALONE (an issues row carries no top-level
// kind/apiVersion, so both corroborating clauses short-circuit), so the
// subject-derived, category-bearing name "deployment.default.web.crashloop" has to
// round-trip byte for byte across a re-scan or Enter silently breaks on the next
// informer tick.
func TestResourceUpdateRefreshesDrilledGroupedIssuesPane(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)

	podsPlugin := akupods.New()
	deploymentsPlugin := deployments.New()
	issuesPlugin := issues.New()
	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)
	plugin.Register(issuesPlugin)

	// The owner chain the fold has to walk. The ReplicaSet is deliberately left
	// WITHOUT a registered plugin: FindTopOwner follows plugin-less intermediate
	// hops, and the Deployment is the subject precisely because it is the deepest
	// hop that has one.
	dep := appTestOwnedBy(appTestHealthyDeployment("default", "web"), "", "", "", "")
	dep.SetUID("dep-uid")
	rs := appTestOwnedBy(&unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "ReplicaSet",
		"metadata": map[string]any{
			"name": "web-7d9c8", "namespace": "default", "uid": "rs-uid",
			"creationTimestamp": "2026-08-17T10:00:00Z",
		},
	}}, "apps/v1", "Deployment", "web", "dep-uid")

	store := k8s.NewStore(nil, "A", nil)
	store.CacheUpsert(appTestDeploymentsGVR, "default", dep)
	store.CacheUpsert(appTestReplicaSetsGVR, "default", rs)
	podNames := []string{"web-7d9c8-aaa", "web-7d9c8-bbb", "web-7d9c8-ccc"}
	for i, name := range podNames {
		pod := appTestOwnedBy(appTestCrashingPod("default", name), "apps/v1", "ReplicaSet", "web-7d9c8", "rs-uid")
		pod.SetUID(types.UID("pod-uid-" + string(rune('a'+i))))
		store.CacheUpsert(populateTestPodsGVR, "default", pod)
	}

	disc := k8s.NewDiscovery()
	disc.Populate([]k8s.APIResource{
		{Name: "pods", APIVersion: "v1", Version: "v1", Kind: "Pod", Namespaced: true, GVR: populateTestPodsGVR},
		{Name: "replicasets", APIVersion: "apps/v1", Group: "apps", Version: "v1", Kind: "ReplicaSet", Namespaced: true, GVR: appTestReplicaSetsGVR},
		{Name: "deployments", APIVersion: "apps/v1", Group: "apps", Version: "v1", Kind: "Deployment", Namespaced: true, GVR: appTestDeploymentsGVR},
	})

	mgr := cluster.NewManager(nil, "", 0)
	mgr.Register(cluster.New("A", "", nil, store, disc, nil))
	a := New(mgr, config.DefaultKeymap(), config.DefaultConfig(), nil, nil, nil,
		[]ResourceSpec{{Plugin: issuesPlugin, Namespace: "default"}}, nil, layout.OrientationVertical, "A")

	split := a.layout.SplitAt(0)
	if split == nil || split.Len() != 1 {
		t.Fatalf("three pods under one Deployment must fold to ONE queue row; got %v", split)
	}
	row := split.Selected()
	if row.GetName() != "deployment.default.web.crashloop" {
		t.Fatalf("row name = %q, want the SUBJECT-derived composite (the fold collapsed onto the wrong object?)", row.GetName())
	}

	// Enter, as handleEnterDetail does it. The child plugin is pods because the
	// members are pods, even though the row's subject is the Deployment.
	child, members := issuesPlugin.DrillDown(a.clusterFor(split), row)
	if child != podsPlugin {
		t.Fatalf("DrillDown child plugin = %v, want pods (the members', not the subject's)", child)
	}
	if len(members) != 3 {
		t.Fatalf("DrillDown reached %d members, want all 3", len(members))
	}
	split.PushNav(child, nil, row.GetName(), string(row.GetUID()), row.GetAPIVersion(), row.GetKind(), ui.NavChild)
	if split.Len() != 0 {
		t.Fatalf("fixture bug: drilled pane starts with %d rows, want 0", split.Len())
	}

	a = deliverUpdate(t, a, populateTestPodsGVR, "default", "A")

	if !split.InDrillDown() {
		t.Fatal("pane left the drill-down")
	}
	if split.Plugin() != podsPlugin {
		t.Fatalf("pane plugin = %v, want the pods child plugin", split.Plugin().Name())
	}
	// All three members, re-fetched live from the store — not the subject, and not
	// the single pod a name-matched-but-wrong resolve would leave behind.
	if split.Len() != 3 {
		t.Fatalf("drilled pane has %d rows after the update, want all 3 members", split.Len())
	}
	got := make([]string, 0, 3)
	for i := range split.Len() {
		split.SetCursor(i)
		got = append(got, split.Selected().GetName())
	}
	slices.Sort(got)
	if !slices.Equal(got, podNames) {
		t.Fatalf("drilled pane shows %v, want %v", got, podNames)
	}

	// And the re-scan on its own still leaves the drilled pane alone.
	a = a.refreshClusterPopulatingSplits("A")
	if split.Len() != 3 {
		t.Fatalf("refreshClusterPopulatingSplits clobbered the drilled pane: %d rows", split.Len())
	}
}

// TestResourceUpdateRepopulatesIssuesPaneOnNewlySubscribedGVR pins the app-layer
// half of the enlarged scan table. `services` is a Detector-ONLY kind — it has no
// RowHealth at all — so its findings reach the queue purely through the collect
// stage, and the pane repaints purely through refreshClusterPopulatingSplits: a
// services ResourceUpdatedMsg carries a GVR that is not the pane's own
// (_ktui/v1/issues), so the layout's GVR-matched UpdateSplitObjects can never
// repaint it.
//
// It starts EMPTY and gains the row on the tick, which is what distinguishes a real
// repopulate from a seed that happened to be right at construction time.
func TestResourceUpdateRepopulatesIssuesPaneOnNewlySubscribedGVR(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)

	servicesPlugin := services.New()
	issuesPlugin := issues.New()
	plugin.Register(servicesPlugin)
	plugin.Register(issuesPlugin)

	// Pods synced and empty is the coverage state the detector demands: "we can see
	// the pods and there are none", as opposed to "we cannot see pods", which must
	// stay silent.
	store := k8s.NewStore(nil, "A", nil)
	store.MarkSyncedForTest(populateTestPodsGVR, "default")

	mgr := cluster.NewManager(nil, "", 0)
	mgr.Register(cluster.New("A", "", nil, store, nil, nil))
	a := New(mgr, config.DefaultKeymap(), config.DefaultConfig(), nil, nil, nil,
		[]ResourceSpec{{Plugin: issuesPlugin, Namespace: "default"}}, nil, layout.OrientationVertical, "A")

	split := a.layout.SplitAt(0)
	if split == nil {
		t.Fatal("no issues pane")
	}
	if split.Len() != 0 {
		t.Fatalf("queue starts with %d rows, want 0 (nothing is broken yet)", split.Len())
	}

	// A Service selecting pods that do not exist — the second of the two detector
	// families this phase added.
	store.CacheUpsert(appTestServicesGVR, "default", &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata": map[string]any{
			"name": "api", "namespace": "default",
			"creationTimestamp": "2026-08-17T10:00:00Z",
		},
		"spec": map[string]any{
			"type":      "ClusterIP",
			"clusterIP": "10.0.0.1",
			"selector":  map[string]any{"app": "api"},
		},
	}})

	a = deliverUpdate(t, a, appTestServicesGVR, "default", "A")

	if split.Len() != 1 {
		t.Fatalf("issues pane has %d rows after a services update, want 1 (the pane never repainted?)", split.Len())
	}
	// Subject-derived and category-bearing, same as every other grouped row. The
	// fingerprint suffix is deliberately not spelled out — the plugin owns it.
	if name := split.Selected().GetName(); !strings.HasPrefix(name, "service.default.api.service_no_endpoints") {
		t.Fatalf("row name = %q, want a service_no_endpoints row on the Service subject", name)
	}

	// The nil-vs-empty contract, end to end through the REAL plugin rather than a
	// mock that simply returns what the test told it to. Dropping the cluster is the
	// degraded answer (ObjectsFor gets a nil store and returns nil, which
	// plugin.Populate reports as PopulateUnavailable), and it must leave the row
	// alone: blanking here would say "nothing is broken" precisely when aku cannot
	// see the cluster at all.
	mgr.SyncRefs(map[string]int{})
	if cl, ok := mgr.Get("A"); ok && cl != nil {
		t.Fatal("fixture bug: SyncRefs did not drop the unreferenced cluster")
	}
	a = deliverUpdate(t, a, appTestServicesGVR, "default", "A")
	if split.Len() != 1 {
		t.Fatalf("a degraded (nil) scan blanked the queue: %d rows, want the row left alone", split.Len())
	}
}

// TestResourceUpdateClearsIssuesPaneWhenTheRealScanFindsNothing is the other half of
// the contract, and the half a nil-returning mock cannot prove: a scan that really
// ran and found nothing returns a non-nil EMPTY slice, which must clear the pane.
// Without it a resolved incident would stay on screen forever.
func TestResourceUpdateClearsIssuesPaneWhenTheRealScanFindsNothing(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)

	servicesPlugin := services.New()
	issuesPlugin := issues.New()
	plugin.Register(servicesPlugin)
	plugin.Register(issuesPlugin)

	svc := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata": map[string]any{
			"name": "api", "namespace": "default",
			"creationTimestamp": "2026-08-17T10:00:00Z",
		},
		"spec": map[string]any{
			"type":      "ClusterIP",
			"clusterIP": "10.0.0.1",
			"selector":  map[string]any{"app": "api"},
		},
	}}
	store := k8s.NewStore(nil, "A", nil)
	store.MarkSyncedForTest(populateTestPodsGVR, "default")
	store.CacheUpsert(appTestServicesGVR, "default", svc)

	mgr := cluster.NewManager(nil, "", 0)
	mgr.Register(cluster.New("A", "", nil, store, nil, nil))
	a := New(mgr, config.DefaultKeymap(), config.DefaultConfig(), nil, nil, nil,
		[]ResourceSpec{{Plugin: issuesPlugin, Namespace: "default"}}, nil, layout.OrientationVertical, "A")

	split := a.layout.SplitAt(0)
	if split == nil || split.Len() != 1 {
		t.Fatalf("fixture bug: expected the endpoint-less Service to seed one row, got %v", split)
	}

	// The Service goes away — a real, successful scan that finds nothing.
	store.CacheDelete(appTestServicesGVR, "default", svc)
	a = deliverUpdate(t, a, appTestServicesGVR, "default", "A")

	if split.Len() != 0 {
		t.Fatalf("a successful empty scan left %d rows; a resolved incident stays on screen forever", split.Len())
	}
}

// appTestHealthyDeployment is a Deployment at full replicas, so the deployments
// plugin calls it Healthy and it contributes no workload_degraded finding of its
// own — leaving the crashloop fold as the only row.
func appTestHealthyDeployment(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata": map[string]any{
			"name": name, "namespace": ns,
			"creationTimestamp": "2026-08-17T10:00:00Z",
		},
		"spec":   map[string]any{"replicas": int64(3)},
		"status": map[string]any{"readyReplicas": int64(3)},
	}}
}

// appTestOwnedBy stamps a controller ownerReference, the edge FindTopOwner walks.
// An empty kind leaves the object unowned.
func appTestOwnedBy(obj *unstructured.Unstructured, apiVersion, kind, name, uid string) *unstructured.Unstructured {
	if kind == "" {
		return obj
	}
	obj.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: apiVersion, Kind: kind, Name: name,
		UID: types.UID(uid), Controller: ptrTo(true),
	}})
	return obj
}

func ptrTo[T any](v T) *T { return &v }

var (
	appTestDeploymentsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	appTestReplicaSetsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	appTestServicesGVR    = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "services"}
)

// appTestCrashingPod is a Running pod whose only container is waiting in
// CrashLoopBackOff — Error/CrashLoopBackOff to the pods plugin, so the issues scan
// emits exactly one row for it.
func appTestCrashingPod(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":              name,
			"namespace":         ns,
			"creationTimestamp": "2026-08-17T10:00:00Z",
		},
		"spec": map[string]any{"containers": []any{map[string]any{"name": "main"}}},
		"status": map[string]any{
			"phase": "Running",
			"containerStatuses": []any{map[string]any{
				"name":  "main",
				"ready": false,
				"state": map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}},
			}},
		},
	}}
}

// appTestEventsGVR is the core Events GVR the describe path appends from. Spelled
// out here to match the app's own unexported eventsGVR without depending on it.
var appTestEventsGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "events"}

// appTestEvent builds a v1 Event about (kind, ns, name) — the involvedObject
// triple render.RenderEvents matches on, and the whole reason a proxy row needs to
// redirect the lookup: an issues row's own name matches no event.
func appTestEvent(kind, ns, name, reason string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Event",
		"metadata": map[string]any{
			"name":              name + "." + reason,
			"namespace":         ns,
			"creationTimestamp": "2026-08-17T10:05:00Z",
		},
		"involvedObject": map[string]any{"kind": kind, "namespace": ns, "name": name},
		"type":           "Warning",
		"reason":         reason,
		"message":        "Back-off restarting failed container",
		"lastTimestamp":  "2026-08-17T10:05:00Z",
		"source":         map[string]any{"component": "kubelet"},
	}}
}

// describeEventsApp builds a one-pane App on a nil-client cluster whose store holds
// a crashlooping pod plus two events (one about that pod, one about another), and
// whose discovery resolves the pods GVR to Kind "Pod" — everything the describe
// path's event block needs. The pane is opened on p in describe mode with sel
// selected.
func describeEventsApp(t *testing.T, p plugin.ResourcePlugin, sel *unstructured.Unstructured) App {
	t.Helper()

	store := k8s.NewStore(nil, "A", nil)
	store.CacheUpsert(populateTestPodsGVR, "default", appTestCrashingPod("default", "api-7f9c8"))
	store.CacheUpsert(appTestEventsGVR, "default", appTestEvent("Pod", "default", "api-7f9c8", "BackOff"))
	store.CacheUpsert(appTestEventsGVR, "default", appTestEvent("Pod", "default", "other-pod", "Scheduled"))

	discovery := k8s.NewDiscovery()
	discovery.Populate([]k8s.APIResource{{
		Name: "pods", APIVersion: "v1", Version: "v1", Kind: "Pod", Namespaced: true, GVR: populateTestPodsGVR,
	}})

	mgr := cluster.NewManager(nil, "", 0)
	mgr.Register(cluster.New("A", "", nil, store, discovery, nil))
	a := New(mgr, config.DefaultKeymap(), config.DefaultConfig(), nil, nil, nil,
		[]ResourceSpec{{Plugin: p, Namespace: "default"}}, nil, layout.OrientationVertical, "A")

	split := a.layout.SplitAt(0)
	if split == nil {
		t.Fatal("expected a startup split")
	}
	split.SetObjects([]*unstructured.Unstructured{sel})
	// Set the mode directly rather than through `view-describe`, whose extra work
	// (focus, hints) is beside the point here.
	a.layout.ShowRightPanel()
	a.layout.RightPanel().SetMode(msgs.DetailDescribe)
	return a
}

// describeEvents runs the describe fetch and returns the Events half of the
// DescribeLoadedMsg it produces. The cmd is a batch (spinner tick, operation tick,
// fetch); bubbletea does not nest batches, so one level of walking suffices.
//
// Walked back to front purely for speed: the fetch is last and the two ticks each
// block for their interval, so the common case runs one sub-cmd instead of three.
// Order is not assumed — a batch shaped differently just costs the ticks.
func describeEvents(t *testing.T, a App) render.Content {
	t.Helper()

	_, cmd := a.refreshDetailPanelOpts(false)
	if cmd == nil {
		t.Fatal("refreshDetailPanelOpts returned no cmd in describe mode")
	}
	out := cmd()
	if loaded, ok := out.(msgs.DescribeLoadedMsg); ok {
		return describeLoadedEvents(t, loaded)
	}
	batch, ok := out.(tea.BatchMsg)
	if !ok {
		t.Fatalf("describe cmd produced %T, want a DescribeLoadedMsg or a batch", out)
	}
	for i := len(batch) - 1; i >= 0; i-- {
		if batch[i] == nil {
			continue
		}
		if loaded, ok := batch[i]().(msgs.DescribeLoadedMsg); ok {
			return describeLoadedEvents(t, loaded)
		}
	}
	t.Fatal("no DescribeLoadedMsg came out of the describe batch")
	return render.Content{}
}

func describeLoadedEvents(t *testing.T, loaded msgs.DescribeLoadedMsg) render.Content {
	t.Helper()
	if loaded.Err != nil {
		t.Fatalf("describe failed: %v", loaded.Err)
	}
	if loaded.Content.Raw == "" {
		t.Fatal("describe produced no body, so the events block was skipped for an unrelated reason")
	}
	return loaded.Events
}

// TestDescribeEventsFollowEventSubject is the point of plugin.EventSubject: `d` on
// an issues row must show the offending resource's events, which is where the
// answer to "why is this broken" usually is.
//
// Both halves of the lookup are redirected and both are load-bearing. Without the
// GVR redirect, discovery resolves no Kind for `_ktui/v1/issues` and the block is
// skipped entirely; without the name redirect, the composite row name
// (pod.default.api-7f9c8.crashloop) matches no event's involvedObject and the panel says
// "<none>". The second, unrelated event pins that the match is still a filter and
// not a dump of the namespace.
func TestDescribeEventsFollowEventSubject(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)

	podsPlugin := akupods.New()
	issuesPlugin := issues.New()
	plugin.Register(podsPlugin)
	plugin.Register(issuesPlugin)

	// The row is the real scan's, so the `_gvr`/`_source` encoding EventSubject
	// decodes is the one ObjectsFor actually writes.
	rows := issuesPlugin.ObjectsFor(cluster.New("A", "", nil, seedIssuesStore(), nil, nil), "default")
	if len(rows) != 1 {
		t.Fatalf("issues scan produced %d rows, want exactly 1", len(rows))
	}
	if rows[0].GetName() != "pod.default.api-7f9c8.crashloop" {
		t.Fatalf("row name = %q, want the composite that matches no event", rows[0].GetName())
	}

	events := describeEvents(t, describeEventsApp(t, issuesPlugin, rows[0]))
	if !strings.Contains(events.Raw, "BackOff") {
		t.Fatalf("issues describe carries no events for the source pod:\n%s", events.Raw)
	}
	if strings.Contains(events.Raw, "Scheduled") {
		t.Errorf("events for an unrelated pod leaked in:\n%s", events.Raw)
	}
}

// TestDescribeEventsUnchangedWithoutEventSubject is the regression guard that
// matters: ~50 plugins go through this arm and none of them implements
// plugin.EventSubject, so the probe must leave their behavior exactly as it was —
// events resolved from the pane plugin's own GVR and the selected row's own name.
//
// The second case is the negative half: a plugin whose GVR discovery cannot resolve
// gets no events, which is precisely the pre-existing behavior the issues plugin
// used to inherit. If the probe ever started falling back to something clever, this
// fails.
func TestDescribeEventsUnchangedWithoutEventSubject(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)

	podsPlugin := akupods.New()
	plugin.Register(podsPlugin)
	if _, ok := any(podsPlugin).(plugin.EventSubject); ok {
		t.Fatal("premise broken: the pods plugin implements EventSubject, so it cannot stand in for the other plugins")
	}

	pod := appTestCrashingPod("default", "api-7f9c8")
	events := describeEvents(t, describeEventsApp(t, podsPlugin, pod))
	if !strings.Contains(events.Raw, "BackOff") {
		t.Fatalf("a plain pods pane lost its events:\n%s", events.Raw)
	}
	if strings.Contains(events.Raw, "Scheduled") {
		t.Errorf("events for an unrelated pod leaked in:\n%s", events.Raw)
	}

	// A plugin discovery cannot resolve still gets no events at all — not even an
	// "Events: <none>" block, since the lookup never runs.
	plugin.Reset()
	synthetic := &describeSyntheticPlugin{mockPlugin{name: "synthetic", gvr: ktuiIssuesGVR}}
	plugin.Register(synthetic)
	if got := describeEvents(t, describeEventsApp(t, synthetic, pod)); got.Raw != "" {
		t.Errorf("unresolvable GVR produced an events block:\n%s", got.Raw)
	}
}

// describeSyntheticPlugin is a plugin with a synthetic GVR and no EventSubject —
// the shape the issues plugin had before this interface existed. Its Describe must
// return a non-empty body so the events block is reached at all.
type describeSyntheticPlugin struct {
	mockPlugin
}

func (d *describeSyntheticPlugin) Describe(_ context.Context, _ *unstructured.Unstructured) (render.Content, error) {
	return render.NewBuilder().KV(render.LEVEL_0, "Synthetic", "yes").Build(), nil
}

// seedIssuesStore is the store the issues scan reads to produce the fixture row:
// one crashlooping pod in the "default" bucket the pane scans.
func seedIssuesStore() *k8s.Store {
	store := k8s.NewStore(nil, "A", nil)
	store.CacheUpsert(populateTestPodsGVR, "default", appTestCrashingPod("default", "api-7f9c8"))
	return store
}

// TestSelfPopulatingPluginsUnchangedByPopulate is the regression guard for the
// three real SelfPopulating plugins: routing every populate site through
// plugin.Populate must keep handing each pane exactly its own Objects(), both on
// the open path (subscribeAndPopulate) and on the out-of-band refresh path
// (refreshSelfPopulatingSplits).
func TestSelfPopulatingPluginsUnchangedByPopulate(t *testing.T) {
	km := config.DefaultKeymap()
	cfg := config.DefaultConfig()
	plugin.Reset()
	t.Cleanup(plugin.Reset)

	notifyStore := notify.NewStore(10)
	notifyStore.Add(notify.LevelError, "boom", "live", "test")
	notifyStore.Add(notify.LevelInfo, "fine", "live", "test")
	msgPlugin := notifications.New(notifyStore)

	pfRegistry := portforward.NewRegistry()
	pfRegistry.Add(portforward.Entry{PodName: "api", PodNamespace: "default", LocalPort: 8080, RemotePort: 80, Status: portforward.StatusReady})
	pfPlugin := portforwards.New(pfRegistry)

	apiPlugin := apiresources.New()
	apiPlugin.SetResources([]k8s.APIResource{
		{Name: "pods", APIVersion: "v1", Kind: "Pod", Namespaced: true, GVR: populateTestPodsGVR},
		{Name: "deployments", APIVersion: "apps/v1", Kind: "Deployment", Namespaced: true},
	})

	plugin.Register(msgPlugin)
	plugin.Register(pfPlugin)
	plugin.Register(apiPlugin)

	for _, tc := range []struct {
		p    plugin.ResourcePlugin
		want int
	}{
		{msgPlugin, len(msgPlugin.Objects())},
		{pfPlugin, len(pfPlugin.Objects())},
		{apiPlugin, len(apiPlugin.Objects())},
	} {
		t.Run(tc.p.Name(), func(t *testing.T) {
			if tc.want == 0 {
				t.Fatalf("fixture bug: %s has no objects to populate", tc.p.Name())
			}
			a := New(newTestManager(), km, cfg, notifyStore, pfRegistry, nil,
				[]ResourceSpec{{Plugin: tc.p, Namespace: "default"}}, nil, layout.OrientationVertical, "live")

			split := a.layout.SplitAt(0)
			if split == nil {
				t.Fatal("expected a startup split")
			}
			// The open path: `g <resource>` lands here.
			split.SetObjects(nil)
			if cmd := a.subscribeAndPopulate(split, tc.p, "default"); cmd != nil {
				t.Fatal("subscribeAndPopulate returned a cmd for a non-Refreshable plugin")
			}
			if split.Len() != tc.want {
				t.Fatalf("subscribeAndPopulate seeded %d rows, want %d", split.Len(), tc.want)
			}
			// The out-of-band refresh path: notify/portforward/discovery updates.
			split.SetObjects(nil)
			a = a.refreshSelfPopulatingSplits(tc.p.Name())
			if split.Len() != tc.want {
				t.Fatalf("refreshSelfPopulatingSplits seeded %d rows, want %d", split.Len(), tc.want)
			}
		})
	}
}
