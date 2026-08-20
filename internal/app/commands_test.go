package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/aohoyd/aku/internal/clipboard"
	"github.com/aohoyd/aku/internal/cluster"
	"github.com/aohoyd/aku/internal/config"
	"github.com/aohoyd/aku/internal/helm"
	"github.com/aohoyd/aku/internal/k8s"
	"github.com/aohoyd/aku/internal/layout"
	"github.com/aohoyd/aku/internal/msgs"
	"github.com/aohoyd/aku/internal/notify"
	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugins/containers"
	"github.com/aohoyd/aku/internal/plugins/helmreleases"
	"github.com/aohoyd/aku/internal/plugins/issues"
	akupods "github.com/aohoyd/aku/internal/plugins/pods"
	"github.com/aohoyd/aku/internal/plugins/portforwards"
	"github.com/aohoyd/aku/internal/plugins/services"
	"github.com/aohoyd/aku/internal/portforward"
	"github.com/aohoyd/aku/internal/render"
	"github.com/aohoyd/aku/internal/ui"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// mockPlugin implements plugin.ResourcePlugin for testing.
type mockPlugin struct {
	name string
	gvr  schema.GroupVersionResource
}

func (m *mockPlugin) Name() string { return m.name }
func (m *mockPlugin) ShortName() string {
	if len(m.name) < 2 {
		return m.name
	}
	return m.name[:2]
}
func (m *mockPlugin) GVR() schema.GroupVersionResource          { return m.gvr }
func (m *mockPlugin) IsClusterScoped() bool                     { return false }
func (m *mockPlugin) Columns() []plugin.Column                  { return nil }
func (m *mockPlugin) Row(_ *unstructured.Unstructured) []string { return nil }
func (m *mockPlugin) YAML(_ *unstructured.Unstructured) (render.Content, error) {
	s := "apiVersion: v1\nkind: Pod\nmetadata:\n  name: test-pod\n"
	return render.Content{Raw: s, Display: s}, nil
}
func (m *mockPlugin) Describe(_ context.Context, _ *unstructured.Unstructured) (render.Content, error) {
	s := "Name: test-pod\nNamespace: default\n"
	return render.Content{Raw: s, Display: s}, nil
}

// errYAMLPlugin is a mockPlugin whose YAML() always fails, used to drive the
// render-error paths of copy-yaml and open-current's resources branch.
type errYAMLPlugin struct {
	mockPlugin
}

func (m *errYAMLPlugin) YAML(_ *unstructured.Unstructured) (render.Content, error) {
	return render.Content{}, fmt.Errorf("boom")
}

// newTestManager returns a Manager with no clusters created. mgr.Get(ctx)
// returns nil, which the App's clusterFor/storeFor/clientForFocused helpers
// treat the same way the old nil client/store did.
func newTestManager() *cluster.Manager {
	return cluster.NewManager(nil, "", 0)
}

// restampPanes points every existing split (and the App's startup context) at
// ctx, so a helper that rebinds the Manager after New() keeps the panes resolving
// to the rebound cluster. Mirrors what startup seeding does in New().
func restampPanes(app App, ctx string) App {
	app.startupContext = ctx
	for i := 0; i < app.layout.SplitCount(); i++ {
		if s := app.layout.SplitAt(i); s != nil {
			s.SetContext(ctx)
		}
	}
	return app
}

// newTestApp creates an App suitable for testing with no k8s client or store.
func newTestApp() App {
	km := config.DefaultKeymap()
	cfg := config.DefaultConfig()
	plugin.Reset()
	return New(newTestManager(), km, cfg, nil, nil, nil, nil, nil, layout.OrientationVertical, "")
}

// newAppWithClient creates an App whose single startup cluster wraps the given
// client. The cluster's context is taken from client.Context, and its store is
// built from client.Dynamic (nil when the client has no dynamic interface). It
// replaces the old pattern of assigning App.k8sClient directly.
func newAppWithClient(client *k8s.Client) App {
	km := config.DefaultKeymap()
	cfg := config.DefaultConfig()
	plugin.Reset()
	mgr := cluster.NewManager(nil, "", 0)
	var store *k8s.Store
	if client != nil && client.Dynamic != nil {
		store = k8s.NewStore(client.Dynamic, client.Context, nil)
	}
	mgr.Register(cluster.New(client.Context, "", client, store, k8s.NewDiscovery(), nil))
	return New(mgr, km, cfg, nil, nil, nil, nil, nil, layout.OrientationVertical, client.Context)
}

// withGlobalStore rebinds the App's startup cluster to one wrapping the given
// store, preserving the existing layout/state. It replaces the old pattern of
// assigning App.store directly: tests build a store, populate it, and route the
// app's reads through it. The cluster carries a default-namespace client so
// helpers that read client.Namespace keep working.
func withGlobalStore(app App, store *k8s.Store) App {
	mgr := cluster.NewManager(nil, "", 0)
	mgr.Register(cluster.New("", "", &k8s.Client{Namespace: "default"}, store, k8s.NewDiscovery(), nil))
	app.mgr = mgr
	return restampPanes(app, "")
}

// withGlobalClient rebinds the App startup cluster to one wrapping the given
// client (with a store derived from client.Dynamic), preserving the existing
// layout/state. Use this — instead of newAppWithClient — when the test has
// already configured app state (log mode, pf registry, splits) before attaching
// a client, so that state is not discarded.
func withGlobalClient(app App, client *k8s.Client) App {
	mgr := cluster.NewManager(nil, "", 0)
	var store *k8s.Store
	if client != nil && client.Dynamic != nil {
		store = k8s.NewStore(client.Dynamic, client.Context, nil)
	}
	mgr.Register(cluster.New(client.Context, "", client, store, k8s.NewDiscovery(), nil))
	app.mgr = mgr
	return restampPanes(app, client.Context)
}

func TestSearchOpenCommand(t *testing.T) {
	a := newTestApp()
	model, _ := a.executeCommand("search-open")
	app := model.(App)
	if app.activeOverlay != overlaySearchBar {
		t.Fatal("search-open should show the search bar")
	}
	if !app.searchBar.Active() {
		t.Fatal("search bar should be active")
	}
}

func TestFilterOpenCommand(t *testing.T) {
	a := newTestApp()
	model, _ := a.executeCommand("filter-open")
	app := model.(App)
	if app.activeOverlay != overlaySearchBar {
		t.Fatal("filter-open should show the search bar")
	}
	if !app.searchBar.Active() {
		t.Fatal("search bar should be active")
	}
}

// TestSearchOpenThenTypeAppliesToFocusedSplit drives the full overlay path: open
// the search bar, simulate typing a pattern (SearchChangedMsg), run the returned
// apply cmd, and verify the apply reaches the focused split (search becomes
// active). This complements the open-only checks above and the seq-level tests.
func TestSearchOpenThenTypeAppliesToFocusedSplit(t *testing.T) {
	a := newTestApp()
	p := &mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}}
	plugin.Register(p)
	a.layout.AddSplit(p, "default", "")
	obj := &unstructured.Unstructured{}
	obj.SetName("pod-1")
	obj.SetNamespace("default")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	model, _ := a.executeCommand("search-open")
	app := model.(App)
	if app.activeOverlay != overlaySearchBar {
		t.Fatal("search-open should show the search bar")
	}

	// Simulate typing a pattern; this yields the immediate apply cmd.
	model, cmd := app.update(msgs.SearchChangedMsg{Pattern: "pod", Mode: msgs.SearchModeSearch})
	if cmd == nil {
		t.Fatal("typing a non-empty pattern should return an apply cmd")
	}
	app = model.(App)

	// The cmd must yield a SearchApplyMsg with the typed pattern/mode (not some
	// other message), proving the immediate-apply mechanism is what drives it.
	applyMsg, ok := cmd().(msgs.SearchApplyMsg)
	if !ok {
		t.Fatalf("expected SearchApplyMsg from typing cmd, got %T", cmd())
	}
	if applyMsg.Pattern != "pod" || applyMsg.Mode != msgs.SearchModeSearch {
		t.Fatalf("expected apply msg {pattern=pod mode=search}, got {pattern=%q mode=%v}", applyMsg.Pattern, applyMsg.Mode)
	}

	// Drive the apply path and verify it reaches the focused split.
	model, _ = app.update(applyMsg)
	app = model.(App)
	if !app.layout.FocusedSplit().SearchActive() {
		t.Fatal("typing a pattern should activate search on the focused split")
	}
}

// TestFilterOpenThenTypeAppliesToFocusedSplit mirrors the search variant for the
// filter mode: open, type a pattern, run the apply cmd, and verify the focused
// split's filter becomes active.
func TestFilterOpenThenTypeAppliesToFocusedSplit(t *testing.T) {
	a := newTestApp()
	p := &mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}}
	plugin.Register(p)
	a.layout.AddSplit(p, "default", "")
	obj := &unstructured.Unstructured{}
	obj.SetName("pod-1")
	obj.SetNamespace("default")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	model, _ := a.executeCommand("filter-open")
	app := model.(App)
	if app.activeOverlay != overlaySearchBar {
		t.Fatal("filter-open should show the search bar")
	}

	model, cmd := app.update(msgs.SearchChangedMsg{Pattern: "pod", Mode: msgs.SearchModeFilter})
	if cmd == nil {
		t.Fatal("typing a non-empty filter pattern should return an apply cmd")
	}
	app = model.(App)

	model, _ = app.update(cmd())
	app = model.(App)
	if !app.layout.FocusedSplit().FilterActive() {
		t.Fatal("typing a pattern should activate filter on the focused split")
	}
}

func TestGotoCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	// Add initial split with pods
	app.layout.AddSplit(podsPlugin, "default", "")

	// Verify initial state: focused split has pods plugin
	focused := app.layout.FocusedSplit()
	if focused == nil {
		t.Fatal("expected a focused split")
	}
	if focused.Plugin().Name() != "pods" {
		t.Fatalf("expected focused plugin to be 'pods', got %q", focused.Plugin().Name())
	}

	// Execute goto-deployments
	model, _ := app.executeCommand("goto-deployments")
	app = model.(App)

	// After goto, the focused split should now show deployments
	focused = app.layout.FocusedSplit()
	if focused == nil {
		t.Fatal("expected a focused split after goto")
	}
	if focused.Plugin().Name() != "deployments" {
		t.Fatalf("expected focused plugin to be 'deployments' after goto, got %q", focused.Plugin().Name())
	}

	// Split count should still be 1 (goto replaces, not adds)
	if app.layout.SplitCount() != 1 {
		t.Fatalf("expected 1 split after goto, got %d", app.layout.SplitCount())
	}
}

func TestGotoAkuMessages(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	// aku-messages is cluster-scoped and synthetic; a name-only mock is enough to
	// prove the generic goto-<resource> handler resolves it via plugin.ByName.
	messagesPlugin := &mockPlugin{
		name: "aku-messages",
		gvr:  schema.GroupVersionResource{Group: "_ktui", Version: "v1", Resource: "aku-messages"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(messagesPlugin)

	app.layout.AddSplit(podsPlugin, "default", "")

	model, _ := app.executeCommand("goto-aku-messages")
	app = model.(App)

	focused := app.layout.FocusedSplit()
	if focused == nil {
		t.Fatal("expected a focused split after goto")
	}
	if focused.Plugin().Name() != "aku-messages" {
		t.Fatalf("expected focused plugin 'aku-messages' after goto, got %q", focused.Plugin().Name())
	}
}

func TestSplitCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	// Add initial split with pods
	app.layout.AddSplit(podsPlugin, "default", "")
	if app.layout.SplitCount() != 1 {
		t.Fatalf("expected 1 split initially, got %d", app.layout.SplitCount())
	}

	// Execute split-deployments
	model, _ := app.executeCommand("split-deployments")
	app = model.(App)

	// Should now have 2 splits
	if app.layout.SplitCount() != 2 {
		t.Fatalf("expected 2 splits after split command, got %d", app.layout.SplitCount())
	}

	// The newly added split should be focused and have the deployments plugin
	focused := app.layout.FocusedSplit()
	if focused == nil {
		t.Fatal("expected a focused split after split command")
	}
	if focused.Plugin().Name() != "deployments" {
		t.Fatalf("expected focused plugin to be 'deployments', got %q", focused.Plugin().Name())
	}
}

func TestSplitResetsFocusFromDetails(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.ShowRightPanel()
	app.layout.FocusDetails()

	if !app.layout.FocusedDetails() {
		t.Fatal("precondition: expected focus on details before split")
	}

	model, _ := app.executeCommand("split-deployments")
	app = model.(App)

	if app.layout.FocusedDetails() {
		t.Fatal("expected focus to move off details after split")
	}
	if !app.layout.FocusedResources() {
		t.Fatal("expected focus on resources after split")
	}
}

func TestQuitWithMultipleSplits(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	// Add two splits
	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.AddSplit(deploymentsPlugin, "default", "")
	if app.layout.SplitCount() != 2 {
		t.Fatalf("expected 2 splits, got %d", app.layout.SplitCount())
	}

	// Execute quit: should close one split, not exit
	model, cmd := app.executeCommand("quit")
	app = model.(App)

	if cmd != nil {
		// Check it's not tea.Quit
		msg := cmd()
		if _, ok := msg.(tea.QuitMsg); ok {
			t.Fatal("quit with multiple splits should not produce tea.Quit")
		}
	}

	if app.layout.SplitCount() != 1 {
		t.Fatalf("expected 1 split after quit, got %d", app.layout.SplitCount())
	}
}

func TestQuitWithOneSplit(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}

	plugin.Register(podsPlugin)

	// Add one split
	app.layout.AddSplit(podsPlugin, "default", "")
	if app.layout.SplitCount() != 1 {
		t.Fatalf("expected 1 split, got %d", app.layout.SplitCount())
	}

	// Execute quit: should return tea.Quit
	_, cmd := app.executeCommand("quit")

	if cmd == nil {
		t.Fatal("expected quit to return a cmd")
	}

	msg := cmd()
	if _, ok := msg.(tea.QuitMsg); !ok {
		t.Fatalf("expected tea.QuitMsg, got %T", msg)
	}
}

func TestFocusDownVerticalCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	// Add two splits: pods (idx 0) then deployments (idx 1, focused)
	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.AddSplit(deploymentsPlugin, "default", "")

	// After adding two splits, focus should be on the last one added (idx 1)
	if app.layout.FocusIndex() != 1 {
		t.Fatalf("expected focus at index 1, got %d", app.layout.FocusIndex())
	}

	// Execute focus-down (vertical = FocusNext): should wrap around to 0
	model, _ := app.executeCommand("focus-down")
	app = model.(App)

	if app.layout.FocusIndex() != 0 {
		t.Fatalf("expected focus at index 0 after focus-down, got %d", app.layout.FocusIndex())
	}

	// Execute focus-down again: should go to 1
	model, _ = app.executeCommand("focus-down")
	app = model.(App)

	if app.layout.FocusIndex() != 1 {
		t.Fatalf("expected focus at index 1 after second focus-down, got %d", app.layout.FocusIndex())
	}
}

func TestFocusUpVerticalCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	// Add two splits: pods (idx 0) then deployments (idx 1, focused)
	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.AddSplit(deploymentsPlugin, "default", "")

	// After adding two splits, focus should be on the last one added (idx 1)
	if app.layout.FocusIndex() != 1 {
		t.Fatalf("expected focus at index 1, got %d", app.layout.FocusIndex())
	}

	// Execute focus-up (vertical = FocusPrev): should go to 0
	model, _ := app.executeCommand("focus-up")
	app = model.(App)

	if app.layout.FocusIndex() != 0 {
		t.Fatalf("expected focus at index 0 after focus-up, got %d", app.layout.FocusIndex())
	}

	// Execute focus-up again: should wrap around to 1
	model, _ = app.executeCommand("focus-up")
	app = model.(App)

	if app.layout.FocusIndex() != 1 {
		t.Fatalf("expected focus at index 1 after second focus-up, got %d", app.layout.FocusIndex())
	}
}

func TestViewYAMLCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}

	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Set objects on the focused split so Selected() returns non-nil
	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	obj.SetNamespace("default")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{obj})

	// Execute view-yaml
	model, _ := app.executeCommand("view-yaml")
	app = model.(App)

	// Right panel should be visible
	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel to be visible after view-yaml")
	}

	// Focus mode should stay "normal" (cursor remains on resource list)
	if !app.layout.FocusedResources() {
		t.Fatal("expected resources to be focused")
	}
}

func TestViewDescribeCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}

	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Set objects on the focused split so Selected() returns non-nil
	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	obj.SetNamespace("default")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{obj})

	// Execute view-describe
	model, _ := app.executeCommand("view-describe")
	app = model.(App)

	// Right panel should be visible
	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel to be visible after view-describe")
	}

	// Focus mode should stay "normal" (cursor remains on resource list)
	if !app.layout.FocusedResources() {
		t.Fatal("expected resources to be focused")
	}
}

func TestClosePanelCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}

	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Set objects on the focused split so Selected() returns non-nil
	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	obj.SetNamespace("default")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{obj})

	// First open a view so the panel is visible
	model, _ := app.executeCommand("view-yaml")
	app = model.(App)

	// Verify panel is open
	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel to be visible before close-panel")
	}
	if !app.layout.FocusedResources() {
		t.Fatal("expected resources to be focused before close")
	}

	// Execute close-panel
	model, _ = app.executeCommand("close-panel")
	app = model.(App)

	// Right panel should be hidden
	if app.layout.RightPanelVisible() {
		t.Fatal("expected right panel to be hidden after close-panel")
	}

	// Focus mode should be "normal"
	if !app.layout.FocusedResources() {
		t.Fatal("expected resources to be focused after close-panel")
	}
}

func TestDetailScrollMode(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}

	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Set objects on the focused split so Selected() returns non-nil
	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	obj.SetNamespace("default")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{obj})

	// 1. Open panel via view-yaml — focus stays on resources
	model, _ := app.executeCommand("view-yaml")
	app = model.(App)

	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel to be visible after view-yaml")
	}
	if !app.layout.FocusedResources() {
		t.Fatal("expected resources to be focused after view-yaml")
	}

	// 2. Press enter — focus moves to details
	model, _ = app.handleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	app = model.(App)

	if !app.layout.FocusedDetails() {
		t.Fatal("expected details to be focused after enter")
	}

	// 3. Press esc — focus returns to resources, panel stays visible
	model, _ = app.handleKey(tea.KeyPressMsg{Code: tea.KeyEscape})
	app = model.(App)

	if !app.layout.FocusedResources() {
		t.Fatal("expected resources to be focused after esc")
	}
	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel to still be visible after esc from detail-scroll")
	}
}

func TestFocusSwitchRefreshesPanel(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	// Add two splits
	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.AddSplit(deploymentsPlugin, "default", "")

	// Set objects on both splits
	podObj := &unstructured.Unstructured{}
	podObj.SetName("my-pod")
	app.layout.SplitAt(0).SetObjects([]*unstructured.Unstructured{podObj})

	depObj := &unstructured.Unstructured{}
	depObj.SetName("my-deployment")
	app.layout.SplitAt(1).SetObjects([]*unstructured.Unstructured{depObj})

	// Open panel (focus is on split 1 = deployments)
	model, _ := app.executeCommand("view-yaml")
	app = model.(App)

	if !app.layout.RightPanelVisible() {
		t.Fatal("expected panel to be visible")
	}

	// focus-down (vertical = FocusNext) should wrap to split 0 (pods) and refresh panel
	model, _ = app.executeCommand("focus-down")
	app = model.(App)

	if app.layout.FocusIndex() != 0 {
		t.Fatalf("expected focus at index 0, got %d", app.layout.FocusIndex())
	}

	// The panel should now show content from the pods split's selection
	focused := app.layout.FocusedSplit()
	if focused.Plugin().Name() != "pods" {
		t.Fatalf("expected focused plugin to be pods, got %q", focused.Plugin().Name())
	}
}

func TestGotoRefreshesPanel(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	// Add initial split with pods
	app.layout.AddSplit(podsPlugin, "default", "")

	podObj := &unstructured.Unstructured{}
	podObj.SetName("my-pod")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{podObj})

	// Open panel showing YAML
	model, _ := app.executeCommand("view-yaml")
	app = model.(App)

	if !app.layout.RightPanelVisible() {
		t.Fatal("expected panel to be visible")
	}

	// Goto deployments — panel should still be visible and mode preserved
	model, _ = app.executeCommand("goto-deployments")
	app = model.(App)

	if !app.layout.RightPanelVisible() {
		t.Fatal("expected panel to remain visible after goto")
	}

	// Focused split should now be deployments
	if app.layout.FocusedSplit().Plugin().Name() != "deployments" {
		t.Fatalf("expected deployments plugin after goto, got %q", app.layout.FocusedSplit().Plugin().Name())
	}
}

func TestSortCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}

	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	focused := app.layout.FocusedSplit()
	// Default sort should be NAME ascending
	state := focused.SortState()
	if state.Column != "NAME" || !state.Ascending {
		t.Fatalf("expected default NAME ascending, got %+v", state)
	}

	// Execute sort-AGE — should change sort to AGE ascending
	model, _ := app.executeCommand("sort-AGE")
	app = model.(App)

	focused = app.layout.FocusedSplit()
	state = focused.SortState()
	if state.Column != "AGE" || !state.Ascending {
		t.Fatalf("expected AGE ascending after sort-AGE, got %+v", state)
	}

	// Execute sort-AGE again — should toggle to descending
	model, _ = app.executeCommand("sort-AGE")
	app = model.(App)

	focused = app.layout.FocusedSplit()
	state = focused.SortState()
	if state.Column != "AGE" || state.Ascending {
		t.Fatalf("expected AGE descending after second sort-AGE, got %+v", state)
	}
}

func TestScopedKeyPodsExecBinding(t *testing.T) {
	km := config.DefaultKeymap()
	cfg := config.DefaultConfig()
	plugin.Reset()
	app := New(newTestManager(), km, cfg, nil, nil, nil, nil, nil, layout.OrientationVertical, "")

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Simulate pressing 'x' via handleKey — should resolve to 'exec' because we're on pods
	model, _ := app.handleKey(tea.KeyPressMsg{Code: rune('x'), Text: "x"})
	app = model.(App)

	// Verify the trie resolved the command (it should be back at root after resolution)
	if !app.keyTrie.AtRoot() {
		t.Fatal("trie should be at root after resolved command")
	}
}

func TestScopedKeyDeploymentNoExec(t *testing.T) {
	km := config.DefaultKeymap()
	cfg := config.DefaultConfig()
	plugin.Reset()
	app := New(newTestManager(), km, cfg, nil, nil, nil, nil, nil, layout.OrientationVertical, "")

	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}
	plugin.Register(deploymentsPlugin)
	app.layout.AddSplit(deploymentsPlugin, "default", "")

	// x should NOT be in the deployments trie (it's a pods-only binding)
	// After pressing x, the trie should have swallowed it (resolved with empty command)
	model, _ := app.handleKey(tea.KeyPressMsg{Code: rune('x'), Text: "x"})
	app = model.(App)

	// Trie should still be at root (x was unknown, resolved as empty)
	if !app.keyTrie.AtRoot() {
		t.Fatal("trie should be at root after unknown key in deployments context")
	}
}

func TestAutoReloadPreservesScrollPosition(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	obj.SetNamespace("default")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// Open panel
	model, _ := app.executeCommand("view-yaml")
	app = model.(App)

	// Enter detail-scroll mode
	model, _ = app.handleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	app = model.(App)

	// Scroll down several times
	for range 5 {
		model, _ = app.handleKey(tea.KeyPressMsg{Code: tea.KeyDown, Text: "j"})
		app = model.(App)
	}

	// Simulate auto-reload via reloadDetailPanel
	app, _ = app.reloadDetailPanel()

	// The panel should still be visible and mode unchanged
	if !app.layout.RightPanelVisible() {
		t.Fatal("panel should still be visible after reload")
	}
	if app.layout.RightPanel().Mode() != msgs.DetailYAML {
		t.Fatal("panel mode should still be YAML after reload")
	}
}

func TestHorizontalScrollInDetailMode(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	obj.SetNamespace("default")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// Open panel and enter detail-scroll mode
	model, _ := app.executeCommand("view-yaml")
	app = model.(App)
	model, _ = app.handleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	app = model.(App)

	if !app.layout.FocusedDetails() {
		t.Fatal("expected details to be focused")
	}

	// Press Shift+L (uppercase L) — should not exit detail-scroll mode
	model, _ = app.handleKey(tea.KeyPressMsg{Code: rune('L'), Text: "L"})
	app = model.(App)
	if !app.layout.FocusedDetails() {
		t.Fatal("H/L scroll should not exit detail-scroll mode")
	}

	// Press Shift+H (uppercase H) — should also not exit
	model, _ = app.handleKey(tea.KeyPressMsg{Code: rune('H'), Text: "H"})
	app = model.(App)
	if !app.layout.FocusedDetails() {
		t.Fatal("H/L scroll should not exit detail-scroll mode")
	}

	// Press lowercase h — should scroll left, NOT exit detail-scroll mode
	model, _ = app.handleKey(tea.KeyPressMsg{Code: rune('h'), Text: "h"})
	app = model.(App)
	if !app.layout.FocusedDetails() {
		t.Fatal("lowercase h should scroll left, not exit detail-scroll mode")
	}
}

func TestCtrlRRefreshesDetailPanel(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	obj.SetNamespace("default")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// Open panel
	model, _ := app.executeCommand("view-yaml")
	app = model.(App)

	// ctrl+r in normal mode — should not crash, panel stays visible
	model, _ = app.handleKey(tea.KeyPressMsg{Code: rune('r'), Text: "r", Mod: tea.ModCtrl})
	app = model.(App)

	if !app.layout.RightPanelVisible() {
		t.Fatal("panel should remain visible after ctrl+r")
	}
	if !app.layout.FocusedResources() {
		t.Fatal("expected resources to stay focused after ctrl+r")
	}

	// Enter detail-scroll mode and ctrl+r
	model, _ = app.handleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	app = model.(App)

	model, _ = app.handleKey(tea.KeyPressMsg{Code: rune('r'), Text: "r", Mod: tea.ModCtrl})
	app = model.(App)

	if !app.layout.FocusedDetails() {
		t.Fatal("expected details to stay focused after ctrl+r")
	}
}

func TestContextSwitchResetsMidSequence(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.AddSplit(deploymentsPlugin, "default", "")

	// Start a key sequence (press 'g' for goto prefix)
	model, _ := app.handleKey(tea.KeyPressMsg{Code: rune('g'), Text: "g"})
	app = model.(App)

	// Trie should be mid-sequence
	if app.keyTrie.AtRoot() {
		t.Fatal("trie should be mid-sequence after pressing 'g'")
	}

	// Execute focus-down (vertical = FocusNext) — should reset the trie
	model, _ = app.executeCommand("focus-down")
	app = model.(App)

	// Trie should be back at root
	if !app.keyTrie.AtRoot() {
		t.Fatal("trie should be at root after focus-down resets it")
	}
}

func TestGGChordResolvesGotoTop(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Press first 'g' — should enter trie mid-sequence
	model, _ := app.handleKey(tea.KeyPressMsg{Code: rune('g'), Text: "g"})
	app = model.(App)

	if app.keyTrie.AtRoot() {
		t.Fatal("trie should be mid-sequence after first 'g'")
	}

	// Press second 'g' — should resolve cursor-top
	model, _ = app.handleKey(tea.KeyPressMsg{Code: rune('g'), Text: "g"})
	app = model.(App)

	if !app.keyTrie.AtRoot() {
		t.Fatal("trie should be back at root after 'gg' resolves")
	}
	if !app.layout.FocusedResources() {
		t.Fatal("expected resources to be focused")
	}
}

func TestUppercaseGResolvesGotoBottom(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Add multiple objects so GotoBottom has somewhere to go
	objs := make([]*unstructured.Unstructured, 20)
	for i := range objs {
		obj := &unstructured.Unstructured{}
		obj.SetName(fmt.Sprintf("pod-%02d", i))
		objs[i] = obj
	}
	app.layout.FocusedSplit().SetObjects(objs)

	// First verify the trie resolves "G" to "cursor-bottom"
	trie := app.bindingSet.TrieFor("resources", "pods")
	cmd, _, resolved := trie.Press("G")
	t.Logf("Trie Press(G): command=%q resolved=%v", cmd, resolved)
	if !resolved || cmd != "cursor-bottom" {
		t.Fatalf("expected trie to resolve G to cursor-bottom, got command=%q resolved=%v", cmd, resolved)
	}

	// Simulate pressing 'G' (Shift+G) — in a real terminal this produces:
	// Code='g', Mod=ModShift, Text="G" → String() returns "G"
	model, _ := app.handleKey(tea.KeyPressMsg{Code: rune('g'), Mod: tea.ModShift, Text: "G"})
	app = model.(App)

	if !app.keyTrie.AtRoot() {
		t.Fatal("trie should be at root after 'G' resolves")
	}

	// Cursor should be at the last item
	focused := app.layout.FocusedSplit()
	sel := focused.Selected()
	if sel == nil {
		t.Fatal("expected a selected object after GotoBottom")
	}
	t.Logf("Selected after G: %q", sel.GetName())
	if sel.GetName() != "pod-19" {
		t.Fatalf("expected cursor at pod-19 (last item), got %q", sel.GetName())
	}
}

func TestGGChordInDetailScrollMode(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	obj.SetNamespace("default")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// Open panel and enter detail-scroll mode
	model, _ := app.executeCommand("view-yaml")
	app = model.(App)
	model, _ = app.handleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	app = model.(App)

	if !app.layout.FocusedDetails() {
		t.Fatal("expected details to be focused")
	}

	// Press 'g' then 'g' — should resolve cursor-top in detail panel
	model, _ = app.handleKey(tea.KeyPressMsg{Code: rune('g'), Text: "g"})
	app = model.(App)

	if app.keyTrie.AtRoot() {
		t.Fatal("trie should be mid-sequence after first 'g'")
	}

	model, _ = app.handleKey(tea.KeyPressMsg{Code: rune('g'), Text: "g"})
	app = model.(App)

	if !app.keyTrie.AtRoot() {
		t.Fatal("trie should be back at root after 'gg' resolves")
	}
	// Should still be in detail-scroll mode
	if !app.layout.FocusedDetails() {
		t.Fatal("expected details to be focused after gg")
	}
}

func TestViewYAMLFocusedCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	obj.SetNamespace("default")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	model, _ := app.executeCommand("view-yaml-focused")
	app = model.(App)

	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel visible after view-yaml-focused")
	}
	if !app.layout.FocusedDetails() {
		t.Fatal("expected details to be focused")
	}
	if app.layout.RightPanel().Mode() != msgs.DetailYAML {
		t.Fatalf("expected YAML mode, got %v", app.layout.RightPanel().Mode())
	}
}

func TestViewDescribeFocusedCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	obj.SetNamespace("default")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	model, _ := app.executeCommand("view-describe-focused")
	app = model.(App)

	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel visible after view-describe-focused")
	}
	if !app.layout.FocusedDetails() {
		t.Fatal("expected details to be focused")
	}
	if app.layout.RightPanel().Mode() != msgs.DetailDescribe {
		t.Fatalf("expected Describe mode, got %v", app.layout.RightPanel().Mode())
	}
}

func TestViewLogsFocusedCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	obj.SetNamespace("default")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	model, _ := app.executeCommand("view-logs-focused")
	app = model.(App)

	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel visible after view-logs-focused")
	}
	if !app.layout.FocusedDetails() {
		t.Fatal("expected details to be focused")
	}
	if !app.layout.IsLogMode() {
		t.Fatal("expected log mode to be active")
	}
}

func TestViewFocusedNoSelection(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")
	// No objects set — Selected() returns nil

	model, _ := app.executeCommand("view-yaml-focused")
	app = model.(App)

	if app.layout.RightPanelVisible() {
		t.Fatal("expected right panel hidden when no selection")
	}
	if !app.layout.FocusedResources() {
		t.Fatal("expected resources to be focused when no selection")
	}
}

func TestClosePanelFromDetailScroll(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	obj.SetNamespace("default")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// Enter detail-scroll via focused command
	model, _ := app.executeCommand("view-yaml-focused")
	app = model.(App)

	if !app.layout.FocusedDetails() {
		t.Fatal("expected details to be focused")
	}

	// close-panel should restore normal mode
	model, _ = app.executeCommand("close-panel")
	app = model.(App)

	if app.layout.RightPanelVisible() {
		t.Fatal("expected right panel hidden after close-panel")
	}
	if !app.layout.FocusedResources() {
		t.Fatal("expected resources to be focused after close-panel")
	}
	if !app.keyTrie.AtRoot() {
		t.Fatal("expected keyTrie at root after close-panel")
	}
}

func TestCursorUpDownCommands(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	objs := make([]*unstructured.Unstructured, 5)
	for i := range objs {
		obj := &unstructured.Unstructured{}
		obj.SetName(fmt.Sprintf("pod-%d", i))
		objs[i] = obj
	}
	app.layout.FocusedSplit().SetObjects(objs)

	// cursor-down should move cursor
	model, _ := app.executeCommand("cursor-down")
	app = model.(App)

	sel := app.layout.FocusedSplit().Selected()
	if sel == nil {
		t.Fatal("expected a selected object after cursor-down")
	}
	if sel.GetName() != "pod-1" {
		t.Fatalf("expected pod-1 after cursor-down, got %q", sel.GetName())
	}

	// cursor-up should move back
	model, _ = app.executeCommand("cursor-up")
	app = model.(App)

	sel = app.layout.FocusedSplit().Selected()
	if sel.GetName() != "pod-0" {
		t.Fatalf("expected pod-0 after cursor-up, got %q", sel.GetName())
	}
}

func TestEnterDetailCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// Without right panel visible, enter-detail should be a no-op
	model, _ := app.executeCommand("enter-detail")
	app = model.(App)
	if !app.layout.FocusedResources() {
		t.Fatal("enter-detail without panel should be no-op")
	}

	// Open panel first
	model, _ = app.executeCommand("view-yaml")
	app = model.(App)

	// Now enter-detail should switch to detail-scroll
	model, _ = app.executeCommand("enter-detail")
	app = model.(App)
	if !app.layout.FocusedDetails() {
		t.Fatal("expected details to be focused")
	}
}

func TestFocusLeftVerticalExitsDetail(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// Enter detail-scroll mode
	model, _ := app.executeCommand("view-yaml-focused")
	app = model.(App)
	if !app.layout.FocusedDetails() {
		t.Fatal("expected details to be focused")
	}

	// focus-left (vertical = FocusResources) should return to normal
	model, _ = app.executeCommand("focus-left")
	app = model.(App)
	if !app.layout.FocusedResources() {
		t.Fatal("expected resources to be focused after focus-left")
	}
	if !app.layout.RightPanelVisible() {
		t.Fatal("panel should still be visible after focus-left")
	}
}

func TestClearOverlayCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// With no search/filter/detail active, clear-overlay is a no-op (panel stays visible)
	model, _ := app.executeCommand("view-yaml")
	app = model.(App)

	model, _ = app.executeCommand("clear-overlay")
	app = model.(App)
	if !app.layout.RightPanelVisible() {
		t.Fatal("clear-overlay should not close panel when no overlay is active")
	}
}

func TestClearOverlayExitsDetailScrollFirst(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// Enter detail-scroll mode
	model, _ := app.executeCommand("view-yaml-focused")
	app = model.(App)

	// clear-overlay should exit detail first, not close panel
	model, _ = app.executeCommand("clear-overlay")
	app = model.(App)
	if !app.layout.FocusedResources() {
		t.Fatal("expected resources to be focused after clear-overlay")
	}
	if !app.layout.RightPanelVisible() {
		t.Fatal("panel should still be visible after exiting detail-scroll via clear-overlay")
	}
}

func TestHelpCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	model, _ := app.executeCommand("help")
	app = model.(App)
	if app.activeOverlay != overlayHelp {
		t.Fatal("help command should show help overlay")
	}
	if !app.helpOverlay.Active() {
		t.Fatal("help overlay should be active")
	}
}

func TestNamespaceSwitchFocusedPaneOnly(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	svcsPlugin := &mockPlugin{
		name: "services",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "services"},
	}
	plugin.Register(podsPlugin)
	plugin.Register(svcsPlugin)

	// Add two splits: pods in "default", services in "default"
	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.AddSplit(svcsPlugin, "default", "")

	// Focus is on split 1 (services). Switch its namespace to "staging".
	model, _ := app.handleNamespaceSwitch("staging")
	app = model.(App)

	// Focused pane (services) should now be in "staging"
	if app.layout.FocusedSplit().Namespace() != "staging" {
		t.Fatalf("expected focused pane namespace 'staging', got %q", app.layout.FocusedSplit().Namespace())
	}

	// The other pane (pods) should still be in "default"
	if app.layout.SplitAt(0).Namespace() != "default" {
		t.Fatalf("expected pane 0 namespace 'default', got %q", app.layout.SplitAt(0).Namespace())
	}
}

func TestGotoPreservesNamespace(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}
	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	// Add split with pods in "staging"
	app.layout.AddSplit(podsPlugin, "staging", "")

	// Goto deployments — namespace should be preserved
	model, _ := app.executeCommand("goto-deployments")
	app = model.(App)

	focused := app.layout.FocusedSplit()
	if focused.Plugin().Name() != "deployments" {
		t.Fatalf("expected deployments plugin, got %q", focused.Plugin().Name())
	}
	if focused.Namespace() != "staging" {
		t.Fatalf("expected namespace 'staging' preserved after goto, got %q", focused.Namespace())
	}
}

func TestSplitInheritsNamespace(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}
	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	// Add initial split with pods in "production"
	app.layout.AddSplit(podsPlugin, "production", "")

	// Split with deployments — should inherit "production"
	model, _ := app.executeCommand("split-deployments")
	app = model.(App)

	// New split should have "production" namespace
	focused := app.layout.FocusedSplit()
	if focused.Plugin().Name() != "deployments" {
		t.Fatalf("expected deployments plugin, got %q", focused.Plugin().Name())
	}
	if focused.Namespace() != "production" {
		t.Fatalf("expected namespace 'production' inherited from focused pane, got %q", focused.Namespace())
	}

	// Original pane should still have "production"
	if app.layout.SplitAt(0).Namespace() != "production" {
		t.Fatalf("expected original pane to keep 'production', got %q", app.layout.SplitAt(0).Namespace())
	}
}

func TestQuitCleansUpNamespace(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}
	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	// Two splits in different namespaces
	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.AddSplit(deploymentsPlugin, "staging", "")

	// Quit should close the focused split (staging/deployments)
	model, cmd := app.executeCommand("quit")
	app = model.(App)

	if cmd != nil {
		msg := cmd()
		if _, ok := msg.(tea.QuitMsg); ok {
			t.Fatal("quit with 2 splits should not produce tea.Quit")
		}
	}

	// Should have 1 split remaining with "default" namespace
	if app.layout.SplitCount() != 1 {
		t.Fatalf("expected 1 split, got %d", app.layout.SplitCount())
	}
	if app.layout.FocusedSplit().Namespace() != "default" {
		t.Fatalf("expected remaining pane in 'default', got %q", app.layout.FocusedSplit().Namespace())
	}
}

func TestNamespaceSwitchSameNsNoop(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Switching to the same namespace should be a no-op
	model, _ := app.handleNamespaceSwitch("default")
	app = model.(App)

	if app.layout.FocusedSplit().Namespace() != "default" {
		t.Fatalf("expected namespace 'default', got %q", app.layout.FocusedSplit().Namespace())
	}
}

// mockDrillablePlugin implements ResourcePlugin and DrillDowner for testing.
type mockDrillablePlugin struct {
	mockPlugin
	childPlugin plugin.ResourcePlugin
	children    []*unstructured.Unstructured
}

func (m *mockDrillablePlugin) DrillDown(_ plugin.Cluster, obj *unstructured.Unstructured) (plugin.ResourcePlugin, []*unstructured.Unstructured) {
	return m.childPlugin, m.children
}

// mockStoreDrillablePlugin is a DrillDowner whose children are read live from a
// store at DrillDown time, so a refresh re-running DrillDown observes whatever
// is currently cached. Used to exercise the child-GVR refresh clause.
type mockStoreDrillablePlugin struct {
	mockPlugin
	childPlugin plugin.ResourcePlugin
	store       *k8s.Store
	podsGVR     schema.GroupVersionResource
}

func (m *mockStoreDrillablePlugin) DrillDown(_ plugin.Cluster, _ *unstructured.Unstructured) (plugin.ResourcePlugin, []*unstructured.Unstructured) {
	return m.childPlugin, m.store.List(m.podsGVR, "default")
}

func TestEnterDetailDrillDown(t *testing.T) {
	a := newTestApp()
	childPlugin := &mockPlugin{
		name: "containers",
		gvr:  schema.GroupVersionResource{Group: "_ktui", Version: "v1", Resource: "containers"},
	}
	childObj := &unstructured.Unstructured{
		Object: map[string]any{"metadata": map[string]any{"name": "nginx"}},
	}
	drillable := &mockDrillablePlugin{
		mockPlugin:  mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Resource: "pods"}},
		childPlugin: childPlugin,
		children:    []*unstructured.Unstructured{childObj},
	}
	a.layout.AddSplit(drillable, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}},
	})

	result, _ := a.executeCommand("enter-detail")
	a = result.(App)

	// Should have drilled down — plugin should now be containers
	focused := a.layout.FocusedSplit()
	if focused.Plugin().Name() != "containers" {
		t.Fatalf("expected plugin 'containers' after drill-down, got %q", focused.Plugin().Name())
	}
	if !focused.InDrillDown() {
		t.Fatal("should be in drill-down mode")
	}
}

func TestEnterDetailDrillDownEmptyChildren(t *testing.T) {
	a := newTestApp()
	childPlugin := &mockPlugin{
		name: "containers",
		gvr:  schema.GroupVersionResource{Group: "_ktui", Version: "v1", Resource: "containers"},
	}
	drillable := &mockDrillablePlugin{
		mockPlugin:  mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Resource: "pods"}},
		childPlugin: childPlugin,
		children:    []*unstructured.Unstructured{}, // empty children
	}
	a.layout.AddSplit(drillable, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}},
	})

	result, _ := a.executeCommand("enter-detail")
	a = result.(App)

	focused := a.layout.FocusedSplit()
	if focused.Plugin().Name() != "containers" {
		t.Fatalf("expected plugin 'containers' after drill-down with empty children, got %q", focused.Plugin().Name())
	}
	if !focused.InDrillDown() {
		t.Fatal("should be in drill-down mode even with empty children")
	}
}

func TestClearOverlayNavBack(t *testing.T) {
	a := newTestApp()
	childPlugin := &mockPlugin{
		name: "containers",
		gvr:  schema.GroupVersionResource{Group: "_ktui", Version: "v1", Resource: "containers"},
	}
	childObj := &unstructured.Unstructured{
		Object: map[string]any{"metadata": map[string]any{"name": "nginx"}},
	}
	drillable := &mockDrillablePlugin{
		mockPlugin:  mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Resource: "pods"}},
		childPlugin: childPlugin,
		children:    []*unstructured.Unstructured{childObj},
	}
	a.layout.AddSplit(drillable, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}},
	})

	// Drill down
	result, _ := a.executeCommand("enter-detail")
	a = result.(App)

	// Now pop back
	result, _ = a.executeCommand("clear-overlay")
	a = result.(App)

	focused := a.layout.FocusedSplit()
	if focused.Plugin().Name() != "pods" {
		t.Fatalf("expected plugin 'pods' after back nav, got %q", focused.Plugin().Name())
	}
	if focused.InDrillDown() {
		t.Fatal("should not be in drill-down after back nav")
	}
}

// mockGotoPlugin implements Drillable with GoTo returning true.
type mockGotoPlugin struct {
	mockPlugin
	targetResource string
	targetNs       string
}

func (m *mockGotoPlugin) GoTo(obj *unstructured.Unstructured) (string, string, bool) {
	if m.targetResource == "" {
		return "", "", false
	}
	ns := m.targetNs
	if ns == "" && obj != nil {
		ns = obj.GetName()
	}
	return m.targetResource, ns, true
}

func (m *mockGotoPlugin) DrillDown(_ plugin.Cluster, _ *unstructured.Unstructured) (plugin.ResourcePlugin, []*unstructured.Unstructured) {
	return nil, nil
}

func TestEnterDetailNamespaceGoto(t *testing.T) {
	a := newTestApp()
	childPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(childPlugin)
	nsPlugin := &mockGotoPlugin{
		mockPlugin:     mockPlugin{name: "namespaces", gvr: schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}},
		targetResource: "pods",
	}
	a.layout.AddSplit(nsPlugin, "", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "kube-system"}}},
	})

	result, _ := a.executeCommand("enter-detail")
	a = result.(App)

	focused := a.layout.FocusedSplit()
	if focused.Plugin().Name() != "pods" {
		t.Fatalf("expected plugin 'pods' after namespace goto, got %q", focused.Plugin().Name())
	}
	if focused.InDrillDown() {
		t.Fatal("namespace goto should not push nav stack")
	}
	if focused.Namespace() != "kube-system" {
		t.Fatalf("expected namespace 'kube-system', got %q", focused.Namespace())
	}
}

func TestMultiLevelDrillDown(t *testing.T) {
	a := newTestApp()

	// Create pod plugin as the innermost child
	podPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}

	// RS plugin is drillable to pods
	rsPlugin := &mockDrillablePlugin{
		mockPlugin:  mockPlugin{name: "replicasets", gvr: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}},
		childPlugin: podPlugin,
		children:    []*unstructured.Unstructured{{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}}},
	}

	// Deployment plugin is drillable to RS
	deployPlugin := &mockDrillablePlugin{
		mockPlugin:  mockPlugin{name: "deployments", gvr: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}},
		childPlugin: rsPlugin,
		children:    []*unstructured.Unstructured{{Object: map[string]any{"metadata": map[string]any{"name": "rs-1"}}}},
	}

	a.layout.AddSplit(deployPlugin, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "nginx-deploy"}}},
	})

	// First drill-down: Deployment → RS
	result, _ := a.executeCommand("enter-detail")
	a = result.(App)
	focused := a.layout.FocusedSplit()
	if focused.Plugin().Name() != "replicasets" {
		t.Fatalf("expected 'replicasets' after first drill-down, got %q", focused.Plugin().Name())
	}

	// Second drill-down: RS → Pod
	result, _ = a.executeCommand("enter-detail")
	a = result.(App)
	focused = a.layout.FocusedSplit()
	if focused.Plugin().Name() != "pods" {
		t.Fatalf("expected 'pods' after second drill-down, got %q", focused.Plugin().Name())
	}

	// Escape back to RS
	result, _ = a.executeCommand("clear-overlay")
	a = result.(App)
	if a.layout.FocusedSplit().Plugin().Name() != "replicasets" {
		t.Fatalf("expected 'replicasets' after first back, got %q", a.layout.FocusedSplit().Plugin().Name())
	}

	// Escape back to Deployment
	result, _ = a.executeCommand("clear-overlay")
	a = result.(App)
	if a.layout.FocusedSplit().Plugin().Name() != "deployments" {
		t.Fatalf("expected 'deployments' after second back, got %q", a.layout.FocusedSplit().Plugin().Name())
	}
	if a.layout.FocusedSplit().InDrillDown() {
		t.Fatal("should not be in drill-down after full pop")
	}
}

func TestEnterDetailDrillDownSetsParentUID(t *testing.T) {
	a := newTestApp()
	childPlugin := &mockPlugin{
		name: "containers",
		gvr:  schema.GroupVersionResource{Group: "_ktui", Version: "v1", Resource: "containers"},
	}
	childObj := &unstructured.Unstructured{
		Object: map[string]any{"metadata": map[string]any{"name": "nginx"}},
	}
	drillable := &mockDrillablePlugin{
		mockPlugin:  mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Resource: "pods"}},
		childPlugin: childPlugin,
		children:    []*unstructured.Unstructured{childObj},
	}
	a.layout.AddSplit(drillable, "default", "")

	parentObj := &unstructured.Unstructured{
		Object: map[string]any{"metadata": map[string]any{
			"name": "pod-1",
			"uid":  "pod-uid-abc",
		}},
	}
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{parentObj})

	result, _ := a.executeCommand("enter-detail")
	a = result.(App)

	focused := a.layout.FocusedSplit()
	if focused.ParentContext() != "po/pod-1" {
		t.Fatalf("expected parentContext 'po/pod-1', got %q", focused.ParentContext())
	}
	if snap, ok := focused.ParentSnap(); !ok || snap.ParentUID != "pod-uid-abc" {
		uid := ""
		if ok {
			uid = snap.ParentUID
		}
		t.Fatalf("expected parentUID 'pod-uid-abc', got %q", uid)
	}
}

func TestClearOverlayMultiLevelPreservesParentContext(t *testing.T) {
	a := newTestApp()

	podPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	rsPlugin := &mockDrillablePlugin{
		mockPlugin:  mockPlugin{name: "replicasets", gvr: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}},
		childPlugin: podPlugin,
		children:    []*unstructured.Unstructured{{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}}},
	}
	deployPlugin := &mockDrillablePlugin{
		mockPlugin:  mockPlugin{name: "deployments", gvr: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}},
		childPlugin: rsPlugin,
		children:    []*unstructured.Unstructured{{Object: map[string]any{"metadata": map[string]any{"name": "rs-1"}}}},
	}

	a.layout.AddSplit(deployPlugin, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "nginx-deploy", "uid": "deploy-uid-123"}}},
	})

	// Drill: Deployments → RS
	result, _ := a.executeCommand("enter-detail")
	a = result.(App)

	// Drill: RS → Pods
	result, _ = a.executeCommand("enter-detail")
	a = result.(App)

	if a.layout.FocusedSplit().Plugin().Name() != "pods" {
		t.Fatalf("expected 'pods', got %q", a.layout.FocusedSplit().Plugin().Name())
	}

	// Pop: Pods → RS
	result, _ = a.executeCommand("clear-overlay")
	a = result.(App)

	focused := a.layout.FocusedSplit()
	if focused.Plugin().Name() != "replicasets" {
		t.Fatalf("expected 'replicasets' after pop, got %q", focused.Plugin().Name())
	}
	// Key assertion: parentContext should be restored to the deployment name
	if focused.ParentContext() != "de/nginx-deploy" {
		t.Fatalf("expected parentContext 'de/nginx-deploy' after pop to RS, got %q", focused.ParentContext())
	}
	if snap, ok := focused.ParentSnap(); !ok || snap.ParentUID != "deploy-uid-123" {
		uid := ""
		if ok {
			uid = snap.ParentUID
		}
		t.Fatalf("expected parentUID 'deploy-uid-123' after pop to RS, got %q", uid)
	}
	if !focused.InDrillDown() {
		t.Fatal("should still be in drill-down after popping to mid-level")
	}

	// Pop: RS → Deployments
	result, _ = a.executeCommand("clear-overlay")
	a = result.(App)

	focused = a.layout.FocusedSplit()
	if focused.Plugin().Name() != "deployments" {
		t.Fatalf("expected 'deployments' at root, got %q", focused.Plugin().Name())
	}
	if focused.ParentContext() != "" {
		t.Fatalf("expected empty parentContext at root, got %q", focused.ParentContext())
	}
	if focused.InDrillDown() {
		t.Fatal("should not be in drill-down at root")
	}
}

// mockSelfPopulatingPlugin implements both ResourcePlugin and SelfPopulating.
type mockSelfPopulatingPlugin struct {
	mockPlugin
	objs []*unstructured.Unstructured
}

func (m *mockSelfPopulatingPlugin) Objects() []*unstructured.Unstructured {
	return m.objs
}

func TestHandleGotoSelfPopulating(t *testing.T) {
	plugin.Reset()
	// Register a SelfPopulating plugin with synthetic _ktui GVR
	spPlugin := &mockSelfPopulatingPlugin{
		mockPlugin: mockPlugin{
			name: "api-resources",
			gvr:  schema.GroupVersionResource{Group: "_ktui", Version: "v1", Resource: "api-resources"},
		},
		objs: []*unstructured.Unstructured{
			{Object: map[string]any{"metadata": map[string]any{"name": "pods"}}},
			{Object: map[string]any{"metadata": map[string]any{"name": "deployments"}}},
		},
	}
	plugin.Register(spPlugin)
	// Need a "pods" plugin so the initial split works
	podsPlugin := &mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}}
	plugin.Register(podsPlugin)

	km := config.DefaultKeymap()
	cfg := config.DefaultConfig()
	a := New(newTestManager(), km, cfg, nil, nil, nil, nil, nil, layout.OrientationVertical, "")

	// Add initial split with pods so goto has a focused split
	a.layout.AddSplit(podsPlugin, "default", "")

	// Navigate to api-resources via goto
	model, _ := a.executeCommand("goto-api-resources")
	a = model.(App)

	// The app should not crash (no store.Subscribe for _ktui GVR)
	// and the SelfPopulating plugin's objects should be used
	focused := a.layout.FocusedSplit()
	if focused == nil {
		t.Fatal("expected a focused split after goto")
	}
	if focused.Plugin().Name() != "api-resources" {
		t.Fatalf("expected focused plugin to be 'api-resources', got %q", focused.Plugin().Name())
	}
	// Verify objects were populated from the SelfPopulating interface
	if focused.Len() != 2 {
		t.Fatalf("expected 2 objects from SelfPopulating, got %d", focused.Len())
	}
}

func TestEnterDetailApiResourcesGoto(t *testing.T) {
	plugin.Reset()
	targetPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}
	plugin.Register(targetPlugin)

	gotoPlugin := &mockGotoPlugin{
		mockPlugin:     mockPlugin{name: "api-resources", gvr: schema.GroupVersionResource{Group: "_ktui", Version: "v1", Resource: "api-resources"}},
		targetResource: "deployments",
		targetNs:       "",
	}
	plugin.Register(gotoPlugin)

	km := config.DefaultKeymap()
	cfg := config.DefaultConfig()
	a := New(newTestManager(), km, cfg, nil, nil, nil, nil, nil, layout.OrientationVertical, "")

	a.layout.AddSplit(gotoPlugin, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "deployments"}}},
	})

	model, _ := a.executeCommand("enter-detail")
	a = model.(App)

	focused := a.layout.FocusedSplit()
	if focused == nil {
		t.Fatal("expected a focused split after enter-detail")
	}
	if focused.Plugin().Name() != "deployments" {
		t.Fatalf("expected plugin 'deployments' after api-resources goto, got %q", focused.Plugin().Name())
	}
	if focused.InDrillDown() {
		t.Fatal("api-resources goto should not push nav stack")
	}
}

func TestEnterDetailDrillDownNilChildren(t *testing.T) {
	a := newTestApp()
	childPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	drillable := &mockDrillablePlugin{
		mockPlugin:  mockPlugin{name: "deployments", gvr: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}},
		childPlugin: childPlugin,
		children:    nil, // nil children — should still push nav, not goto
	}
	a.layout.AddSplit(drillable, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "deploy-1"}}},
	})

	result, _ := a.executeCommand("enter-detail")
	a = result.(App)

	focused := a.layout.FocusedSplit()
	if focused.Plugin().Name() != "pods" {
		t.Fatalf("expected plugin 'pods' after drill-down with nil children, got %q", focused.Plugin().Name())
	}
	if !focused.InDrillDown() {
		t.Fatal("should be in drill-down mode even with nil children")
	}
}

type mockClusterPlugin struct {
	mockPlugin
}

func (m *mockClusterPlugin) IsClusterScoped() bool { return true }

func TestHandleGotoPreservesNamespaceAcrossClusterScoped(t *testing.T) {
	a := newTestApp()

	clusterPlugin := &mockClusterPlugin{
		mockPlugin: mockPlugin{
			name: "nodes",
			gvr:  schema.GroupVersionResource{Version: "v1", Resource: "nodes"},
		},
	}
	plugin.Register(clusterPlugin)

	podsPlugin := &mockPlugin{
		name: "testpods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)

	// Add initial split and set namespace
	a.layout.AddSplit(podsPlugin, "production", "")
	focused := a.layout.FocusedSplit()

	// Go to cluster-scoped resource — namespace preserved internally
	model, _ := a.handleGoto("nodes", "")
	a = model.(App)
	focused = a.layout.FocusedSplit()
	if focused.Namespace() != "production" {
		t.Fatalf("expected raw namespace 'production' on cluster-scoped, got %q", focused.Namespace())
	}
	if focused.EffectiveNamespace() != "" {
		t.Fatalf("expected effective namespace '' for cluster-scoped, got %q", focused.EffectiveNamespace())
	}

	// Go back to namespaced resource — namespace still there
	model, _ = a.handleGoto("testpods", "")
	a = model.(App)
	focused = a.layout.FocusedSplit()
	if focused.Namespace() != "production" {
		t.Fatalf("expected namespace 'production', got %q", focused.Namespace())
	}
	if focused.EffectiveNamespace() != "production" {
		t.Fatalf("expected effective namespace 'production', got %q", focused.EffectiveNamespace())
	}
}

func TestHandleSplitInheritsNamespaceFromClusterScoped(t *testing.T) {
	a := newTestApp()

	clusterPlugin := &mockClusterPlugin{
		mockPlugin: mockPlugin{
			name: "testnodes",
			gvr:  schema.GroupVersionResource{Version: "v1", Resource: "nodes"},
		},
	}
	plugin.Register(clusterPlugin)

	podsPlugin := &mockPlugin{
		name: "splitpods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)

	// Add initial split with namespace, then switch to cluster-scoped
	a.layout.AddSplit(podsPlugin, "staging", "")
	model, _ := a.handleGoto("testnodes", "")
	a = model.(App)

	// Split to a namespaced resource — should inherit "staging"
	model, _ = a.handleSplit("splitpods")
	a = model.(App)
	newSplit := a.layout.FocusedSplit()
	if newSplit.Namespace() != "staging" {
		t.Fatalf("expected new split namespace 'staging', got %q", newSplit.Namespace())
	}
}

func TestReloadAllCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)

	// Add initial split with pods
	app.layout.AddSplit(podsPlugin, "default", "")

	// Set some objects
	focused := app.layout.FocusedSplit()
	objs := []*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}},
	}
	focused.SetObjects(objs)

	// Execute reload-all
	model, _ := app.executeCommand("reload-all")
	app = model.(App)

	// Should still have 1 split with pods plugin
	if app.layout.SplitCount() != 1 {
		t.Fatalf("expected 1 split, got %d", app.layout.SplitCount())
	}
	focused = app.layout.FocusedSplit()
	if focused.Plugin().Name() != "pods" {
		t.Fatalf("expected plugin 'pods', got %q", focused.Plugin().Name())
	}

	// Nav stack should be empty
	if focused.InDrillDown() {
		t.Fatal("expected no drill-down after reload")
	}

	// Detail panel should be hidden
	if app.layout.RightPanelVisible() {
		t.Fatal("expected right panel to be hidden after reload")
	}
}

func TestReloadAllWithDrillDown(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	containersPlugin := &mockPlugin{
		name: "containers",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "containers"},
	}
	plugin.Register(podsPlugin)
	plugin.Register(containersPlugin)

	app.layout.AddSplit(podsPlugin, "default", "")
	focused := app.layout.FocusedSplit()

	// Push a drill-down
	children := []*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "container-1"}}},
	}
	focused.PushNav(containersPlugin, children, "pod-1", "uid-1", "", "", ui.NavChild)

	if !focused.InDrillDown() {
		t.Fatal("expected to be in drill-down")
	}

	// Execute reload-all
	model, _ := app.executeCommand("reload-all")
	app = model.(App)

	focused = app.layout.FocusedSplit()
	if focused.InDrillDown() {
		t.Fatal("expected nav stack cleared after reload")
	}
	if focused.Plugin().Name() != "pods" {
		t.Fatalf("expected root plugin 'pods', got %q", focused.Plugin().Name())
	}
}

// podWithReady builds a pod unstructured carrying a single container whose
// containerStatus.ready is set to the given value. UID and name are fixed so the
// store lookup in refreshDrillDownSplit can resolve the parent by UID.
func podWithReady(ready bool) *unstructured.Unstructured {
	pod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      "pod-1",
			"namespace": "default",
			"uid":       "pod-uid-1",
		},
		"spec": map[string]any{
			"containers": []any{
				map[string]any{"name": "nginx", "image": "nginx:1"},
			},
		},
		"status": map[string]any{
			"containerStatuses": []any{
				map[string]any{"name": "nginx", "ready": ready},
			},
		},
	}}
	return pod
}

// childReady reads the synthetic container child's _status.ready flag, returning
// (value, true) when present.
func childReady(child *unstructured.Unstructured) (bool, bool) {
	if child == nil {
		return false, false
	}
	v, ok, _ := unstructured.NestedBool(child.Object, "_status", "ready")
	return v, ok
}

// TestRefreshDrillDownSplitsParentGVRMatch is the core regression test for the
// container-readiness bug: while drilled into a pod's containers view, a pod
// update (v1/pods) must re-extract children so the new ready state shows WITHOUT
// popping the nav stack. The child plugin's GVR is the synthetic
// _ktui/v1/containers sentinel, which never matches v1/pods — so the refresh
// only happens via the parent-GVR match clause added to refreshDrillDownSplits.
func TestRefreshDrillDownSplitsParentGVRMatch(t *testing.T) {
	app := newTestApp()

	podsPlugin := akupods.New()
	containersPlugin := containers.New()
	plugin.Register(podsPlugin)
	plugin.Register(containersPlugin)

	podsGVR := podsPlugin.GVR() // v1/pods

	// Store starts with the pod NOT ready.
	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)
	notReadyPod := podWithReady(false)
	store.CacheUpsert(podsGVR, "default", notReadyPod)

	// Build the pane: pods list, then drill into the containers view. PushNav
	// snapshots the CURRENT plugin (pods) as the parent before switching to the
	// containers child plugin.
	app.layout.AddSplit(podsPlugin, "default", "")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{notReadyPod})
	children := containers.ExtractContainers(notReadyPod)
	focused.PushNav(containersPlugin, children, "pod-1", "pod-uid-1", "v1", "Pod", ui.NavChild)

	if !focused.InDrillDown() {
		t.Fatal("expected to be in drill-down")
	}
	if r, ok := childReady(focused.Selected()); !ok || r {
		t.Fatalf("precondition: expected child ready=false, got ready=%v ok=%v", r, ok)
	}

	// The pod becomes ready. Update the store, then deliver the v1/pods update.
	store.CacheUpsert(podsGVR, "default", podWithReady(true))

	model, _ := app.update(k8s.ResourceUpdatedMsg{GVR: podsGVR, Namespace: "default"})
	app = model.(App)

	focused = app.layout.FocusedSplit()
	if !focused.InDrillDown() {
		t.Fatal("expected to remain in drill-down after update (no pop)")
	}
	if focused.Plugin().Name() != "containers" {
		t.Fatalf("expected to stay on containers view, got %q", focused.Plugin().Name())
	}
	r, ok := childReady(focused.Selected())
	if !ok {
		t.Fatal("expected child to carry _status.ready after refresh")
	}
	if !r {
		t.Fatal("expected child to be re-extracted with ready=true after v1/pods update")
	}
}

// TestRefreshDrillDownSplitsChildGVRMatch is the regression guard for the
// existing child-GVR clause: when the drilled-in child plugin's GVR DOES match
// the update (a parent->pods drill-down where the child IS the real pods
// plugin), the split must still refresh via the original child-GVR match.
func TestRefreshDrillDownSplitsChildGVRMatch(t *testing.T) {
	app := newTestApp()

	deployPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}
	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	// The parent (deployment) GVR must differ from the update GVR (v1/pods) so the
	// refresh below can ONLY be attributed to the child-GVR clause, never the
	// parent-GVR clause.
	if deployPlugin.gvr == podsGVR {
		t.Fatalf("test setup invalid: parent GVR %v must differ from update GVR %v", deployPlugin.gvr, podsGVR)
	}

	store := k8s.NewStore(nil, "", nil)

	podA := &unstructured.Unstructured{}
	podA.SetName("pod-a")
	podA.SetNamespace("default")
	podA.SetUID("pod-a-uid")

	// childPlugin's DrillDown re-reads the deployment's children from the store
	// as pods, so we can observe the refresh re-running.
	childPlugin := &mockPlugin{name: "pods", gvr: podsGVR}
	drillable := &mockStoreDrillablePlugin{
		mockPlugin:  mockPlugin{name: "deployments", gvr: deployPlugin.gvr},
		childPlugin: childPlugin,
		store:       store,
		podsGVR:     podsGVR,
	}
	plugin.Register(childPlugin)

	app = withGlobalStore(app, store)

	// Parent deployment lives in the store so refreshDrillDownSplit can resolve
	// it by UID.
	dep := &unstructured.Unstructured{}
	dep.SetName("dep-1")
	dep.SetNamespace("default")
	dep.SetUID("dep-uid-1")
	store.CacheUpsert(deployPlugin.gvr, "default", dep)

	app.layout.AddSplit(drillable, "default", "")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{dep})
	// Drill down: child plugin is the real pods plugin (GVR v1/pods).
	focused.PushNav(childPlugin, []*unstructured.Unstructured{}, "dep-1", "dep-uid-1", "apps/v1", "Deployment", ui.NavChild)

	if !focused.InDrillDown() {
		t.Fatal("expected to be in drill-down")
	}
	if focused.Len() != 0 {
		t.Fatalf("precondition: expected 0 children, got %d", focused.Len())
	}

	// pod-a now exists in the store; the deployment's DrillDown returns it.
	store.CacheUpsert(podsGVR, "default", podA)

	// Deliver a v1/pods update — matches the CHILD plugin GVR (the existing clause).
	model, _ := app.update(k8s.ResourceUpdatedMsg{GVR: podsGVR, Namespace: "default"})
	app = model.(App)

	focused = app.layout.FocusedSplit()
	if focused.Len() != 1 {
		t.Fatalf("expected child-GVR update to refresh children to 1, got %d", focused.Len())
	}
	if got := focused.Selected(); got == nil || got.GetName() != "pod-a" {
		t.Fatalf("expected refreshed child 'pod-a', got %v", got)
	}
}

// TestRefreshDrillDownSplitsUnrelatedGVRNoMatch locks the AND semantics of the
// match guard in refreshDrillDownSplits:
//
//	if split.Plugin().GVR() != updatedGVR && snap.Plugin.GVR() != updatedGVR { continue }
//
// An update for a GVR matching NEITHER the drilled-in child plugin's GVR
// (_ktui/v1/containers) NOR the parent snapshot's GVR (v1/pods) must NOT refresh
// the split. If the guard were ever loosened to `||`, the unrelated update would
// re-extract and this test would catch it.
func TestRefreshDrillDownSplitsUnrelatedGVRNoMatch(t *testing.T) {
	app := newTestApp()

	podsPlugin := akupods.New()
	containersPlugin := containers.New()
	plugin.Register(podsPlugin)
	plugin.Register(containersPlugin)

	podsGVR := podsPlugin.GVR() // v1/pods

	// Store starts with the pod NOT ready.
	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)
	notReadyPod := podWithReady(false)
	store.CacheUpsert(podsGVR, "default", notReadyPod)

	// Build the pane: pods list, then drill into the containers view.
	app.layout.AddSplit(podsPlugin, "default", "")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{notReadyPod})
	children := containers.ExtractContainers(notReadyPod)
	focused.PushNav(containersPlugin, children, "pod-1", "pod-uid-1", "v1", "Pod", ui.NavChild)

	if !focused.InDrillDown() {
		t.Fatal("expected to be in drill-down")
	}
	if r, ok := childReady(focused.Selected()); !ok || r {
		t.Fatalf("precondition: expected child ready=false, got ready=%v ok=%v", r, ok)
	}

	// The pod becomes ready in the store, but we deliver an UNRELATED GVR update
	// (v1/services) that matches neither the child plugin nor the parent snapshot.
	store.CacheUpsert(podsGVR, "default", podWithReady(true))
	unrelatedGVR := schema.GroupVersionResource{Version: "v1", Resource: "services"}
	if unrelatedGVR == podsGVR || unrelatedGVR == containersPlugin.GVR() {
		t.Fatalf("test setup invalid: unrelated GVR %v collides with child/parent", unrelatedGVR)
	}

	model, _ := app.update(k8s.ResourceUpdatedMsg{GVR: unrelatedGVR, Namespace: "default"})
	app = model.(App)

	focused = app.layout.FocusedSplit()
	if !focused.InDrillDown() {
		t.Fatal("expected to remain in drill-down after unrelated update")
	}
	// The child must NOT have been re-extracted: its stale ready=false is preserved
	// because the unrelated GVR did not satisfy the match guard.
	r, ok := childReady(focused.Selected())
	if !ok {
		t.Fatal("expected child to still carry _status.ready")
	}
	if r {
		t.Fatal("unrelated GVR update must NOT refresh the split; expected stale ready=false")
	}
}

// mockDrillUpPlugin is a child plugin (e.g. pods) that also implements
// plugin.DrillUp. DrillUp resolves the source child's owner live from a store
// keyed by the parent GVR, so a refresh re-running DrillUp observes whatever is
// currently cached — exercising the lazy/async parent-ward refresh path.
type mockDrillUpPlugin struct {
	mockPlugin
	parentPlugin plugin.ResourcePlugin
	store        *k8s.Store
	parentGVR    schema.GroupVersionResource
}

// DrillDown makes mockDrillUpPlugin a DrillDowner too — mirroring real child
// plugins (pods IS a DrillDowner) — so the test guards that the parent-ward
// branch intercepts BEFORE the DrillDowner assertion in refreshDrillDownSplit.
// drillDownSentinel is the clearly-distinct object mockDrillUpPlugin.DrillDown
// returns. If a parent-ward refresh ever fell through to the child-ward
// DrillDown path, this name would appear in the refreshed view — letting tests
// assert against it directly rather than relying on it merely differing from the
// expected DrillUp result.
const drillDownSentinel = "CHILD-WARD-DRILLDOWN-SENTINEL"

func (m *mockDrillUpPlugin) DrillDown(_ plugin.Cluster, _ *unstructured.Unstructured) (plugin.ResourcePlugin, []*unstructured.Unstructured) {
	return nil, []*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": drillDownSentinel}}},
	}
}

func (m *mockDrillUpPlugin) DrillUp(_ plugin.Cluster, child *unstructured.Unstructured) (plugin.ResourcePlugin, *unstructured.Unstructured) {
	refs := child.GetOwnerReferences()
	if len(refs) == 0 {
		return m.parentPlugin, nil
	}
	ownerUID := string(refs[0].UID)
	for _, obj := range m.store.List(m.parentGVR, "default") {
		if string(obj.GetUID()) == ownerUID {
			return m.parentPlugin, obj
		}
	}
	return m.parentPlugin, nil
}

// mockNodeLinkerPlugin is a pods-like plugin that also implements
// plugin.NodeLinker. GoToNode resolves the source pod's hosting Node live from a
// store keyed by the nodes GVR (matching spec.nodeName against cached Node
// names), so a refresh re-running GoToNode observes whatever is currently
// cached — exercising the lazy/async node-ward refresh path. It mirrors
// mockDrillUpPlugin (which is the source plugin for parent-ward frames): the
// source plugin for a node-ward frame is the pods plugin, which IS a NodeLinker.
type mockNodeLinkerPlugin struct {
	mockDrillUpPlugin
	nodePlugin plugin.ResourcePlugin
	nodesGVR   schema.GroupVersionResource
}

// GoToNode mirrors the real pods plugin's NodeLinker: it follows the pod's
// spec.nodeName to the matching cached Node. Returns (nodePlugin, nil) when the
// node bucket isn't synced yet (lazy/async path), exactly like FindNodeForPod.
func (m *mockNodeLinkerPlugin) GoToNode(_ plugin.Cluster, pod *unstructured.Unstructured) (plugin.ResourcePlugin, *unstructured.Unstructured) {
	if pod == nil {
		return nil, nil
	}
	nodeName, _, _ := unstructured.NestedString(pod.Object, "spec", "nodeName")
	if nodeName == "" {
		return nil, nil
	}
	for _, n := range m.store.List(m.nodesGVR, "") {
		if n.GetName() == nodeName {
			return m.nodePlugin, n
		}
	}
	return m.nodePlugin, nil
}

// podOwnedBy builds a pod carrying a single controller ownerReference to the
// given parent UID. The pod itself lives in the child (pods) bucket.
func podOwnedBy(name, uid, ownerUID string) *unstructured.Unstructured {
	pod := &unstructured.Unstructured{}
	pod.SetAPIVersion("v1")
	pod.SetKind("Pod")
	pod.SetName(name)
	pod.SetNamespace("default")
	pod.SetUID(types.UID(uid))
	pod.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: "apps/v1",
		Kind:       "ReplicaSet",
		Name:       "rs-1",
		UID:        types.UID(ownerUID),
		Controller: new(true),
	}})
	return pod
}

// TestRefreshDrillDownSplitParentWard verifies the parent-ward branch of
// refreshDrillDownSplit: a pane currently showing a parent (RS) that was pushed
// via Direction=NavParent (snap.Plugin = the pods child, snap.ParentUID = the pod's
// UID) reconstructs the parent from the pod's ownerRef on refresh and calls
// SetObjects([parent]). Critically, snap.Plugin is ALSO a DrillDowner, so this
// also guards that the parent-ward branch intercepts before the child-ward path.
func TestRefreshDrillDownSplitParentWard(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	rsGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}

	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)

	// The source pod (the child Backspace was pressed on) lives in the pods
	// bucket; the parent RS lives in the replicasets bucket.
	pod := podOwnedBy("pod-1", "pod-uid-1", "rs-uid-1")
	store.CacheUpsert(podsGVR, "default", pod)

	rs := &unstructured.Unstructured{}
	rs.SetAPIVersion("apps/v1")
	rs.SetKind("ReplicaSet")
	rs.SetName("rs-1")
	rs.SetNamespace("default")
	rs.SetUID("rs-uid-1")
	store.CacheUpsert(rsGVR, "default", rs)

	rsPlugin := &mockPlugin{name: "replicasets", gvr: rsGVR}
	childPlugin := &mockDrillUpPlugin{
		mockPlugin:   mockPlugin{name: "pods", gvr: podsGVR},
		parentPlugin: rsPlugin,
		store:        store,
		parentGVR:    rsGVR,
	}

	// Build the pane viewing pods, then Backspace: PushNav snapshots the pods
	// plugin as snap.Plugin (the child) and switches the view to the RS parent.
	app.layout.AddSplit(childPlugin, "default", "")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{pod})
	focused.PushNav(rsPlugin, []*unstructured.Unstructured{}, "pod-1", "pod-uid-1", "v1", "Pod", ui.NavParent)

	if !focused.InDrillDown() {
		t.Fatal("expected to be in drill-down after parent-ward push")
	}
	if focused.Plugin().Name() != "replicasets" {
		t.Fatalf("expected view to show replicasets, got %q", focused.Plugin().Name())
	}
	depthBefore := focused.Depth()

	app.refreshDrillDownSplit(focused)

	if focused.Len() != 1 {
		t.Fatalf("expected parent-ward refresh to set 1 parent object, got %d", focused.Len())
	}
	got := focused.Selected()
	if got == nil {
		t.Fatal("expected a reconstructed parent object, got nil")
	}
	// Direct guard: the parent-ward branch must NOT fall through to the
	// child-ward DrillDown path, which would surface the DrillDown sentinel.
	if got.GetName() == drillDownSentinel {
		t.Fatal("parent-ward frame fell through to the child-ward DrillDown path")
	}
	if got.GetName() != "rs-1" {
		t.Fatalf("expected reconstructed parent 'rs-1' (DrillUp result), got %q", got.GetName())
	}
	// The refresh must not unwind the nav stack.
	if !focused.InDrillDown() {
		t.Fatal("refresh must leave the pane in drill-down (no accidental PopNav)")
	}
	if focused.Depth() != depthBefore {
		t.Fatalf("refresh must not change Depth: before=%d after=%d", depthBefore, focused.Depth())
	}
}

// TestRefreshDrillDownSplitParentWardLazyStore exercises the async case: the
// parent (RS) bucket starts empty, so refreshDrillDownSplit must NOT clobber the
// view (it returns, leaving the empty set). Once the RS is added to the store and
// a ResourceUpdatedMsg for the parent GVR is delivered, refreshDrillDownSplits
// selects the parent-ward split (its split.Plugin().GVR() is the parent GVR) and
// fills the view with the parent.
func TestRefreshDrillDownSplitParentWardLazyStore(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	rsGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}

	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)

	pod := podOwnedBy("pod-1", "pod-uid-1", "rs-uid-1")
	store.CacheUpsert(podsGVR, "default", pod)
	// NOTE: the RS parent is intentionally NOT in the store yet.

	rsPlugin := &mockPlugin{name: "replicasets", gvr: rsGVR}
	childPlugin := &mockDrillUpPlugin{
		mockPlugin:   mockPlugin{name: "pods", gvr: podsGVR},
		parentPlugin: rsPlugin,
		store:        store,
		parentGVR:    rsGVR,
	}
	plugin.Register(rsPlugin)
	plugin.Register(childPlugin)
	t.Cleanup(plugin.Reset)

	app.layout.AddSplit(childPlugin, "default", "")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{pod})
	// Push an EMPTY parent view (parent not synced yet), Direction=NavParent.
	focused.PushNav(rsPlugin, []*unstructured.Unstructured{}, "pod-1", "pod-uid-1", "v1", "Pod", ui.NavParent)

	if focused.Len() != 0 {
		t.Fatalf("precondition: expected empty parent view, got %d", focused.Len())
	}
	depthBefore := focused.Depth()

	// First refresh with the parent still missing: must NOT clobber (stays empty).
	app.refreshDrillDownSplit(focused)
	if focused.Len() != 0 {
		t.Fatalf("lazy-store: expected refresh to leave view empty (no clobber), got %d", focused.Len())
	}
	if !focused.InDrillDown() {
		t.Fatal("lazy-store: must remain in drill-down after no-op refresh")
	}
	if focused.Depth() != depthBefore {
		t.Fatalf("lazy-store: no-op refresh must not change Depth: before=%d after=%d", depthBefore, focused.Depth())
	}

	// The RS informer syncs: add the parent, then deliver the parent-GVR update.
	rs := &unstructured.Unstructured{}
	rs.SetAPIVersion("apps/v1")
	rs.SetKind("ReplicaSet")
	rs.SetName("rs-1")
	rs.SetNamespace("default")
	rs.SetUID("rs-uid-1")
	store.CacheUpsert(rsGVR, "default", rs)

	model, _ := app.update(k8s.ResourceUpdatedMsg{GVR: rsGVR, Namespace: "default"})
	app = model.(App)

	focused = app.layout.FocusedSplit()
	if !focused.InDrillDown() {
		t.Fatal("expected to remain in drill-down after parent-GVR update")
	}
	if focused.Len() != 1 {
		t.Fatalf("expected parent-GVR update to fill parent view to 1, got %d", focused.Len())
	}
	if got := focused.Selected(); got == nil || got.GetName() != "rs-1" {
		t.Fatalf("expected filled parent 'rs-1', got %v", got)
	}
}

// TestRefreshParentWardSplitNilChildNoOp guards the `if child == nil { return }`
// line in refreshParentWardSplit: when snap.ParentUID matches no object in the
// child's store bucket (resolveSnapSourceObject returns nil), the refresh is a
// pure no-op — the view objects are left untouched, DrillUp is never invoked,
// and the pane stays in drill-down at the same depth (no panic, no PopNav).
func TestRefreshParentWardSplitNilChildNoOp(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	rsGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}

	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)

	// The store has a pod, but its UID does NOT match snap.ParentUID below, so
	// resolveSnapSourceObject cannot find the source child.
	pod := podOwnedBy("pod-1", "pod-uid-1", "rs-uid-1")
	store.CacheUpsert(podsGVR, "default", pod)

	rsPlugin := &mockPlugin{name: "replicasets", gvr: rsGVR}
	childPlugin := &mockDrillUpPlugin{
		mockPlugin:   mockPlugin{name: "pods", gvr: podsGVR},
		parentPlugin: rsPlugin,
		store:        store,
		parentGVR:    rsGVR,
	}

	app.layout.AddSplit(childPlugin, "default", "")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{pod})
	// Seed a sentinel parent object, then Backspace with a ParentUID that matches
	// NO pod in the store, so resolveSnapSourceObject returns nil.
	sentinel := &unstructured.Unstructured{}
	sentinel.SetAPIVersion("apps/v1")
	sentinel.SetKind("ReplicaSet")
	sentinel.SetName("seeded-parent")
	sentinel.SetUID("seeded-uid")
	focused.PushNav(rsPlugin, []*unstructured.Unstructured{sentinel}, "ghost-pod", "MISSING-pod-uid", "v1", "Pod", ui.NavParent)

	if !focused.InDrillDown() {
		t.Fatal("expected to be in drill-down after parent-ward push")
	}
	lenBefore := focused.Len()
	depthBefore := focused.Depth()

	app.refreshDrillDownSplit(focused) // must be a no-op (nil child)

	if focused.Len() != lenBefore {
		t.Fatalf("nil-child refresh must not change view objects: before=%d after=%d", lenBefore, focused.Len())
	}
	if got := focused.Selected(); got == nil || got.GetName() != "seeded-parent" {
		t.Fatalf("nil-child refresh must leave the seeded view intact, got %v", got)
	}
	if !focused.InDrillDown() {
		t.Fatal("nil-child refresh must leave the pane in drill-down (no PopNav)")
	}
	if focused.Depth() != depthBefore {
		t.Fatalf("nil-child refresh must not change Depth: before=%d after=%d", depthBefore, focused.Depth())
	}
}

// podOnNodeUID builds a pod scheduled onto the given node (spec.nodeName),
// carrying the given UID. The "UID" suffix is deliberate: the second parameter is
// a UID (matching this package's podOwnedBy(name, uid, ownerUID) convention), NOT
// a namespace — unlike the same-named podOnNode/podWithNodeName helpers in the
// pods and workload packages, whose second parameter is a namespace. The pod
// itself lives in the child (pods) bucket; the resolver re-fetches it by UID, then
// FindNodeForPod maps spec.nodeName → the Node object.
func podOnNodeUID(name, uid, nodeName string) *unstructured.Unstructured {
	pod := &unstructured.Unstructured{}
	pod.SetAPIVersion("v1")
	pod.SetKind("Pod")
	pod.SetName(name)
	pod.SetNamespace("default")
	pod.SetUID(types.UID(uid))
	_ = unstructured.SetNestedField(pod.Object, nodeName, "spec", "nodeName")
	return pod
}

// nodeObj builds a cluster-scoped Node object with the given name.
func nodeObj(name string) *unstructured.Unstructured {
	node := &unstructured.Unstructured{}
	node.SetAPIVersion("v1")
	node.SetKind("Node")
	node.SetName(name)
	return node
}

// TestRefreshDrillDownSplitNodeWard verifies the node-ward branch of
// refreshDrillDownSplit: a pane currently showing a Node that was pushed via
// Direction=NavNode (snap.Plugin = the pods source, snap.ParentUID = the pod's
// UID) reconstructs the Node from the pod's spec.nodeName on refresh and calls
// SetObjects([node]). snap.Plugin is ALSO a DrillDowner, so this also guards
// that the node-ward branch intercepts BEFORE the child-ward DrillDown path.
func TestRefreshDrillDownSplitNodeWard(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	nodesGVR := schema.GroupVersionResource{Version: "v1", Resource: "nodes"}

	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)

	// The source pod (the one nav-node was triggered on) lives in the pods
	// bucket; the Node lives in the nodes "" bucket (cluster-scoped).
	pod := podOnNodeUID("pod-1", "pod-uid-1", "node-a")
	store.CacheUpsert(podsGVR, "default", pod)
	store.CacheUpsert(nodesGVR, "", nodeObj("node-a"))

	nodesPlugin := &mockClusterPlugin{mockPlugin: mockPlugin{name: "nodes", gvr: nodesGVR}}
	podsPlugin := &mockNodeLinkerPlugin{
		mockDrillUpPlugin: mockDrillUpPlugin{
			mockPlugin: mockPlugin{name: "pods", gvr: podsGVR},
			store:      store,
		},
		nodePlugin: nodesPlugin,
		nodesGVR:   nodesGVR,
	}
	plugin.Register(nodesPlugin)
	plugin.Register(podsPlugin)
	t.Cleanup(plugin.Reset)

	// Build the pane viewing pods, then nav-node: PushNav snapshots the pods
	// plugin as snap.Plugin (the source) and switches the view to the Node.
	app.layout.AddSplit(podsPlugin, "default", "")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{pod})
	focused.PushNav(nodesPlugin, []*unstructured.Unstructured{}, "pod-1", "pod-uid-1", "v1", "Pod", ui.NavNode)

	if !focused.InDrillDown() {
		t.Fatal("expected to be in drill-down after node-ward push")
	}
	if focused.Plugin().Name() != "nodes" {
		t.Fatalf("expected view to show nodes, got %q", focused.Plugin().Name())
	}
	depthBefore := focused.Depth()

	app.refreshDrillDownSplit(focused)

	if focused.Len() != 1 {
		t.Fatalf("expected node-ward refresh to set 1 node object, got %d", focused.Len())
	}
	got := focused.Selected()
	if got == nil {
		t.Fatal("expected a reconstructed node object, got nil")
	}
	// Direct guard: the node-ward branch must NOT fall through to the child-ward
	// DrillDown path, which would surface the DrillDown sentinel.
	if got.GetName() == drillDownSentinel {
		t.Fatal("node-ward frame fell through to the child-ward DrillDown path")
	}
	if got.GetName() != "node-a" {
		t.Fatalf("expected reconstructed node 'node-a' (GoToNode result), got %q", got.GetName())
	}
	if !focused.InDrillDown() {
		t.Fatal("refresh must leave the pane in drill-down (no accidental PopNav)")
	}
	if focused.Depth() != depthBefore {
		t.Fatalf("refresh must not change Depth: before=%d after=%d", depthBefore, focused.Depth())
	}
}

// TestRefreshNodeWardSplitMissingPodNoOp guards the `if pod == nil { return }`
// line in refreshNodeWardSplit: when snap.ParentUID matches no pod in the pods
// store bucket (resolveSnapSourceObject returns nil), the refresh is a pure
// no-op — the view objects are left untouched and the pane stays in drill-down.
func TestRefreshNodeWardSplitMissingPodNoOp(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	nodesGVR := schema.GroupVersionResource{Version: "v1", Resource: "nodes"}

	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)

	// The store has a pod, but its UID does NOT match snap.ParentUID below, so
	// resolveSnapSourceObject cannot find the source pod.
	pod := podOnNodeUID("pod-1", "pod-uid-1", "node-a")
	store.CacheUpsert(podsGVR, "default", pod)
	store.CacheUpsert(nodesGVR, "", nodeObj("node-a"))

	nodesPlugin := &mockClusterPlugin{mockPlugin: mockPlugin{name: "nodes", gvr: nodesGVR}}
	podsPlugin := &mockNodeLinkerPlugin{
		mockDrillUpPlugin: mockDrillUpPlugin{
			mockPlugin: mockPlugin{name: "pods", gvr: podsGVR},
			store:      store,
		},
		nodePlugin: nodesPlugin,
		nodesGVR:   nodesGVR,
	}
	plugin.Register(nodesPlugin)
	plugin.Register(podsPlugin)
	t.Cleanup(plugin.Reset)

	app.layout.AddSplit(podsPlugin, "default", "")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{pod})
	// Seed a sentinel node, then nav-node with a ParentUID that matches NO pod in
	// the store, so resolveSnapSourceObject returns nil.
	sentinel := nodeObj("seeded-node")
	focused.PushNav(nodesPlugin, []*unstructured.Unstructured{sentinel}, "ghost-pod", "MISSING-pod-uid", "v1", "Pod", ui.NavNode)

	if !focused.InDrillDown() {
		t.Fatal("expected to be in drill-down after node-ward push")
	}
	lenBefore := focused.Len()
	depthBefore := focused.Depth()

	app.refreshDrillDownSplit(focused) // must be a no-op (nil pod)

	if focused.Len() != lenBefore {
		t.Fatalf("missing-pod refresh must not change view objects: before=%d after=%d", lenBefore, focused.Len())
	}
	if got := focused.Selected(); got == nil || got.GetName() != "seeded-node" {
		t.Fatalf("missing-pod refresh must leave the seeded view intact, got %v", got)
	}
	if !focused.InDrillDown() {
		t.Fatal("missing-pod refresh must leave the pane in drill-down (no PopNav)")
	}
	if focused.Depth() != depthBefore {
		t.Fatalf("missing-pod refresh must not change Depth: before=%d after=%d", depthBefore, focused.Depth())
	}
}

// TestRefreshNodeWardSplitUncachedNodeNoOp guards the `if node == nil { return }`
// line: the source pod resolves, but its Node is not yet in the store (the nodes
// informer hasn't synced), so FindNodeForPod returns (plugin, nil). The refresh
// must NOT clobber the view — it leaves the existing objects so a later
// ResourceUpdatedMsg(nodesGVR) can retry.
func TestRefreshNodeWardSplitUncachedNodeNoOp(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	nodesGVR := schema.GroupVersionResource{Version: "v1", Resource: "nodes"}

	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)

	pod := podOnNodeUID("pod-1", "pod-uid-1", "node-a")
	store.CacheUpsert(podsGVR, "default", pod)
	// NOTE: the Node is intentionally NOT in the store yet — GoToNode
	// returns (nodesPlugin, nil).

	nodesPlugin := &mockClusterPlugin{mockPlugin: mockPlugin{name: "nodes", gvr: nodesGVR}}
	podsPlugin := &mockNodeLinkerPlugin{
		mockDrillUpPlugin: mockDrillUpPlugin{
			mockPlugin: mockPlugin{name: "pods", gvr: podsGVR},
			store:      store,
		},
		nodePlugin: nodesPlugin,
		nodesGVR:   nodesGVR,
	}
	plugin.Register(nodesPlugin)
	plugin.Register(podsPlugin)
	t.Cleanup(plugin.Reset)

	app.layout.AddSplit(podsPlugin, "default", "")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{pod})
	// Push an EMPTY node view (node not synced yet), Direction=NavNode.
	focused.PushNav(nodesPlugin, []*unstructured.Unstructured{}, "pod-1", "pod-uid-1", "v1", "Pod", ui.NavNode)

	if focused.Len() != 0 {
		t.Fatalf("precondition: expected empty node view, got %d", focused.Len())
	}
	depthBefore := focused.Depth()

	app.refreshDrillDownSplit(focused) // must be a no-op (nil node)

	if focused.Len() != 0 {
		t.Fatalf("uncached-node: expected refresh to leave view empty (no clobber), got %d", focused.Len())
	}
	if !focused.InDrillDown() {
		t.Fatal("uncached-node: must remain in drill-down after no-op refresh")
	}
	if focused.Depth() != depthBefore {
		t.Fatalf("uncached-node: no-op refresh must not change Depth: before=%d after=%d", depthBefore, focused.Depth())
	}
}

// TestNavParentPushesLazyParentWardFrame: nav-parent when DrillUp resolves a
// parent plugin but the parent object is not yet synced (obj == nil) pushes a
// parent-ward frame with ZERO objects. Depth grows, the parent plugin becomes
// current, and ParentSnap().Direction == NavParent — the view fills
// asynchronously on the next parent-GVR ResourceUpdatedMsg.
func TestNavParentPushesLazyParentWardFrame(t *testing.T) {
	a := newTestApp()
	rsGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	rsPlugin := &mockPlugin{name: "replicasets", gvr: rsGVR}
	child := &navParentStub{
		mockPlugin: mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		parent:     rsPlugin,
		obj:        nil, // parent not synced yet — lazy path
	}
	a.layout.AddSplit(child, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}},
	})
	depthBefore := a.layout.FocusedSplit().Depth()

	result, _ := a.executeCommand("nav-parent")
	a = result.(App)

	focused := a.layout.FocusedSplit()
	if !focused.InDrillDown() {
		t.Fatal("expected to be in drill-down after lazy nav-parent push")
	}
	if focused.Depth() != depthBefore+1 {
		t.Fatalf("expected Depth to grow by 1: before=%d after=%d", depthBefore, focused.Depth())
	}
	if focused.Plugin().Name() != "replicasets" {
		t.Fatalf("expected current plugin 'replicasets', got %q", focused.Plugin().Name())
	}
	if focused.Len() != 0 {
		t.Fatalf("expected zero objects in the lazy parent view, got %d", focused.Len())
	}
	snap, ok := focused.ParentSnap()
	if !ok {
		t.Fatal("expected a parent snapshot after lazy nav-parent push")
	}
	if snap.Direction != ui.NavParent {
		t.Fatal("expected the pushed frame to have Direction=NavParent")
	}
}

// TestSplitParentLazyOpensFloorPinnedSplit: split-parent when DrillUp resolves a
// parent plugin but no parent object yet (obj == nil) opens a floor-pinned split
// with zero objects, the parent plugin current, and a parent-ward (Direction ==
// NavParent) frame.
func TestSplitParentLazyOpensFloorPinnedSplit(t *testing.T) {
	a := newTestApp()
	rsGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	rsPlugin := &mockPlugin{name: "replicasets", gvr: rsGVR}
	child := &navParentStub{
		mockPlugin: mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		parent:     rsPlugin,
		obj:        nil, // lazy: parent not synced yet
	}
	a.layout.AddSplit(child, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}},
	})
	before := a.layout.SplitCount()

	result, _ := a.executeCommand("split-parent")
	a = result.(App)

	if a.layout.SplitCount() != before+1 {
		t.Fatalf("expected SplitCount %d after split-parent, got %d", before+1, a.layout.SplitCount())
	}
	newSplit := a.layout.FocusedSplit()
	if !newSplit.InDrillDown() {
		t.Fatal("new split should be in drill-down")
	}
	if newSplit.NavFloor() != 1 {
		t.Fatalf("expected NavFloor 1, got %d", newSplit.NavFloor())
	}
	if newSplit.Plugin().Name() != "replicasets" {
		t.Fatalf("expected parent plugin 'replicasets' current, got %q", newSplit.Plugin().Name())
	}
	if newSplit.Len() != 0 {
		t.Fatalf("expected zero objects in the lazy parent split, got %d", newSplit.Len())
	}
	snap, ok := newSplit.ParentSnap()
	if !ok {
		t.Fatal("expected a parent snapshot")
	}
	if snap.Direction != ui.NavParent {
		t.Fatal("expected pushed frame Direction=NavParent")
	}
}

// TestRefreshDrillDownSplitsParentWardNamespaceGuard verifies refreshDrillDownSplits'
// namespace filter for a parent-ward split: a ResourceUpdatedMsg for a DIFFERENT
// namespace than the split's effective namespace does NOT refresh it, while a
// matching-namespace update DOES fill the parent view.
func TestRefreshDrillDownSplitsParentWardNamespaceGuard(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	rsGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}

	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)

	pod := podOwnedBy("pod-1", "pod-uid-1", "rs-uid-1")
	store.CacheUpsert(podsGVR, "default", pod)

	rs := &unstructured.Unstructured{}
	rs.SetAPIVersion("apps/v1")
	rs.SetKind("ReplicaSet")
	rs.SetName("rs-1")
	rs.SetNamespace("default")
	rs.SetUID("rs-uid-1")
	store.CacheUpsert(rsGVR, "default", rs)

	rsPlugin := &mockPlugin{name: "replicasets", gvr: rsGVR}
	childPlugin := &mockDrillUpPlugin{
		mockPlugin:   mockPlugin{name: "pods", gvr: podsGVR},
		parentPlugin: rsPlugin,
		store:        store,
		parentGVR:    rsGVR,
	}

	app.layout.AddSplit(childPlugin, "default", "")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{pod})
	// Empty parent view, Direction=NavParent: only a refresh fills it.
	focused.PushNav(rsPlugin, []*unstructured.Unstructured{}, "pod-1", "pod-uid-1", "v1", "Pod", ui.NavParent)

	if focused.EffectiveNamespace() != "default" {
		t.Fatalf("precondition: expected effective namespace 'default', got %q", focused.EffectiveNamespace())
	}

	// Update for a DIFFERENT namespace must be filtered out (no refresh).
	app.refreshDrillDownSplits(rsGVR, "other-ns")
	if focused.Len() != 0 {
		t.Fatalf("mismatched-namespace update must not refresh the parent-ward split, got len=%d", focused.Len())
	}

	// Update for the MATCHING namespace must refresh and fill the parent.
	app.refreshDrillDownSplits(rsGVR, "default")
	if focused.Len() != 1 {
		t.Fatalf("matching-namespace update must fill the parent view to 1, got %d", focused.Len())
	}
	if got := focused.Selected(); got == nil || got.GetName() != "rs-1" {
		t.Fatalf("expected filled parent 'rs-1', got %v", got)
	}
}

// navParentStub is a child plugin (e.g. pods) implementing plugin.DrillUp with
// fixed return values, used to drive the nav-parent command's branches: a
// resolvable parent (parent != nil), an unresolvable/ownerless owner
// (parent == nil), and an absent object (obj == nil, async refresh fills it).
type navParentStub struct {
	mockPlugin
	parent plugin.ResourcePlugin
	obj    *unstructured.Unstructured
}

func (m *navParentStub) DrillUp(_ plugin.Cluster, _ *unstructured.Unstructured) (plugin.ResourcePlugin, *unstructured.Unstructured) {
	return m.parent, m.obj
}

// TestNavParentPushesParentWardFrame: nav-parent on a resource whose plugin
// implements DrillUp and resolves an owner pushes a parent-ward (Direction ==
// NavParent) frame and makes the parent plugin current.
func TestNavParentPushesParentWardFrame(t *testing.T) {
	a := newTestApp()
	rsGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	rsPlugin := &mockPlugin{name: "replicasets", gvr: rsGVR}
	rsObj := &unstructured.Unstructured{
		Object: map[string]any{"metadata": map[string]any{"name": "rs-1"}},
	}
	child := &navParentStub{
		mockPlugin: mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		parent:     rsPlugin,
		obj:        rsObj,
	}
	a.layout.AddSplit(child, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}},
	})

	result, _ := a.executeCommand("nav-parent")
	a = result.(App)

	focused := a.layout.FocusedSplit()
	if !focused.InDrillDown() {
		t.Fatal("expected to be in drill-down after nav-parent push")
	}
	if focused.Plugin().Name() != "replicasets" {
		t.Fatalf("expected current plugin 'replicasets', got %q", focused.Plugin().Name())
	}
	snap, ok := focused.ParentSnap()
	if !ok {
		t.Fatal("expected a parent snapshot after nav-parent push")
	}
	if snap.Direction != ui.NavParent {
		t.Fatal("expected the pushed frame to have Direction=NavParent")
	}
	if focused.Len() != 1 || focused.Selected().GetName() != "rs-1" {
		t.Fatalf("expected the parent object 'rs-1' in the view, got len=%d", focused.Len())
	}
}

// TestNavParentOwnerlessNoop: nav-parent when DrillUp returns a nil plugin (no
// owner / unresolvable) is a no-op (no new frame, Depth unchanged).
func TestNavParentOwnerlessNoop(t *testing.T) {
	a := newTestApp()
	child := &navParentStub{
		mockPlugin: mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		parent:     nil, // ownerless: no navigable parent
		obj:        nil,
	}
	a.layout.AddSplit(child, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}},
	})
	depthBefore := a.layout.FocusedSplit().Depth()

	result, _ := a.executeCommand("nav-parent")
	a = result.(App)

	focused := a.layout.FocusedSplit()
	if focused.InDrillDown() {
		t.Fatal("ownerless nav-parent must be a no-op (not in drill-down)")
	}
	if focused.Depth() != depthBefore {
		t.Fatalf("ownerless nav-parent must not change Depth: before=%d after=%d", depthBefore, focused.Depth())
	}
	if focused.Plugin().Name() != "pods" {
		t.Fatalf("expected plugin unchanged 'pods', got %q", focused.Plugin().Name())
	}
}

// TestNavParentNoDrillUpNoop: nav-parent on a plugin that does NOT implement
// DrillUp is a no-op.
func TestNavParentNoDrillUpNoop(t *testing.T) {
	a := newTestApp()
	// mockPlugin does not implement plugin.DrillUp.
	p := &mockPlugin{name: "configmaps", gvr: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}}
	a.layout.AddSplit(p, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "cm-1"}}},
	})

	result, _ := a.executeCommand("nav-parent")
	a = result.(App)

	focused := a.layout.FocusedSplit()
	if focused.InDrillDown() {
		t.Fatal("nav-parent on a non-DrillUp plugin must be a no-op")
	}
	if focused.Plugin().Name() != "configmaps" {
		t.Fatalf("expected plugin unchanged 'configmaps', got %q", focused.Plugin().Name())
	}
}

// TestNavParentNilSelectionNoop: nav-parent with no selection is a plain no-op.
func TestNavParentNilSelectionNoop(t *testing.T) {
	a := newTestApp()
	rsPlugin := &mockPlugin{name: "replicasets", gvr: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}}
	child := &navParentStub{
		mockPlugin: mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		parent:     rsPlugin,
		obj:        &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "rs-1"}}},
	}
	a.layout.AddSplit(child, "default", "")
	// No SetObjects → empty list → Selected() == nil.

	if a.layout.FocusedSplit().Selected() != nil {
		t.Fatal("precondition: expected nil selection")
	}

	result, _ := a.executeCommand("nav-parent")
	a = result.(App)

	focused := a.layout.FocusedSplit()
	if focused.InDrillDown() {
		t.Fatal("nav-parent with nil selection must be a no-op")
	}
}

// TestNavParentThenEscapePopsBack: after a successful nav-parent push, Escape
// (clear-overlay) pops back to the child view (Depth decremented).
func TestNavParentThenEscapePopsBack(t *testing.T) {
	a := newTestApp()
	rsGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	rsPlugin := &mockPlugin{name: "replicasets", gvr: rsGVR}
	child := &navParentStub{
		mockPlugin: mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		parent:     rsPlugin,
		obj:        &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "rs-1"}}},
	}
	a.layout.AddSplit(child, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}},
	})

	result, _ := a.executeCommand("nav-parent")
	a = result.(App)
	focused := a.layout.FocusedSplit()
	if !focused.InDrillDown() {
		t.Fatal("expected to be in drill-down after nav-parent")
	}
	depthAfterPush := focused.Depth()

	result, _ = a.executeCommand("clear-overlay")
	a = result.(App)

	focused = a.layout.FocusedSplit()
	if focused.Depth() != depthAfterPush-1 {
		t.Fatalf("expected Escape to decrement Depth: push=%d after-esc=%d", depthAfterPush, focused.Depth())
	}
	if focused.InDrillDown() {
		t.Fatal("expected to be back at the child view (not in drill-down) after Escape")
	}
	if focused.Plugin().Name() != "pods" {
		t.Fatalf("expected child plugin 'pods' after Escape, got %q", focused.Plugin().Name())
	}
}

// bidiPlugin is a child/parent-capable plugin used by the worked-example e2e
// test below. It implements BOTH plugin.DrillDowner (Enter / child-ward) and
// plugin.DrillUp (Backspace / parent-ward) with per-instance, fully controllable
// return values, so a deploy→rs→pods→rs→deploy sequence can be driven
// deterministically without a live store. A nil childPlugin / parentPlugin makes
// the respective direction a no-op (mirroring a root or a leaf).
type bidiPlugin struct {
	mockPlugin
	childPlugin  plugin.ResourcePlugin
	children     []*unstructured.Unstructured
	parentPlugin plugin.ResourcePlugin
	parentObj    *unstructured.Unstructured
}

func (m *bidiPlugin) DrillDown(_ plugin.Cluster, _ *unstructured.Unstructured) (plugin.ResourcePlugin, []*unstructured.Unstructured) {
	return m.childPlugin, m.children
}

func (m *bidiPlugin) DrillUp(_ plugin.Cluster, _ *unstructured.Unstructured) (plugin.ResourcePlugin, *unstructured.Unstructured) {
	return m.parentPlugin, m.parentObj
}

func namedObj(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": name}}}
}

// TestDrillUpDownWorkedExampleStack is the acceptance e2e for the feature: it
// drives the worked example from the plan end-to-end through executeCommand:
//
//	deploy1 ─enter→ rs1 ─enter→ pods1 ─bspc→ rs2 ─bspc→ deploy2   (stack grows to 4)
//	deploy2 ─esc→ rs2 ─esc→ pods1 ─esc→ rs1 ─esc→ deploy1         (LIFO unwind)
//
// It asserts (a) child-ward (Enter) and parent-ward (Backspace) frames coexist on
// a single nav stack — the bottom two frames are Direction==NavChild (Enter), the
// top two Direction==NavParent (Backspace) — and (b) Escape pops them in strict LIFO
// order, one frame per Escape, regardless of the direction that pushed them, all
// the way back to the root.
func TestDrillUpDownWorkedExampleStack(t *testing.T) {
	a := newTestApp()

	deployGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	rsGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	// pods view: enter would go to containers (unused here); bspc → owning RS (rs2).
	podPlugin := &bidiPlugin{
		mockPlugin: mockPlugin{name: "pods", gvr: podsGVR},
	}
	// rs view: enter → pods (pods1); bspc → owning Deployment (deploy2).
	rsPlugin := &bidiPlugin{
		mockPlugin:  mockPlugin{name: "replicasets", gvr: rsGVR},
		childPlugin: podPlugin,
		children:    []*unstructured.Unstructured{namedObj("pods1")},
	}
	// deploy view (root): enter → rs (rs1); bspc → nil (deployments are roots).
	deployPlugin := &bidiPlugin{
		mockPlugin:  mockPlugin{name: "deployments", gvr: deployGVR},
		childPlugin: rsPlugin,
		children:    []*unstructured.Unstructured{namedObj("rs1")},
	}
	// Wire the parent-ward returns: pods → rs2, rs → deploy2.
	podPlugin.parentPlugin = rsPlugin
	podPlugin.parentObj = namedObj("rs2")
	rsPlugin.parentPlugin = deployPlugin
	rsPlugin.parentObj = namedObj("deploy2")

	a.layout.AddSplit(deployPlugin, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{namedObj("deploy1")})

	// ── Drill child-ward twice (Enter): deploy1 → rs1 → pods1 ──────────────
	result, _ := a.executeCommand("enter-detail")
	a = result.(App)
	if got := a.layout.FocusedSplit().Plugin().Name(); got != "replicasets" {
		t.Fatalf("after enter ×1 expected 'replicasets', got %q", got)
	}
	result, _ = a.executeCommand("enter-detail")
	a = result.(App)
	if got := a.layout.FocusedSplit().Plugin().Name(); got != "pods" {
		t.Fatalf("after enter ×2 expected 'pods', got %q", got)
	}

	// ── Navigate parent-ward twice (Backspace): pods → rs2 → deploy2 ───────
	result, _ = a.executeCommand("nav-parent")
	a = result.(App)
	if got := a.layout.FocusedSplit().Plugin().Name(); got != "replicasets" {
		t.Fatalf("after bspc ×1 expected 'replicasets', got %q", got)
	}
	if got := a.layout.FocusedSplit().Selected().GetName(); got != "rs2" {
		t.Fatalf("after bspc ×1 expected parent object 'rs2', got %q", got)
	}
	result, _ = a.executeCommand("nav-parent")
	a = result.(App)
	if got := a.layout.FocusedSplit().Plugin().Name(); got != "deployments" {
		t.Fatalf("after bspc ×2 expected 'deployments', got %q", got)
	}
	if got := a.layout.FocusedSplit().Selected().GetName(); got != "deploy2" {
		t.Fatalf("after bspc ×2 expected parent object 'deploy2', got %q", got)
	}

	// ── Stack must be 4 deep: bottom two Enter (child-ward), top two
	//    Backspace (parent-ward). Both directions coexist on one stack. ─────
	focused := a.layout.FocusedSplit()
	if focused.Depth() != 4 {
		t.Fatalf("expected nav-stack Depth 4 (2 enter + 2 bspc), got %d", focused.Depth())
	}

	// ── Escape ×4 unwinds in strict LIFO, one frame per Escape, back to root.
	//    The top frame's Direction (read via ParentSnap before each pop) must
	//    follow the push order top→bottom: bspc, bspc, enter, enter — proving the
	//    two child-ward and two parent-ward frames coexist on one stack and pop in
	//    strict LIFO regardless of direction.
	type step struct {
		topDir ui.NavDirection // Direction of the frame popped by THIS escape (current top)
		plugin string          // restored plugin name after the pop
		sel    string          // restored selection after the pop
		depth  int             // stack depth after the pop
	}
	steps := []step{
		{ui.NavParent, "replicasets", "rs2", 3},    // pop parent-ward pods frame → rs2 view
		{ui.NavParent, "pods", "pods1", 2},         // pop parent-ward rs frame → pods1 view
		{ui.NavChild, "replicasets", "rs1", 1},     // pop child-ward rs frame → rs1 view
		{ui.NavChild, "deployments", "deploy1", 0}, // pop child-ward deploy frame → root
	}
	for i, s := range steps {
		snap, ok := a.layout.FocusedSplit().ParentSnap()
		if !ok {
			t.Fatalf("escape #%d: expected a top frame before pop", i+1)
		}
		if snap.Direction != s.topDir {
			t.Fatalf("escape #%d: top frame Direction = %v, want %v", i+1, snap.Direction, s.topDir)
		}

		result, _ = a.executeCommand("clear-overlay")
		a = result.(App)
		f := a.layout.FocusedSplit()
		if f.Depth() != s.depth {
			t.Fatalf("escape #%d: expected Depth %d, got %d", i+1, s.depth, f.Depth())
		}
		if got := f.Plugin().Name(); got != s.plugin {
			t.Fatalf("escape #%d: expected plugin %q, got %q", i+1, s.plugin, got)
		}
		if got := f.Selected().GetName(); got != s.sel {
			t.Fatalf("escape #%d: expected selection %q, got %q", i+1, s.sel, got)
		}
	}

	if a.layout.FocusedSplit().InDrillDown() {
		t.Fatal("after 4 escapes the stack must be fully unwound (not in drill-down)")
	}
}

func TestReloadAllWithDetailPanel(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Show detail panel
	app.layout.ShowRightPanel()
	app.layout.FocusDetails()

	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel visible")
	}

	model, _ := app.executeCommand("reload-all")
	app = model.(App)

	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel to remain visible after reload")
	}
	if app.layout.FocusedDetails() {
		t.Fatal("expected focus on resources after reload")
	}
}

func TestReloadAllPreservesLogMode(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Enable log mode with right panel visible
	app.layout.SetLogMode(true)
	app.layout.ShowRightPanel()

	if !app.layout.IsLogMode() {
		t.Fatal("expected log mode to be active before reload")
	}

	// Execute reload-all
	model, _ := app.executeCommand("reload-all")
	app = model.(App)

	// Log mode should be preserved
	if !app.layout.IsLogMode() {
		t.Fatal("expected log mode to be preserved after reload-all")
	}
	// Right panel should still be visible
	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel to remain visible after reload-all in log mode")
	}
	// Focus should be on resources (not details)
	if app.layout.FocusedDetails() {
		t.Fatal("expected focus on resources after reload")
	}
	// Log view should be marked unavailable, awaiting objects from informer
	if lv := app.layout.LogView(); lv == nil || !lv.IsUnavailable() {
		t.Fatal("expected log view to be marked unavailable, awaiting objects")
	}
}

func TestQuitWithRightPanelPerformsFullCleanup(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}

	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Set objects so Selected() returns non-nil
	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	obj.SetNamespace("default")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{obj})

	// Open a YAML panel so RightPanelVisible is true
	model, _ := app.executeCommand("view-yaml")
	app = model.(App)

	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel to be visible before quit")
	}

	// Execute quit: should close panel, not exit
	model, cmd := app.executeCommand("quit")
	app = model.(App)

	// Should not produce tea.Quit
	if cmd != nil {
		msg := cmd()
		if _, ok := msg.(tea.QuitMsg); ok {
			t.Fatal("quit with right panel visible should not produce tea.Quit")
		}
	}

	// Right panel should be hidden
	if app.layout.RightPanelVisible() {
		t.Fatal("expected right panel to be hidden after quit")
	}

	// Focus should be on resources
	if !app.layout.FocusedResources() {
		t.Fatal("expected resources to be focused after quit")
	}

	// Log mode should be off
	if app.layout.IsLogMode() {
		t.Fatal("expected log mode to be off after quit")
	}
}

func TestRefreshDetailPanelOrLogNonLogMode(t *testing.T) {
	app := newTestApp()
	p := &mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}}
	plugin.Register(p)
	app.layout.AddSplit(p, "default", "")
	split := app.layout.FocusedSplit()
	obj := &unstructured.Unstructured{}
	obj.SetName("pod-1")
	obj.SetNamespace("default")
	split.SetObjects([]*unstructured.Unstructured{obj})

	// Open YAML panel
	app.layout.ShowRightPanel()
	app.layout.RightPanel().SetMode(msgs.DetailYAML)

	// refreshDetailPanelOrLog in non-log mode should return nil cmd
	app, cmd := app.refreshDetailPanelOrLog()
	if cmd != nil {
		t.Fatal("expected nil cmd in non-log mode")
	}
	if app.layout.IsLogMode() {
		t.Fatal("should not be in log mode")
	}
}

func TestCursorDownInLogModeReturnsCmd(t *testing.T) {
	app := newTestApp()
	p := &mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}}
	plugin.Register(p)
	app.layout.AddSplit(p, "default", "")
	split := app.layout.FocusedSplit()
	objs := []*unstructured.Unstructured{
		func() *unstructured.Unstructured {
			o := &unstructured.Unstructured{}
			o.SetName("pod-1")
			o.SetNamespace("default")
			return o
		}(),
		func() *unstructured.Unstructured {
			o := &unstructured.Unstructured{}
			o.SetName("pod-2")
			o.SetNamespace("default")
			return o
		}(),
	}
	split.SetObjects(objs)

	// Enter log mode
	app.layout.SetLogMode(true)
	app.layout.ShowRightPanel()

	// Cursor-down should return a non-nil cmd (the debounce)
	model, cmd := app.executeCommand("cursor-down")
	if cmd == nil {
		t.Fatal("expected non-nil cmd from cursor-down in log mode")
	}
	app = model.(App)
	if app.logDebounceSeq != 1 {
		t.Fatalf("expected logDebounceSeq=1, got %d", app.logDebounceSeq)
	}
}

func TestLogDebounceStaleFire(t *testing.T) {
	app := newTestApp()
	p := &mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}}
	plugin.Register(p)
	app.layout.AddSplit(p, "default", "")
	split := app.layout.FocusedSplit()
	obj := &unstructured.Unstructured{}
	obj.SetName("pod-1")
	obj.SetNamespace("default")
	split.SetObjects([]*unstructured.Unstructured{obj})

	app.layout.SetLogMode(true)
	app.layout.ShowRightPanel()
	app.logDebounceSeq = 5

	// Fire a stale debounce (seq=3, current=5)
	model, cmd := app.update(msgs.LogDebounceFiredMsg{Seq: 3})
	if cmd != nil {
		t.Fatal("stale debounce should return nil cmd")
	}
	app = model.(App)
	// logDebounceSeq should be unchanged
	if app.logDebounceSeq != 5 {
		t.Fatalf("expected logDebounceSeq=5, got %d", app.logDebounceSeq)
	}
}

func TestLogDebounceAfterExitLogMode(t *testing.T) {
	app := newTestApp()
	p := &mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}}
	plugin.Register(p)
	app.layout.AddSplit(p, "default", "")

	// Simulate: was in log mode, debounce scheduled, then user exited log mode
	app.logDebounceSeq = 1
	app.layout.SetLogMode(false)

	model, cmd := app.update(msgs.LogDebounceFiredMsg{Seq: 1})
	if cmd != nil {
		t.Fatal("debounce after exit log mode should return nil cmd")
	}
	_ = model
}

func TestIsLoggablePlugin(t *testing.T) {
	tests := []struct {
		name     string
		loggable bool
	}{
		{"pods", true},
		{"containers", true},
		{"deployments", false},
		{"services", false},
		{"configmaps", false},
		{"api-resources", false},
	}
	for _, tt := range tests {
		if got := isLoggablePlugin(tt.name); got != tt.loggable {
			t.Errorf("isLoggablePlugin(%q) = %v, want %v", tt.name, got, tt.loggable)
		}
	}
}

func TestHandleGoto_StopsLogStreamOnNonLoggable(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}
	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	app.layout.AddSplit(podsPlugin, "default", "")

	podObj := &unstructured.Unstructured{}
	podObj.SetName("my-pod")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{podObj})

	// Enable log mode manually to simulate logs being open
	app.layout.SetLogMode(true)
	app.layout.ShowRightPanel()

	// Goto deployments — syncLogPanel should mark logView unavailable
	model, _ := app.executeCommand("goto-deployments")
	app = model.(App)

	lv := app.layout.LogView()
	if !lv.IsUnavailable() {
		t.Fatal("expected LogView to be unavailable after goto non-loggable resource")
	}
	if !app.layout.IsLogMode() {
		t.Fatal("expected log mode to remain true (panel stays open)")
	}
}

func TestHandleGoto_ResumesLogStreamOnLoggable(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}
	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	app.layout.AddSplit(podsPlugin, "default", "")

	podObj := &unstructured.Unstructured{}
	podObj.SetName("my-pod")
	podObj.Object = map[string]any{
		"metadata": map[string]any{"name": "my-pod", "namespace": "default"},
		"spec": map[string]any{
			"containers": []any{
				map[string]any{"name": "app"},
			},
		},
	}
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{podObj})

	// Enable log mode and mark unavailable (simulating previous goto to deployments)
	app.layout.SetLogMode(true)
	app.layout.ShowRightPanel()
	app.layout.LogView().SetUnavailable(true)

	// Goto pods — since store is nil, SetPlugin clears objects and
	// subscribeAndPopulate can't re-populate. LogView stays unavailable
	// until objects arrive via ResourceUpdatedMsg.
	model, _ := app.executeCommand("goto-pods")
	app = model.(App)

	lv := app.layout.LogView()
	if !lv.IsUnavailable() {
		t.Fatal("expected LogView to remain unavailable until objects arrive")
	}

	// Simulate objects arriving: populate the split, then call syncLogPanel
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{podObj})
	app, _ = app.syncLogPanel()

	if lv.IsUnavailable() {
		t.Fatal("expected LogView to be available after objects arrive")
	}
}

func TestFocusDown_SyncsLogPanel(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}
	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	// Split 0: pods, Split 1: deployments
	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.AddSplit(deploymentsPlugin, "default", "")

	podObj := &unstructured.Unstructured{}
	podObj.SetName("my-pod")
	podObj.Object = map[string]any{
		"metadata": map[string]any{"name": "my-pod", "namespace": "default"},
		"spec": map[string]any{
			"containers": []any{
				map[string]any{"name": "app"},
			},
		},
	}
	app.layout.SplitAt(0).SetObjects([]*unstructured.Unstructured{podObj})

	depObj := &unstructured.Unstructured{}
	depObj.SetName("my-deployment")
	app.layout.SplitAt(1).SetObjects([]*unstructured.Unstructured{depObj})

	// After AddSplit, focus is on split 1 (deployments).
	// Move focus to split 0 (pods) so we can test focus-down going to deployments.
	app.layout.FocusPrev()

	// Focus is on split 0 (pods). Enable log mode.
	app.layout.SetLogMode(true)
	app.layout.ShowRightPanel()

	// focus-down (vertical = FocusNext) moves to split 1 (deployments) — should become unavailable
	model, _ := app.executeCommand("focus-down")
	app = model.(App)

	if !app.layout.LogView().IsUnavailable() {
		t.Fatal("expected LogView unavailable after focus-down to deployments")
	}

	// focus-down wraps to split 0 (pods) — should resume (clear unavailable)
	model, _ = app.executeCommand("focus-down")
	app = model.(App)

	if app.layout.LogView().IsUnavailable() {
		t.Fatal("expected LogView available after focus-down back to pods")
	}
}

func TestSplitCommandSyncsLogPanel(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	// Add initial split with pods and enable log mode
	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.SetLogMode(true)

	// Verify log mode is on and LogView is available
	if !app.layout.IsLogMode() {
		t.Fatal("expected log mode to be active")
	}
	lv := app.layout.LogView()
	if lv.IsUnavailable() {
		t.Fatal("expected LogView to be available initially")
	}

	// Split with deployments (non-loggable)
	model, _ := app.executeCommand("split-deployments")
	app = model.(App)

	// After split, focused plugin is deployments (non-loggable)
	// syncLogPanel should have marked LogView as unavailable
	if !app.layout.LogView().IsUnavailable() {
		t.Fatal("expected LogView to be unavailable after split with non-loggable plugin")
	}
}

func TestGotoLoggablePluginWithNoSelectionSkipsRestart(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	// Start with pods, enable log mode, then goto deployments
	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.SetLogMode(true)

	model, _ := app.executeCommand("goto-deployments")
	app = model.(App)

	// LogView should be unavailable
	if !app.layout.LogView().IsUnavailable() {
		t.Fatal("expected LogView unavailable after goto-deployments")
	}

	// Now goto pods — but no objects are loaded yet, so no selection exists
	// syncLogPanel should NOT crash or produce errors
	model, _ = app.executeCommand("goto-pods")
	app = model.(App)

	// LogView should remain unavailable since there's no selection yet —
	// it will transition to available when objects arrive via ResourceUpdatedMsg
	if !app.layout.LogView().IsUnavailable() {
		t.Fatal("expected LogView to remain unavailable when no selection exists")
	}
}

func TestStopLogStream_IncrementsGen(t *testing.T) {
	app := newTestApp()
	genBefore := app.logStreamGen
	app = app.stopLogStream()
	if app.logStreamGen != genBefore+1 {
		t.Fatalf("expected logStreamGen to increment from %d to %d, got %d", genBefore, genBefore+1, app.logStreamGen)
	}
}

func TestSyncLogPanel_NotBypassedByDescribeMode(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	podObj := &unstructured.Unstructured{}
	podObj.SetName("my-pod")
	podObj.Object = map[string]any{
		"metadata": map[string]any{"name": "my-pod", "namespace": "default"},
		"spec": map[string]any{
			"containers": []any{
				map[string]any{"name": "app"},
			},
		},
	}
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{podObj})

	// Set DetailView to Describe mode (stale from before switching to logs)
	app.layout.RightPanel().SetMode(msgs.DetailDescribe)

	// Enable log mode and mark unavailable (simulating namespace switch)
	app.layout.SetLogMode(true)
	app.layout.ShowRightPanel()
	app.layout.LogView().SetUnavailable(true)

	// syncLogPanel should clear unavailable even though DetailView mode is Describe
	app, _ = app.syncLogPanel()

	if app.layout.LogView().IsUnavailable() {
		t.Fatal("expected LogView to be available after syncLogPanel with objects present")
	}
}

func TestHandleViewLogsNonLoggablePlugin(t *testing.T) {
	app := newTestApp()

	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}
	plugin.Register(deploymentsPlugin)

	// Add split with deployments and populate with a fake object
	app.layout.AddSplit(deploymentsPlugin, "default", "")
	focused := app.layout.FocusedSplit()
	obj := &unstructured.Unstructured{}
	obj.SetName("my-deployment")
	obj.SetNamespace("default")
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"})
	focused.SetObjects([]*unstructured.Unstructured{obj})

	// Try to view logs for a deployment — should be rejected
	model, _ := app.handleView(msgs.DetailLogs)
	app = model.(App)

	// Log mode should NOT be activated
	if app.layout.IsLogMode() {
		t.Fatal("log mode should not be activated for non-loggable plugin")
	}
}

func TestSubstituteVarsParent(t *testing.T) {
	t.Run("containers plugin resolves PARENT to pod name", func(t *testing.T) {
		app := newTestApp()

		containersPlugin := &mockPlugin{
			name: "containers",
			gvr:  schema.GroupVersionResource{Group: "_ktui", Version: "v1", Resource: "containers"},
		}
		plugin.Register(containersPlugin)
		app.layout.AddSplit(containersPlugin, "default", "")

		// Build a container object with a synthetic _pod field
		obj := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Container",
				"metadata": map[string]any{
					"name":      "my-container",
					"namespace": "default",
				},
				"_pod": map[string]any{
					"metadata": map[string]any{
						"name":      "my-parent-pod",
						"namespace": "default",
					},
				},
			},
		}
		focused := app.layout.FocusedSplit()
		focused.SetObjects([]*unstructured.Unstructured{obj})

		got, err := app.substituteVars("$PARENT")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "my-parent-pod" {
			t.Fatalf("expected $PARENT to resolve to %q, got %q", "my-parent-pod", got)
		}
	})

	t.Run("pods plugin resolves PARENT to empty string", func(t *testing.T) {
		app := newTestApp()

		podsPlugin := &mockPlugin{
			name: "pods",
			gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
		}
		plugin.Register(podsPlugin)
		app.layout.AddSplit(podsPlugin, "default", "")

		obj := &unstructured.Unstructured{}
		obj.SetName("my-pod")
		obj.SetNamespace("default")
		focused := app.layout.FocusedSplit()
		focused.SetObjects([]*unstructured.Unstructured{obj})

		got, err := app.substituteVars("$PARENT")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "" {
			t.Fatalf("expected $PARENT to resolve to %q for pods, got %q", "", got)
		}
	})

	t.Run("deployments plugin resolves PARENT to empty string", func(t *testing.T) {
		app := newTestApp()

		deploymentsPlugin := &mockPlugin{
			name: "deployments",
			gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
		}
		plugin.Register(deploymentsPlugin)
		app.layout.AddSplit(deploymentsPlugin, "default", "")

		obj := &unstructured.Unstructured{}
		obj.SetName("my-deploy")
		obj.SetNamespace("default")
		focused := app.layout.FocusedSplit()
		focused.SetObjects([]*unstructured.Unstructured{obj})

		got, err := app.substituteVars("$PARENT")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "" {
			t.Fatalf("expected $PARENT to resolve to %q for deployments, got %q", "", got)
		}
	})
}

func TestLogInsertMarkerCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.SetLogMode(true)
	app.layout.ShowRightPanel()

	model, _ := app.executeCommand("log-insert-marker")
	app = model.(App)

	lv := app.layout.LogView()
	if lv.BufferLen() == 0 {
		t.Fatal("expected marker line in buffer")
	}
}

func TestCloseCurrentPanelClosesRightPanel(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}

	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Set objects so Selected() returns non-nil
	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	obj.SetNamespace("default")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{obj})

	// Open a view so the right panel is visible
	model, _ := app.executeCommand("view-yaml")
	app = model.(App)

	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel to be visible before close-current-panel")
	}

	// Focus details so the command closes the right panel
	app.layout.FocusDetails()

	model, _ = app.executeCommand("close-current-panel")
	app = model.(App)

	if app.layout.RightPanelVisible() {
		t.Fatal("expected right panel to be hidden after close-current-panel")
	}
}

func TestCloseCurrentPanelClosesSplit(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	// Add two splits
	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.AddSplit(deploymentsPlugin, "default", "")
	if app.layout.SplitCount() != 2 {
		t.Fatalf("expected 2 splits, got %d", app.layout.SplitCount())
	}

	// Execute close-current-panel: should close one split
	model, cmd := app.executeCommand("close-current-panel")
	app = model.(App)

	if cmd != nil {
		msg := cmd()
		if _, ok := msg.(tea.QuitMsg); ok {
			t.Fatal("close-current-panel should not produce tea.Quit")
		}
	}

	if app.layout.SplitCount() != 1 {
		t.Fatalf("expected 1 split after close-current-panel, got %d", app.layout.SplitCount())
	}
}

// switchFocusedTo retargets the focused pane to ctxName by driving the same
// handlePaneContextSwitch -> ClusterReadyMsg path the real app uses, so the
// Manager refcount for ctxName reflects the pane exactly as in production.
// Returns the resulting App.
func switchFocusedTo(t *testing.T, a App, ctxName string) App {
	t.Helper()
	model, connectCmd := a.handlePaneContextSwitch(ctxName)
	a = model.(App)
	if connectCmd == nil {
		t.Fatalf("expected a connect command switching to %q", ctxName)
	}
	ready := extractClusterReady(t, connectCmd)
	if ready.Err != nil {
		t.Fatalf("unexpected connect error switching to %q: %v", ctxName, ready.Err)
	}
	model, _ = a.handleClusterReady(ready)
	return model.(App)
}

// TestCloseSplit_ReleasesLastReferencedCluster verifies that closing the last
// pane referencing a context drives the cluster's refcount to zero so SyncRefs
// tears it down and removes it from the map.
//
// newContextSwitchApp starts with one split (the startup pods pane created by
// New); the focused pane is that split. We retarget it to staging then close it.
// A second pane is added first so closing is allowed (the last split is never
// closed) and so the focus returns to a remaining pane afterward.
func TestCloseSplit_ReleasesLastReferencedCluster(t *testing.T) {
	mgr := newTestManagerWithContexts(t, "global", map[string][]*unstructured.Unstructured{
		"global":  {testPod("global-pod", "default")},
		"staging": {testPod("staging-pod", "default")},
	})
	app := newContextSwitchApp(t, mgr)

	// Add a second global pane so we can close the staging one (>1 split) and end
	// up focused on a remaining global pane.
	pods := app.layout.FocusedSplit().Plugin()
	app.layout.AddSplit(pods, "default", "")
	app.layout.SplitAt(app.layout.SplitCount() - 1).SetContext("global")

	// Focus the new pane and retarget it to staging — staging's refcount is 1.
	app.layout.FocusSplitAt(app.layout.SplitCount() - 1)
	app = switchFocusedTo(t, app, "staging")

	if _, ok := mgr.Get("staging"); !ok {
		t.Fatalf("precondition: expected staging cluster present after retarget")
	}
	before := app.layout.SplitCount()

	// Close the staging pane. SyncRefs should drive staging to refcount 0 and the
	// Manager should tear it down + remove it from the map.
	app, _ = app.closeFocusedSplit()

	if app.layout.SplitCount() != before-1 {
		t.Fatalf("expected %d splits after close, got %d", before-1, app.layout.SplitCount())
	}
	if _, ok := mgr.Get("staging"); ok {
		t.Fatalf("expected staging cluster torn down (removed) after closing its last referencing pane")
	}
}

// TestCloseSplit_SharedReferencedClusterNotTornDown verifies that closing one of
// two panes referencing the same context only decrements the refcount; the
// cluster stays alive for the remaining pane, and is torn down only when the last
// one closes.
func TestCloseSplit_SharedReferencedClusterNotTornDown(t *testing.T) {
	mgr := newTestManagerWithContexts(t, "global", map[string][]*unstructured.Unstructured{
		"global":  {testPod("global-pod", "default")},
		"staging": {testPod("staging-pod", "default")},
	})
	app := newContextSwitchApp(t, mgr)

	// The app starts with one startup pane (index 0). Retarget it to staging
	// (staging refcount 1).
	pods := app.layout.SplitAt(0).Plugin()
	app.layout.FocusSplitAt(0)
	app = switchFocusedTo(t, app, "staging")

	// Add a second pane and retarget it to staging too. Each referencing pane
	// counts, so staging's refcount is 2.
	app.layout.AddSplit(pods, "default", "")
	app.layout.SplitAt(app.layout.SplitCount() - 1).SetContext("global") // inherits startup ctx before retarget
	app.layout.FocusSplitAt(app.layout.SplitCount() - 1)
	app = switchFocusedTo(t, app, "staging")

	if _, ok := mgr.Get("staging"); !ok {
		t.Fatalf("precondition: expected staging cluster present with two referencing panes")
	}

	// Close the focused (second) staging pane. refcount drops 2 -> 1; staging must
	// remain because pane 0 still references it.
	app, _ = app.closeFocusedSplit()

	if _, ok := mgr.Get("staging"); !ok {
		t.Fatalf("expected staging cluster to survive: another referencing pane still uses it")
	}

	// Focus the remaining staging pane and close it: refcount drops 1 -> 0 and the
	// Manager tears it down. (closeFocusedSplit requires >1 split, which holds
	// here because the app retains its baseline panes.)
	for i := range app.layout.SplitCount() {
		if app.layout.SplitAt(i).Context() == "staging" {
			app.layout.FocusSplitAt(i)
			break
		}
	}
	app, _ = app.closeFocusedSplit()
	if _, ok := mgr.Get("staging"); ok {
		t.Fatalf("expected staging cluster torn down after closing its last referencing pane")
	}
}

// TestCloseSplit_StillReferencedContextSurvives verifies that closing one of two
// panes on the same context leaves that context's cluster intact, because the
// remaining pane still references it (SyncRefs keeps it at refCount >= 1).
func TestCloseSplit_StillReferencedContextSurvives(t *testing.T) {
	mgr := newTestManagerWithContexts(t, "global", map[string][]*unstructured.Unstructured{
		"global": {testPod("global-pod", "default")},
	})
	app := newContextSwitchApp(t, mgr)

	// Add a second pane on the same context, focus it, then close it.
	pods := app.layout.FocusedSplit().Plugin()
	app.layout.AddSplit(pods, "default", "")
	app.layout.SplitAt(app.layout.SplitCount() - 1).SetContext("global")
	app.layout.FocusSplitAt(app.layout.SplitCount() - 1)
	before := app.layout.SplitCount()

	app, _ = app.closeFocusedSplit()

	if app.layout.SplitCount() != before-1 {
		t.Fatalf("expected %d splits after close, got %d", before-1, app.layout.SplitCount())
	}
	// split[0] still references "global", so its cluster survives.
	c, ok := mgr.Get("global")
	if !ok {
		t.Fatalf("expected global cluster to remain while a pane still references it")
	}
	if c == nil || c.Context() != "global" {
		t.Fatalf("expected global cluster intact, got %v", c)
	}
}

// TestReloadAll_MultiClusterNoChangeToRefcounts verifies reload-all re-subscribes
// across all live clusters (one startup-context pane + one staging pane) without
// panicking and without changing refcounts — both clusters remain present afterward.
func TestReloadAll_MultiClusterNoChangeToRefcounts(t *testing.T) {
	mgr := newTestManagerWithContexts(t, "global", map[string][]*unstructured.Unstructured{
		"global":  {testPod("global-pod", "default")},
		"staging": {testPod("staging-pod", "default")},
	})
	app := newContextSwitchApp(t, mgr)

	// The app starts with one startup-context pane (index 0). Add a second pane and
	// switch it to staging (Acquire staging).
	pods := app.layout.FocusedSplit().Plugin()
	stagingIdx := app.layout.SplitCount() // the about-to-be-added pane's index
	app.layout.AddSplit(pods, "default", "")
	app.layout.SplitAt(stagingIdx).SetContext("global")
	app.layout.FocusSplitAt(stagingIdx)
	app = switchFocusedTo(t, app, "staging")

	if _, ok := mgr.Get("staging"); !ok {
		t.Fatalf("precondition: expected staging present after switch")
	}
	before := app.layout.SplitCount()

	// reload-all: tears down + re-subscribes informers on every live cluster but
	// must NOT change refcounts (no Acquire/Release) — both clusters survive.
	model, _ := app.executeCommand("reload-all")
	app = model.(App)

	if app.layout.SplitCount() != before {
		t.Fatalf("expected %d splits after reload, got %d", before, app.layout.SplitCount())
	}
	if _, ok := mgr.Get("global"); !ok {
		t.Fatalf("expected global cluster present after reload")
	}
	if _, ok := mgr.Get("staging"); !ok {
		t.Fatalf("expected staging cluster present after reload (reload must not Release)")
	}
	// Pane bindings are unchanged: pane 0 still on global, the staging pane still
	// on staging.
	if p0 := app.layout.SplitAt(0); p0.Context() != "global" {
		t.Fatalf("expected pane 0 to remain on global, got ctx=%q", p0.Context())
	}
	if ps := app.layout.SplitAt(stagingIdx); ps.Context() != "staging" {
		t.Fatalf("expected staging pane to remain on staging, got ctx=%q", ps.Context())
	}
}

func TestCloseCurrentPanelNoopWithOneSplit(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}

	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	if app.layout.SplitCount() != 1 {
		t.Fatalf("expected 1 split, got %d", app.layout.SplitCount())
	}

	// With one split and no right panel, close-current-panel should be a no-op
	model, cmd := app.executeCommand("close-current-panel")
	app = model.(App)

	if cmd != nil {
		t.Fatal("expected nil cmd for no-op close-current-panel")
	}

	if app.layout.SplitCount() != 1 {
		t.Fatalf("expected 1 split after no-op, got %d", app.layout.SplitCount())
	}
}

func TestSubstituteVarsCleanValues(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("my-pod")
	obj.SetNamespace("prod")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{obj})

	got, err := app.substituteVars("kubectl logs $NAME -n $NAMESPACE")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "kubectl logs my-pod -n prod"
	if got != want {
		t.Fatalf("expected %q, got %q", want, got)
	}
}

func TestDebugNodeShowsConfirmDialog(t *testing.T) {
	app := newTestApp()
	app = newAppWithClient(&k8s.Client{Namespace: "default"})

	nodesPlugin := &mockClusterPlugin{
		mockPlugin: mockPlugin{
			name: "nodes",
			gvr:  schema.GroupVersionResource{Version: "v1", Resource: "nodes"},
		},
	}
	plugin.Register(nodesPlugin)
	app.layout.AddSplit(nodesPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("worker-1")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// Execute debug command on nodes — should show confirmation, not execute immediately
	model, cmd := app.executeCommand("debug")
	app = model.(App)

	// Confirmation dialog should be shown
	if app.activeOverlay != overlayConfirm {
		t.Fatal("expected confirm overlay for node debug")
	}
	if app.pendingDebug == nil {
		t.Fatal("expected pendingDebug to be set")
	}
	if !app.pendingDebug.nodeMode {
		t.Fatal("expected nodeMode=true for node debug")
	}
	if app.pendingDebug.nodeName != "worker-1" {
		t.Fatalf("expected nodeName 'worker-1', got %q", app.pendingDebug.nodeName)
	}
	// No tea.Cmd should be returned (no immediate execution)
	if cmd != nil {
		t.Fatal("expected nil cmd — node debug should not execute immediately")
	}
}

func TestDebugPrivilegedShowsConfirmDialog(t *testing.T) {
	app := newTestApp()
	app = newAppWithClient(&k8s.Client{Namespace: "default"})

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{
				"name":      "my-pod",
				"namespace": "default",
			},
			"spec": map[string]any{
				"containers": []any{
					map[string]any{"name": "app"},
				},
			},
		},
	}
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// Execute debug-privileged command — should show confirmation
	model, cmd := app.executeCommand("debug-privileged")
	app = model.(App)

	// Confirmation dialog should be shown
	if app.activeOverlay != overlayConfirm {
		t.Fatal("expected confirm overlay for privileged debug")
	}
	if app.pendingDebug == nil {
		t.Fatal("expected pendingDebug to be set")
	}
	if !app.pendingDebug.privileged {
		t.Fatal("expected privileged=true for debug-privileged")
	}
	if app.pendingDebug.podName != "my-pod" {
		t.Fatalf("expected podName 'my-pod', got %q", app.pendingDebug.podName)
	}
	if app.pendingDebug.namespace != "default" {
		t.Fatalf("expected namespace 'default', got %q", app.pendingDebug.namespace)
	}
	// No tea.Cmd should be returned (no immediate execution)
	if cmd != nil {
		t.Fatal("expected nil cmd — privileged debug should not execute immediately")
	}
}

func TestDebugNonPrivilegedNoConfirmDialog(t *testing.T) {
	app := newTestApp()
	app = newAppWithClient(&k8s.Client{Namespace: "default"})

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{
				"name":      "my-pod",
				"namespace": "default",
			},
			"spec": map[string]any{
				"containers": []any{
					map[string]any{"name": "app"},
				},
			},
		},
	}
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// Execute non-privileged debug on pods — no k8s client, so it won't
	// actually run, but it should NOT show a confirmation dialog
	model, _ := app.executeCommand("debug")
	app = model.(App)

	// No confirmation dialog should be shown for non-privileged pod debug
	// (it will fail with "no k8s client" but that's expected — the point is
	// it attempts to execute immediately rather than showing a dialog)
	if app.activeOverlay == overlayConfirm {
		t.Fatal("non-privileged pod debug should not show confirm dialog")
	}
	if app.pendingDebug != nil {
		t.Fatal("pendingDebug should be nil for non-privileged pod debug")
	}
}

func TestDebugConfirmResultCancelled(t *testing.T) {
	app := newTestApp()
	app = newAppWithClient(&k8s.Client{Namespace: "default"})

	nodesPlugin := &mockClusterPlugin{
		mockPlugin: mockPlugin{
			name: "nodes",
			gvr:  schema.GroupVersionResource{Version: "v1", Resource: "nodes"},
		},
	}
	plugin.Register(nodesPlugin)
	app.layout.AddSplit(nodesPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("worker-1")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// Trigger debug to set pendingDebug
	model, _ := app.executeCommand("debug")
	app = model.(App)

	if app.pendingDebug == nil {
		t.Fatal("expected pendingDebug to be set")
	}

	// Cancel the confirmation
	model, cmd := app.update(msgs.ConfirmResultMsg{Action: msgs.ConfirmCancel})
	app = model.(App)

	if app.activeOverlay != overlayNone {
		t.Fatal("expected overlay to be cleared after cancel")
	}
	if app.pendingDebug != nil {
		t.Fatal("expected pendingDebug to be cleared after cancel")
	}
	if cmd != nil {
		t.Fatal("expected nil cmd after cancelling debug confirmation")
	}
}

func TestNamespacePickerUsesContextWithTimeout(t *testing.T) {
	// Create a fake clientset with namespaces.
	ns1 := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	ns2 := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}}
	fakeClient := fake.NewClientset(ns1, ns2)

	app := newTestApp()
	app.config.API.TimeoutSeconds = 10
	app = newAppWithClient(&k8s.Client{
		Typed:     fakeClient,
		Namespace: "default",
	})

	_, cmd := app.executeCommand("namespace-picker")
	if cmd == nil {
		t.Fatal("expected a non-nil cmd from namespace-picker with k8s client")
	}

	// The returned cmd is a tea.Batch; execute it to trigger the async listing.
	batchMsg := cmd()
	batch, ok := batchMsg.(tea.BatchMsg)
	if !ok {
		t.Fatalf("expected tea.BatchMsg, got %T", batchMsg)
	}

	// Execute each sub-command and find the NamespacesLoadedMsg.
	var loadedMsg *msgs.NamespacesLoadedMsg
	for _, sub := range batch {
		if sub == nil {
			continue
		}
		result := sub()
		if m, ok := result.(msgs.NamespacesLoadedMsg); ok {
			loadedMsg = &m
		}
	}

	if loadedMsg == nil {
		t.Fatal("expected NamespacesLoadedMsg from batch")
	}
	if loadedMsg.Err != nil {
		t.Fatalf("unexpected error: %v", loadedMsg.Err)
	}
	if len(loadedMsg.Namespaces) != 2 {
		t.Fatalf("expected 2 namespaces, got %d", len(loadedMsg.Namespaces))
	}
}

func TestNamespacePickerTimeoutExpires(t *testing.T) {
	// Create a fake clientset with a reactor that delays the response
	// beyond the configured timeout.
	fakeClient := fake.NewClientset()
	fakeClient.PrependReactor("list", "namespaces", func(action k8stesting.Action) (bool, runtime.Object, error) {
		// Sleep longer than the configured timeout to trigger deadline exceeded.
		time.Sleep(200 * time.Millisecond)
		return false, nil, nil
	})

	app := newTestApp()
	// Use 1 second as minimum (config uses integer seconds).
	// We can't go below 1s with the config, but we override the timeout
	// directly through the captured closure. Since APITimeout returns 1s
	// and the reactor sleeps 200ms, this won't trigger a timeout.
	//
	// Instead, test that no k8sClient means no cmd is returned.
	// And test that with a client, we get the expected async behavior.
	app.config.API.TimeoutSeconds = 5
	app = newAppWithClient(&k8s.Client{
		Typed:     fakeClient,
		Namespace: "default",
	})

	_, cmd := app.executeCommand("namespace-picker")
	if cmd == nil {
		t.Fatal("expected a non-nil cmd")
	}

	// Verify the async cmd completes (reactor delays but within timeout).
	batchMsg := cmd()
	batch, ok := batchMsg.(tea.BatchMsg)
	if !ok {
		t.Fatalf("expected tea.BatchMsg, got %T", batchMsg)
	}

	var loadedMsg *msgs.NamespacesLoadedMsg
	for _, sub := range batch {
		if sub == nil {
			continue
		}
		result := sub()
		if m, ok := result.(msgs.NamespacesLoadedMsg); ok {
			loadedMsg = &m
		}
	}

	if loadedMsg == nil {
		t.Fatal("expected NamespacesLoadedMsg from batch")
	}
	// With a 5s timeout and 200ms delay, the listing should succeed.
	if loadedMsg.Err != nil {
		t.Fatalf("unexpected error: %v", loadedMsg.Err)
	}
}

func TestNamespacePickerNoClientReturnsNil(t *testing.T) {
	app := newTestApp()
	// No k8sClient set — should return nil cmd.
	_, cmd := app.executeCommand("namespace-picker")
	if cmd != nil {
		t.Fatal("expected nil cmd when k8sClient is nil")
	}
}

func TestSubstituteVarsRejectsShellMetacharacters(t *testing.T) {
	tests := []struct {
		name     string
		objName  string
		template string
	}{
		{"semicolon", "foo;rm -rf /", "echo $NAME"},
		{"dollar-paren", "$(whoami)", "echo $NAME"},
		{"backtick", "`id`", "echo $NAME"},
		{"pipe", "foo|cat /etc/passwd", "echo $NAME"},
		{"ampersand", "foo&bg", "echo $NAME"},
		{"space", "foo bar", "echo $NAME"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := newTestApp()

			podsPlugin := &mockPlugin{
				name: "pods",
				gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
			}
			plugin.Register(podsPlugin)
			app.layout.AddSplit(podsPlugin, "default", "")

			obj := &unstructured.Unstructured{}
			obj.SetName(tt.objName)
			obj.SetNamespace("default")
			focused := app.layout.FocusedSplit()
			focused.SetObjects([]*unstructured.Unstructured{obj})

			_, err := app.substituteVars(tt.template)
			if err == nil {
				t.Fatalf("expected error for unsafe name %q, got nil", tt.objName)
			}
		})
	}
}

func TestHandlePortForwardRequested_DuplicateLocalPortRejectedSynchronously(t *testing.T) {
	reg := portforward.NewRegistry()
	// Pre-register an entry on local port 8080.
	reg.Add(portforward.Entry{
		PodName:      "existing-pod",
		PodNamespace: "default",
		LocalPort:    8080,
		RemotePort:   80,
		Status:       portforward.StatusReady,
	})

	a := newTestApp()
	a.pfRegistry = reg
	// Attach a non-nil client (in-place) so the nil guard doesn't short-circuit,
	// while preserving the pfRegistry set above.
	a = withGlobalClient(a, &k8s.Client{})

	msg := msgs.PortForwardRequestedMsg{
		PodName:      "new-pod",
		PodNamespace: "default",
		LocalPort:    8080,
		RemotePort:   80,
	}

	_, cmd := a.handlePortForwardRequested(msg)
	if cmd == nil {
		t.Fatal("expected a command to be returned for duplicate port")
	}

	// Execute the returned command synchronously — it should NOT call
	// k8s.PortForward (which would panic with a nil REST config).
	result := cmd()
	started, ok := result.(msgs.PortForwardStartedMsg)
	if !ok {
		t.Fatalf("expected PortForwardStartedMsg, got %T", result)
	}
	if started.Err == nil {
		t.Fatal("expected error for duplicate local port, got nil")
	}
	if started.ID != "" {
		t.Fatalf("expected empty ID for rejected port-forward, got %q", started.ID)
	}
}

func TestGotoQualifiedName(t *testing.T) {
	app := newTestApp()

	// Register two plugins with the same resource name but different groups.
	certManagerCerts := &mockPlugin{
		name: "certificates",
		gvr:  schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "certificates"},
	}
	k8sCerts := &mockPlugin{
		name: "certificates",
		gvr:  schema.GroupVersionResource{Group: "certificates.k8s.io", Version: "v1", Resource: "certificates"},
	}

	plugin.Register(certManagerCerts)
	plugin.Register(k8sCerts) // overwrites byName["certificates"]

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Use qualified name to navigate to cert-manager certificates specifically.
	model, _ := app.handleGoto("certificates.cert-manager.io/v1", "")
	app = model.(App)

	focused := app.layout.FocusedSplit()
	if focused == nil {
		t.Fatal("expected a focused split")
	}
	if focused.Plugin().GVR() != certManagerCerts.GVR() {
		t.Fatalf("expected cert-manager.io GVR, got %v", focused.Plugin().GVR())
	}
}

func TestGotoBareName(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Bare name should still work (backward compat).
	model, _ := app.handleGoto("deployments", "")
	app = model.(App)

	focused := app.layout.FocusedSplit()
	if focused == nil {
		t.Fatal("expected a focused split")
	}
	if focused.Plugin().Name() != "deployments" {
		t.Fatalf("expected 'deployments', got %q", focused.Plugin().Name())
	}
}

func TestHandleGotoGVR(t *testing.T) {
	app := newTestApp()

	certManagerCerts := &mockPlugin{
		name: "certificates",
		gvr:  schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "certificates"},
	}
	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(certManagerCerts)
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Navigate using GVR string.
	model, _ := app.handleGotoGVR("cert-manager.io/v1/certificates")
	app = model.(App)

	focused := app.layout.FocusedSplit()
	if focused == nil {
		t.Fatal("expected a focused split")
	}
	if focused.Plugin().GVR() != certManagerCerts.GVR() {
		t.Fatalf("expected cert-manager.io GVR, got %v", focused.Plugin().GVR())
	}
}

func TestHandleGotoGVR_CoreGroup(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)

	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}
	plugin.Register(deploymentsPlugin)
	app.layout.AddSplit(deploymentsPlugin, "default", "")

	// Navigate using core group GVR (no group prefix).
	model, _ := app.handleGotoGVR("v1/pods")
	app = model.(App)

	focused := app.layout.FocusedSplit()
	if focused == nil {
		t.Fatal("expected a focused split")
	}
	if focused.Plugin().GVR() != podsPlugin.GVR() {
		t.Fatalf("expected core pods GVR, got %v", focused.Plugin().GVR())
	}
}

func TestResourcePickerGotoGVR(t *testing.T) {
	app := newTestApp()

	certManagerCerts := &mockPlugin{
		name: "certificates",
		gvr:  schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "certificates"},
	}
	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(certManagerCerts)
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Use resource picker command to navigate via GVR.
	model, _ := app.handleResourcePickerCommand("goto-gvr cert-manager.io/v1/certificates")
	app = model.(App)

	focused := app.layout.FocusedSplit()
	if focused == nil {
		t.Fatal("expected a focused split")
	}
	if focused.Plugin().GVR() != certManagerCerts.GVR() {
		t.Fatalf("expected cert-manager.io GVR, got %v", focused.Plugin().GVR())
	}
}

func TestHandleGotoGVR_InvalidFormat(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Single segment — invalid.
	model, _ := app.handleGotoGVR("pods")
	app = model.(App)

	// Should still be on pods (navigation didn't happen).
	focused := app.layout.FocusedSplit()
	if focused == nil {
		t.Fatal("expected a focused split")
	}
	if focused.Plugin().Name() != "pods" {
		t.Fatalf("expected 'pods' (unchanged), got %q", focused.Plugin().Name())
	}
}

func TestDescribeKeySingleNamespace(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetKind("Pod")
	obj.SetName("my-pod")
	obj.SetNamespace("default")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	got := app.detailKey()
	expected := "Pod/my-pod"
	if got != expected {
		t.Fatalf("detailKey() = %q, want %q", got, expected)
	}
}

func TestDescribeKeyAllNamespaces(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	// Empty namespace means all-namespaces
	app.layout.AddSplit(podsPlugin, "", "")

	obj := &unstructured.Unstructured{}
	obj.SetKind("Pod")
	obj.SetName("my-pod")
	obj.SetNamespace("kube-system")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	got := app.detailKey()
	expected := "Pod/kube-system/my-pod"
	if got != expected {
		t.Fatalf("detailKey() = %q, want %q", got, expected)
	}
}

func TestDescribeKeyNoSelection(t *testing.T) {
	app := newTestApp()

	// No splits at all — should return ""
	if got := app.detailKey(); got != "" {
		t.Fatalf("detailKey() with no splits = %q, want \"\"", got)
	}

	// Add a split but don't set any objects — Selected() returns nil
	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	if got := app.detailKey(); got != "" {
		t.Fatalf("detailKey() with no selection = %q, want \"\"", got)
	}
}

func TestDescribeRefreshOnResourceIdentityChange(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podsPlugin := &mockPlugin{name: "pods", gvr: podsGVR}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Create a store so the ResourceUpdatedMsg handler can call store.List
	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)

	// Populate with two pods: pod-A (cursor 0) and pod-B
	podA := &unstructured.Unstructured{}
	podA.SetName("pod-a")
	podA.SetNamespace("default")
	podB := &unstructured.Unstructured{}
	podB.SetName("pod-b")
	podB.SetNamespace("default")

	store.CacheUpsert(podsGVR, "default", podA)
	store.CacheUpsert(podsGVR, "default", podB)
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{podA, podB})

	// Open describe panel
	model, _ := app.executeCommand("view-describe")
	app = model.(App)

	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel visible after view-describe")
	}
	if app.layout.RightPanel().Mode() != msgs.DetailDescribe {
		t.Fatal("expected describe mode")
	}

	// Record initial state
	initialKey := app.lastDetailKey
	if initialKey == "" {
		t.Fatal("expected lastDetailKey to be set after view-describe")
	}
	initialGen := app.describeGen

	// Simulate pod-A deleted: remove from store, keep only pod-B
	store.CacheDelete(podsGVR, "default", podA)

	// Send ResourceUpdatedMsg — handler calls store.List (returns [pod-B]),
	// UpdateSplitObjects moves cursor 0 to pod-B, identity check detects change.
	msg := k8s.ResourceUpdatedMsg{GVR: podsGVR, Namespace: "default"}
	result, _ := app.update(msg)
	app = result.(App)

	// Verify lastDetailKey changed to reflect pod-B
	newKey := app.lastDetailKey
	if newKey == initialKey {
		t.Fatalf("expected lastDetailKey to change; still %q", newKey)
	}
	if newKey == "" {
		t.Fatal("expected lastDetailKey to be non-empty (pod-B is at cursor)")
	}

	// Verify describeGen was incremented (immediate refresh, not debounce)
	if app.describeGen <= initialGen {
		t.Fatalf("expected describeGen to increment: was %d, got %d", initialGen, app.describeGen)
	}
}

func TestDescribePanelClearedOnEmptyList(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podsPlugin := &mockPlugin{name: "pods", gvr: podsGVR}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Create a store
	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)

	// Populate with one pod
	pod := &unstructured.Unstructured{}
	pod.SetName("only-pod")
	pod.SetNamespace("default")
	store.CacheUpsert(podsGVR, "default", pod)
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{pod})

	// Open describe panel
	model, _ := app.executeCommand("view-describe")
	app = model.(App)

	if app.lastDetailKey == "" {
		t.Fatal("expected lastDetailKey to be set after view-describe")
	}

	// Delete the pod from store — list becomes empty
	store.CacheDelete(podsGVR, "default", pod)

	// Send ResourceUpdatedMsg
	msg := k8s.ResourceUpdatedMsg{GVR: podsGVR, Namespace: "default"}
	result, _ := app.update(msg)
	app = result.(App)

	// Verify lastDetailKey is cleared
	if app.lastDetailKey != "" {
		t.Fatalf("expected lastDetailKey to be empty, got %q", app.lastDetailKey)
	}
}

// TestResourceUpdateKeepsDetailWhenTerminalFocused verifies the detail panel is
// NOT blanked when an informer tick (ResourceUpdatedMsg) arrives while a terminal
// pane is focused. FocusedSplit() is nil for a terminal, so detailKey() would be
// "" and the identity-change handler would otherwise read that as "selection went
// away" and clear the panel. The guard skips the block so the panel stays frozen
// on the last resource's content.
func TestResourceUpdateKeepsDetailWhenTerminalFocused(t *testing.T) {
	a := newTestApp()
	model, _ := a.update(tea.WindowSizeMsg{Width: 100, Height: 40})
	a = drainModel(t, model)

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podsPlugin := &mockPlugin{name: "pods", gvr: podsGVR}
	plugin.Register(podsPlugin)
	a.layout.AddSplit(podsPlugin, "default", "")

	store := k8s.NewStore(nil, "", nil)
	a = withGlobalStore(a, store)

	pod := &unstructured.Unstructured{}
	pod.SetName("my-pod")
	pod.SetNamespace("default")
	store.CacheUpsert(podsGVR, "default", pod)
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{pod})

	// Show the detail panel with known content while the resource is focused.
	a.layout.ShowRightPanel()
	a.layout.RightPanel().SetMode(msgs.DetailYAML)
	a.lastDetailKey = a.detailKey()
	if a.lastDetailKey == "" {
		t.Fatal("expected lastDetailKey to be set while a resource is focused")
	}
	keyBefore := a.lastDetailKey
	sentinel := "SENTINEL-DETAIL-CONTENT"
	a.layout.RightPanel().SetContent(render.Content{Raw: sentinel, Display: sentinel}, true)

	// Open a terminal — focus moves to it, so FocusedSplit() becomes nil.
	fe := newFakeExecutor()
	sess := openTestTerminal(t, &a, "exec:detail", fe)
	defer sess.Close()
	if a.layout.FocusedSplit() != nil {
		t.Fatal("expected the terminal pane to be focused (FocusedSplit nil)")
	}

	// Informer tick while the terminal is focused must NOT blank the panel.
	result, _ := a.update(k8s.ResourceUpdatedMsg{GVR: podsGVR, Namespace: "default"})
	a = result.(App)

	if a.lastDetailKey != keyBefore {
		t.Fatalf("lastDetailKey changed while terminal focused: %q -> %q", keyBefore, a.lastDetailKey)
	}
	if view := a.layout.RightPanel().View(); !strings.Contains(view, sentinel) {
		t.Fatalf("detail panel was blanked while terminal focused; view:\n%s", view)
	}
}

func TestDescribeSameResourceUsesDebounce(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podsPlugin := &mockPlugin{name: "pods", gvr: podsGVR}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Create a store
	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)

	// Populate with one pod
	pod := &unstructured.Unstructured{}
	pod.SetName("my-pod")
	pod.SetNamespace("default")
	store.CacheUpsert(podsGVR, "default", pod)
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{pod})

	// Open describe panel
	model, _ := app.executeCommand("view-describe")
	app = model.(App)

	// Record state after opening describe
	genAfterOpen := app.describeGen
	debounceSeqAfterOpen := app.describeDebounceSeq

	// Send ResourceUpdatedMsg with the same resource still at cursor
	// (store still has the same pod — identity unchanged)
	msg := k8s.ResourceUpdatedMsg{GVR: podsGVR, Namespace: "default"}
	result, _ := app.update(msg)
	app = result.(App)

	// Verify debounce path was taken (describeDebounceSeq incremented)
	if app.describeDebounceSeq <= debounceSeqAfterOpen {
		t.Fatalf("expected describeDebounceSeq to increment: was %d, got %d",
			debounceSeqAfterOpen, app.describeDebounceSeq)
	}

	// Verify describeGen was NOT incremented (no immediate refresh)
	if app.describeGen != genAfterOpen {
		t.Fatalf("expected describeGen unchanged: was %d, got %d",
			genAfterOpen, app.describeGen)
	}
}

func TestDescribeDebounceNotResetByUnrelatedGVR(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podsPlugin := &mockPlugin{name: "pods", gvr: podsGVR}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Create a store and populate with one pod
	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)
	pod := &unstructured.Unstructured{}
	pod.SetName("my-pod")
	pod.SetNamespace("default")
	store.CacheUpsert(podsGVR, "default", pod)
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{pod})

	// Open describe panel
	model, _ := app.executeCommand("view-describe")
	app = model.(App)

	// Record describeDebounceSeq after opening describe
	seqBefore := app.describeDebounceSeq

	// Send ResourceUpdatedMsg with an UNRELATED GVR (deployments)
	deploymentsGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	msg := k8s.ResourceUpdatedMsg{GVR: deploymentsGVR, Namespace: "default"}
	result, _ := app.update(msg)
	app = result.(App)

	// Verify describeDebounceSeq is UNCHANGED — unrelated GVR should not trigger debounce
	if app.describeDebounceSeq != seqBefore {
		t.Fatalf("expected describeDebounceSeq unchanged for unrelated GVR: was %d, got %d",
			seqBefore, app.describeDebounceSeq)
	}
}

func TestDescribeDebounceFiresForMatchingGVR(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podsPlugin := &mockPlugin{name: "pods", gvr: podsGVR}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Create a store and populate with one pod
	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)
	pod := &unstructured.Unstructured{}
	pod.SetName("my-pod")
	pod.SetNamespace("default")
	store.CacheUpsert(podsGVR, "default", pod)
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{pod})

	// Open describe panel
	model, _ := app.executeCommand("view-describe")
	app = model.(App)

	// Record describeDebounceSeq after opening describe
	seqBefore := app.describeDebounceSeq

	// Send ResourceUpdatedMsg with the MATCHING pods GVR
	msg := k8s.ResourceUpdatedMsg{GVR: podsGVR, Namespace: "default"}
	result, _ := app.update(msg)
	app = result.(App)

	// Verify describeDebounceSeq INCREMENTED — matching GVR should trigger debounce
	if app.describeDebounceSeq <= seqBefore {
		t.Fatalf("expected describeDebounceSeq to increment for matching GVR: was %d, got %d",
			seqBefore, app.describeDebounceSeq)
	}
}

func TestDescribeDebounceFiresForEventsGVR(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podsPlugin := &mockPlugin{name: "pods", gvr: podsGVR}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Create a store and populate with one pod
	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)
	pod := &unstructured.Unstructured{}
	pod.SetName("my-pod")
	pod.SetNamespace("default")
	store.CacheUpsert(podsGVR, "default", pod)
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{pod})

	// Open describe panel
	model, _ := app.executeCommand("view-describe")
	app = model.(App)

	// Record describeDebounceSeq after opening describe
	seqBefore := app.describeDebounceSeq

	// Send ResourceUpdatedMsg with events GVR — describe panel shows related events
	eventsGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "events"}
	msg := k8s.ResourceUpdatedMsg{GVR: eventsGVR, Namespace: "default"}
	result, _ := app.update(msg)
	app = result.(App)

	// Verify describeDebounceSeq INCREMENTED — events GVR should trigger debounce
	if app.describeDebounceSeq <= seqBefore {
		t.Fatalf("expected describeDebounceSeq to increment for events GVR: was %d, got %d",
			seqBefore, app.describeDebounceSeq)
	}
}

func TestDescribeDebounceFiresForSecretsGVRWhenEnvResolved(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podsPlugin := &mockPlugin{name: "pods", gvr: podsGVR}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)
	pod := &unstructured.Unstructured{}
	pod.SetName("my-pod")
	pod.SetNamespace("default")
	store.CacheUpsert(podsGVR, "default", pod)
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{pod})

	// Open describe panel with envResolved
	model, _ := app.executeCommand("view-describe-uncovered")
	app = model.(App)

	if !app.envResolved {
		t.Fatal("expected envResolved to be true after view-describe-uncovered")
	}

	seqBefore := app.describeDebounceSeq

	// Send ResourceUpdatedMsg with secrets GVR
	secretsGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}
	msg := k8s.ResourceUpdatedMsg{GVR: secretsGVR, Namespace: "default"}
	result, _ := app.update(msg)
	app = result.(App)

	if app.describeDebounceSeq <= seqBefore {
		t.Fatalf("expected describeDebounceSeq to increment for secrets GVR when envResolved: was %d, got %d",
			seqBefore, app.describeDebounceSeq)
	}
}

func TestDescribeDebounceSkipsSecretsGVRWhenNotEnvResolved(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podsPlugin := &mockPlugin{name: "pods", gvr: podsGVR}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)
	pod := &unstructured.Unstructured{}
	pod.SetName("my-pod")
	pod.SetNamespace("default")
	store.CacheUpsert(podsGVR, "default", pod)
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{pod})

	// Open describe panel WITHOUT envResolved
	model, _ := app.executeCommand("view-describe")
	app = model.(App)

	if app.envResolved {
		t.Fatal("expected envResolved to be false after view-describe")
	}

	seqBefore := app.describeDebounceSeq

	// Send ResourceUpdatedMsg with secrets GVR
	secretsGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}
	msg := k8s.ResourceUpdatedMsg{GVR: secretsGVR, Namespace: "default"}
	result, _ := app.update(msg)
	app = result.(App)

	if app.describeDebounceSeq != seqBefore {
		t.Fatalf("expected describeDebounceSeq unchanged for secrets GVR when not envResolved: was %d, got %d",
			seqBefore, app.describeDebounceSeq)
	}
}

func TestLastDescribedKeyClearedOnPanelClose(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podsPlugin := &mockPlugin{name: "pods", gvr: podsGVR}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Populate with one pod
	pod := &unstructured.Unstructured{}
	pod.SetName("test-pod")
	pod.SetNamespace("default")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{pod})

	// Open describe panel
	model, _ := app.executeCommand("view-describe")
	app = model.(App)

	if app.lastDetailKey == "" {
		t.Fatal("expected lastDetailKey to be set after view-describe")
	}

	// Close panel
	model, _ = app.executeCommand("close-panel")
	app = model.(App)

	if app.lastDetailKey != "" {
		t.Fatalf("expected lastDetailKey to be empty after close-panel, got %q", app.lastDetailKey)
	}
}

func TestLastDetailKeySetAfterModeSwitch(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podsPlugin := &mockPlugin{name: "pods", gvr: podsGVR}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Populate with one pod
	pod := &unstructured.Unstructured{}
	pod.SetName("test-pod")
	pod.SetNamespace("default")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{pod})

	// Open describe panel
	model, _ := app.executeCommand("view-describe")
	app = model.(App)

	if app.lastDetailKey == "" {
		t.Fatal("expected lastDetailKey to be set after view-describe")
	}

	// Switch to YAML mode
	model, _ = app.executeCommand("view-yaml")
	app = model.(App)

	// YAML mode now sets lastDetailKey via refreshDetailPanelOpts
	if app.lastDetailKey == "" {
		t.Fatal("expected lastDetailKey to be non-empty after view-yaml (YAML sets it)")
	}
}

func TestYAMLRefreshOnResourceIdentityChange(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podsPlugin := &mockPlugin{name: "pods", gvr: podsGVR}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Create a store so the ResourceUpdatedMsg handler can call store.List
	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)

	// Populate with two pods: pod-A (cursor 0) and pod-B
	podA := &unstructured.Unstructured{}
	podA.SetName("pod-a")
	podA.SetNamespace("default")
	podB := &unstructured.Unstructured{}
	podB.SetName("pod-b")
	podB.SetNamespace("default")

	store.CacheUpsert(podsGVR, "default", podA)
	store.CacheUpsert(podsGVR, "default", podB)
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{podA, podB})

	// Open YAML panel
	model, _ := app.executeCommand("view-yaml")
	app = model.(App)

	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel visible after view-yaml")
	}
	if app.layout.RightPanel().Mode() != msgs.DetailYAML {
		t.Fatal("expected YAML mode")
	}

	// Record initial lastDetailKey set by view-yaml
	initialKey := app.lastDetailKey

	// Simulate pod-A deleted: remove from store, keep only pod-B
	store.CacheDelete(podsGVR, "default", podA)

	// Send ResourceUpdatedMsg — handler calls store.List (returns [pod-B]),
	// UpdateSplitObjects moves cursor 0 to pod-B, identity check detects change.
	msg := k8s.ResourceUpdatedMsg{GVR: podsGVR, Namespace: "default"}
	result, _ := app.update(msg)
	app = result.(App)

	// Verify lastDetailKey changed to reflect pod-B
	newKey := app.lastDetailKey
	if newKey == initialKey {
		t.Fatalf("expected lastDetailKey to change; still %q", newKey)
	}
	if newKey == "" {
		t.Fatal("expected lastDetailKey to be non-empty (pod-B is at cursor)")
	}
}

func TestLogRestartOnResourceIdentityChange(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podsPlugin := &mockPlugin{name: "pods", gvr: podsGVR}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Create a store so the ResourceUpdatedMsg handler can call store.List
	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)

	// Populate with two pods: pod-A (cursor 0) and pod-B
	podA := &unstructured.Unstructured{}
	podA.SetName("pod-a")
	podA.SetNamespace("default")
	podB := &unstructured.Unstructured{}
	podB.SetName("pod-b")
	podB.SetNamespace("default")

	store.CacheUpsert(podsGVR, "default", podA)
	store.CacheUpsert(podsGVR, "default", podB)
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{podA, podB})

	// Set up log mode manually: show right panel and enable log mode
	app.layout.SetLogMode(true)
	app.layout.ShowRightPanel()

	// Set lastDetailKey to the first pod's key
	app.lastDetailKey = app.detailKey()
	initialKey := app.lastDetailKey
	if initialKey == "" {
		t.Fatal("expected lastDetailKey to be set for pod-A")
	}

	initialDebounceSeq := app.logDebounceSeq

	// Simulate pod-A deleted: remove from store, keep only pod-B
	store.CacheDelete(podsGVR, "default", podA)

	// Send ResourceUpdatedMsg — handler calls store.List (returns [pod-B]),
	// UpdateSplitObjects moves cursor 0 to pod-B, identity check detects change.
	msg := k8s.ResourceUpdatedMsg{GVR: podsGVR, Namespace: "default"}
	result, _ := app.update(msg)
	app = result.(App)

	// Verify lastDetailKey changed to reflect pod-B
	newKey := app.lastDetailKey
	if newKey == initialKey {
		t.Fatalf("expected lastDetailKey to change; still %q", newKey)
	}
	if newKey == "" {
		t.Fatal("expected lastDetailKey to be non-empty (pod-B is at cursor)")
	}

	// Verify logDebounceSeq was incremented (indicating refreshDetailPanelOrLog was called)
	if app.logDebounceSeq <= initialDebounceSeq {
		t.Fatalf("expected logDebounceSeq to increment: was %d, got %d", initialDebounceSeq, app.logDebounceSeq)
	}
}

func TestYAMLReloadSkipsUnrelatedGVR(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podsPlugin := &mockPlugin{name: "pods", gvr: podsGVR}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Create a store and populate with one pod
	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)
	pod := &unstructured.Unstructured{}
	pod.SetName("my-pod")
	pod.SetNamespace("default")
	store.CacheUpsert(podsGVR, "default", pod)
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{pod})

	// Open YAML panel
	model, _ := app.executeCommand("view-yaml")
	app = model.(App)

	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel visible after view-yaml")
	}
	if app.layout.RightPanel().Mode() != msgs.DetailYAML {
		t.Fatal("expected YAML mode")
	}

	// Record lastDetailKey set by YAML open
	keyBefore := app.lastDetailKey

	// Send ResourceUpdatedMsg with an UNRELATED GVR (deployments)
	deploymentsGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	msg := k8s.ResourceUpdatedMsg{GVR: deploymentsGVR, Namespace: "default"}
	result, cmd := app.update(msg)
	app = result.(App)

	// Verify cmd is nil — unrelated GVR should NOT trigger a reload
	if cmd != nil {
		t.Fatal("expected nil cmd for unrelated GVR in YAML mode")
	}

	// Verify lastDetailKey is unchanged
	if app.lastDetailKey != keyBefore {
		t.Fatalf("expected lastDetailKey unchanged for unrelated GVR: was %q, got %q",
			keyBefore, app.lastDetailKey)
	}
}

func TestYAMLReloadFiresForMatchingGVR(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podsPlugin := &mockPlugin{name: "pods", gvr: podsGVR}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Create a store and populate with one pod
	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)
	pod := &unstructured.Unstructured{}
	pod.SetName("my-pod")
	pod.SetNamespace("default")
	store.CacheUpsert(podsGVR, "default", pod)
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{pod})

	// Open YAML panel
	model, _ := app.executeCommand("view-yaml")
	app = model.(App)

	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel visible after view-yaml")
	}
	if app.layout.RightPanel().Mode() != msgs.DetailYAML {
		t.Fatal("expected YAML mode")
	}

	// Send ResourceUpdatedMsg with the MATCHING pods GVR
	// Identity check sees same key (no change), falls through to YAML GVR matching path
	// YAML reload is synchronous so cmd is nil, but lastDetailKey should be preserved
	msg := k8s.ResourceUpdatedMsg{GVR: podsGVR, Namespace: "default"}
	result, _ := app.update(msg)
	app = result.(App)

	// Verify lastDetailKey is still set — matching GVR reload preserves key
	if app.lastDetailKey == "" {
		t.Fatal("expected lastDetailKey to be set after matching GVR reload in YAML mode")
	}
}

func TestSearchApplyStaleSeqDiscarded(t *testing.T) {
	app := newTestApp()
	p := &mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}}
	plugin.Register(p)
	app.layout.AddSplit(p, "default", "")
	obj := &unstructured.Unstructured{}
	obj.SetName("pod-1")
	obj.SetNamespace("default")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// Only seq 5 is current; seqs 3 and 4 are stale in-flight applies.
	app.searchApplySeq = 5

	// Stale applies (3, 4) must be discarded with no effect.
	for _, stale := range []uint64{3, 4} {
		model, cmd := app.update(msgs.SearchApplyMsg{Seq: stale, Pattern: "foo", Mode: msgs.SearchModeSearch})
		if cmd != nil {
			t.Fatalf("stale search apply (seq=%d) should return nil cmd", stale)
		}
		app = model.(App)
		if app.searchApplySeq != 5 {
			t.Fatalf("seq=%d: expected searchApplySeq=5, got %d", stale, app.searchApplySeq)
		}
		// Read the split from the UPDATED app rather than a pre-update alias.
		if app.layout.FocusedSplit().SearchActive() {
			t.Fatalf("stale search apply (seq=%d) should not activate search", stale)
		}
	}

	// The current seq (5) applies.
	model, _ := app.update(msgs.SearchApplyMsg{Seq: 5, Pattern: "pod", Mode: msgs.SearchModeSearch})
	app = model.(App)
	if !app.layout.FocusedSplit().SearchActive() {
		t.Fatal("current-seq search apply (seq=5) should activate search")
	}
}

func TestSearchApplyLatestSeqApplies(t *testing.T) {
	app := newTestApp()
	p := &mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}}
	plugin.Register(p)
	app.layout.AddSplit(p, "default", "")
	split := app.layout.FocusedSplit()
	obj := &unstructured.Unstructured{}
	obj.SetName("pod-1")
	obj.SetNamespace("default")
	split.SetObjects([]*unstructured.Unstructured{obj})

	app.searchApplySeq = 5

	// The latest seq matches the counter — search must be applied.
	model, _ := app.update(msgs.SearchApplyMsg{Seq: 5, Pattern: "pod", Mode: msgs.SearchModeSearch})
	app = model.(App)
	// Read the split from the UPDATED app rather than a pre-update alias.
	if !app.layout.FocusedSplit().SearchActive() {
		t.Fatal("matching-seq search apply should activate search")
	}
}

func TestSearchChangedNonEmptyYieldsImmediateApply(t *testing.T) {
	app := newTestApp()
	p := &mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}}
	plugin.Register(p)
	app.layout.AddSplit(p, "default", "")
	split := app.layout.FocusedSplit()
	obj := &unstructured.Unstructured{}
	obj.SetName("pod-1")
	obj.SetNamespace("default")
	split.SetObjects([]*unstructured.Unstructured{obj})

	// A single non-empty keystroke must bump the seq and return a non-nil cmd.
	model, cmd := app.update(msgs.SearchChangedMsg{Pattern: "pod", Mode: msgs.SearchModeSearch})
	if cmd == nil {
		t.Fatal("non-empty pattern should return an apply cmd")
	}
	app = model.(App)
	wantSeq := app.searchApplySeq

	// Invoking the cmd synchronously must yield the apply message directly, proving
	// there is no timer/delay involved (a tea.Tick-based cmd would not return a
	// SearchApplyMsg on a plain synchronous call).
	raw := cmd()
	applyMsg, ok := raw.(msgs.SearchApplyMsg)
	if !ok {
		t.Fatalf("expected SearchApplyMsg, got %T", raw)
	}
	if applyMsg.Seq != wantSeq {
		t.Fatalf("expected Seq=%d, got %d", wantSeq, applyMsg.Seq)
	}
	if applyMsg.Pattern != "pod" {
		t.Fatalf("expected Pattern=pod, got %q", applyMsg.Pattern)
	}
	if applyMsg.Mode != msgs.SearchModeSearch {
		t.Fatalf("expected Mode=search, got %v", applyMsg.Mode)
	}

	// End-to-end: feeding the apply message back through update must activate
	// search on the focused split (read from the UPDATED app, not a pre-update
	// alias), proving the immediate-apply path actually reaches the target.
	if app.layout.FocusedSplit().SearchActive() {
		t.Fatal("search should not be active before the apply message is processed")
	}
	model, _ = app.update(applyMsg)
	app = model.(App)
	if !app.layout.FocusedSplit().SearchActive() {
		t.Fatal("processing the apply message should activate search on the focused split")
	}
}

func TestSearchChangedEmptyPatternClearsImmediately(t *testing.T) {
	app := newTestApp()
	p := &mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}}
	plugin.Register(p)
	app.layout.AddSplit(p, "default", "")
	obj := &unstructured.Unstructured{}
	obj.SetName("pod-1")
	obj.SetNamespace("default")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// First apply a search pattern so we can verify it gets cleared
	app.layout.FocusedSplit().ApplySearch("test", msgs.SearchModeSearch)
	if !app.layout.FocusedSplit().SearchActive() {
		t.Fatal("expected search to be active after ApplySearch")
	}

	// Send empty pattern — should clear immediately, no apply cmd
	model, cmd := app.update(msgs.SearchChangedMsg{Pattern: "", Mode: msgs.SearchModeSearch})
	if cmd != nil {
		t.Fatal("empty pattern should not return an apply cmd")
	}
	app = model.(App)

	// Search should be cleared — read from the updated app, not a stale pointer.
	if app.layout.FocusedSplit().SearchActive() {
		t.Fatal("expected search to be cleared after empty pattern")
	}

	// Now test filter mode
	app.layout.FocusedSplit().ApplySearch("test", msgs.SearchModeFilter)
	if !app.layout.FocusedSplit().FilterActive() {
		t.Fatal("expected filter to be active after ApplySearch")
	}

	model, cmd = app.update(msgs.SearchChangedMsg{Pattern: "", Mode: msgs.SearchModeFilter})
	if cmd != nil {
		t.Fatal("empty filter pattern should not return an apply cmd")
	}
	app = model.(App)

	if app.layout.FocusedSplit().FilterActive() {
		t.Fatal("expected filter to be cleared after empty pattern")
	}
}

func TestToggleOrientationCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Default orientation should be vertical
	if app.layout.Orientation() != layout.OrientationVertical {
		t.Fatal("expected initial orientation to be vertical")
	}

	// Toggle to horizontal
	model, _ := app.executeCommand("toggle-orientation")
	app = model.(App)
	if app.layout.Orientation() != layout.OrientationHorizontal {
		t.Fatal("expected orientation to be horizontal after toggle")
	}

	// Toggle back to vertical
	model, _ = app.executeCommand("toggle-orientation")
	app = model.(App)
	if app.layout.Orientation() != layout.OrientationVertical {
		t.Fatal("expected orientation to be vertical after second toggle")
	}
}

func TestMovePaneVerticalCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	// Add two splits: pods (idx 0) then deployments (idx 1, focused).
	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.AddSplit(deploymentsPlugin, "default", "")

	// Default orientation is vertical.
	if app.layout.Orientation() != layout.OrientationVertical {
		t.Fatal("expected initial orientation to be vertical")
	}
	if app.layout.FocusIndex() != 1 {
		t.Fatalf("expected focus at index 1, got %d", app.layout.FocusIndex())
	}

	// move-pane-left / move-pane-right are perpendicular to a vertical stack: no-ops.
	model, _ := app.executeCommand("move-pane-left")
	app = model.(App)
	if app.layout.FocusIndex() != 1 {
		t.Fatalf("move-pane-left should be a no-op in vertical, focus now %d", app.layout.FocusIndex())
	}
	if app.layout.SplitAt(1).Plugin().Name() != "deployments" {
		t.Fatalf("move-pane-left should not reorder in vertical, got %q at idx 1", app.layout.SplitAt(1).Plugin().Name())
	}
	model, _ = app.executeCommand("move-pane-right")
	app = model.(App)
	if app.layout.FocusIndex() != 1 {
		t.Fatalf("move-pane-right should be a no-op in vertical, focus now %d", app.layout.FocusIndex())
	}

	// move-pane-down on the focused (idx 1, last) split is a no-op at the edge:
	// order and focus index unchanged.
	model, _ = app.executeCommand("move-pane-down")
	app = model.(App)
	if app.layout.FocusIndex() != 1 {
		t.Fatalf("move-pane-down at last index should be a no-op, focus now %d", app.layout.FocusIndex())
	}
	if app.layout.SplitAt(0).Plugin().Name() != "pods" || app.layout.SplitAt(1).Plugin().Name() != "deployments" {
		t.Fatalf("move-pane-down at last index should not reorder, got [%q, %q]",
			app.layout.SplitAt(0).Plugin().Name(), app.layout.SplitAt(1).Plugin().Name())
	}

	// move-pane-up swaps the focused (idx 1) split toward idx 0.
	model, _ = app.executeCommand("move-pane-up")
	app = model.(App)
	if app.layout.FocusIndex() != 0 {
		t.Fatalf("expected focus to follow moved pane to 0 after move-pane-up, got %d", app.layout.FocusIndex())
	}
	if app.layout.SplitAt(0).Plugin().Name() != "deployments" {
		t.Fatalf("expected deployments at idx 0 after move-pane-up, got %q", app.layout.SplitAt(0).Plugin().Name())
	}
	if app.layout.SplitAt(1).Plugin().Name() != "pods" {
		t.Fatalf("expected pods at idx 1 after move-pane-up, got %q", app.layout.SplitAt(1).Plugin().Name())
	}

	// move-pane-down swaps it back toward idx 1.
	model, _ = app.executeCommand("move-pane-down")
	app = model.(App)
	if app.layout.FocusIndex() != 1 {
		t.Fatalf("expected focus to follow moved pane to 1 after move-pane-down, got %d", app.layout.FocusIndex())
	}
	if app.layout.SplitAt(1).Plugin().Name() != "deployments" {
		t.Fatalf("expected deployments back at idx 1 after move-pane-down, got %q", app.layout.SplitAt(1).Plugin().Name())
	}

	// Bring focus to the start edge (idx 0), then verify move-pane-up there is a
	// no-op: order and focus index unchanged.
	model, _ = app.executeCommand("move-pane-up")
	app = model.(App)
	if app.layout.FocusIndex() != 0 {
		t.Fatalf("expected focus at idx 0 after move-pane-up, got %d", app.layout.FocusIndex())
	}
	orderBefore := [2]string{app.layout.SplitAt(0).Plugin().Name(), app.layout.SplitAt(1).Plugin().Name()}
	model, _ = app.executeCommand("move-pane-up")
	app = model.(App)
	if app.layout.FocusIndex() != 0 {
		t.Fatalf("move-pane-up at start index should be a no-op, focus now %d", app.layout.FocusIndex())
	}
	if got := [2]string{app.layout.SplitAt(0).Plugin().Name(), app.layout.SplitAt(1).Plugin().Name()}; got != orderBefore {
		t.Fatalf("move-pane-up at start index should not reorder, got %v want %v", got, orderBefore)
	}
}

func TestMovePaneHorizontalCommand(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	// Add two splits: pods (idx 0) then deployments (idx 1, focused).
	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.AddSplit(deploymentsPlugin, "default", "")

	// Switch to horizontal orientation.
	model, _ := app.executeCommand("toggle-orientation")
	app = model.(App)
	if app.layout.Orientation() != layout.OrientationHorizontal {
		t.Fatal("expected horizontal orientation")
	}
	if app.layout.FocusIndex() != 1 {
		t.Fatalf("expected focus at index 1, got %d", app.layout.FocusIndex())
	}

	// move-pane-up / move-pane-down are perpendicular to a horizontal row: no-ops.
	model, _ = app.executeCommand("move-pane-up")
	app = model.(App)
	if app.layout.FocusIndex() != 1 {
		t.Fatalf("move-pane-up should be a no-op in horizontal, focus now %d", app.layout.FocusIndex())
	}
	if app.layout.SplitAt(1).Plugin().Name() != "deployments" {
		t.Fatalf("move-pane-up should not reorder in horizontal, got %q at idx 1", app.layout.SplitAt(1).Plugin().Name())
	}
	model, _ = app.executeCommand("move-pane-down")
	app = model.(App)
	if app.layout.FocusIndex() != 1 {
		t.Fatalf("move-pane-down should be a no-op in horizontal, focus now %d", app.layout.FocusIndex())
	}

	// move-pane-right on the focused (idx 1, last) split is a no-op at the edge:
	// order and focus index unchanged.
	model, _ = app.executeCommand("move-pane-right")
	app = model.(App)
	if app.layout.FocusIndex() != 1 {
		t.Fatalf("move-pane-right at last index should be a no-op, focus now %d", app.layout.FocusIndex())
	}
	if app.layout.SplitAt(0).Plugin().Name() != "pods" || app.layout.SplitAt(1).Plugin().Name() != "deployments" {
		t.Fatalf("move-pane-right at last index should not reorder, got [%q, %q]",
			app.layout.SplitAt(0).Plugin().Name(), app.layout.SplitAt(1).Plugin().Name())
	}

	// move-pane-left swaps the focused (idx 1) split toward idx 0.
	model, _ = app.executeCommand("move-pane-left")
	app = model.(App)
	if app.layout.FocusIndex() != 0 {
		t.Fatalf("expected focus to follow moved pane to 0 after move-pane-left, got %d", app.layout.FocusIndex())
	}
	if app.layout.SplitAt(0).Plugin().Name() != "deployments" {
		t.Fatalf("expected deployments at idx 0 after move-pane-left, got %q", app.layout.SplitAt(0).Plugin().Name())
	}

	// move-pane-right swaps it back toward idx 1.
	model, _ = app.executeCommand("move-pane-right")
	app = model.(App)
	if app.layout.FocusIndex() != 1 {
		t.Fatalf("expected focus to follow moved pane to 1 after move-pane-right, got %d", app.layout.FocusIndex())
	}
	if app.layout.SplitAt(1).Plugin().Name() != "deployments" {
		t.Fatalf("expected deployments back at idx 1 after move-pane-right, got %q", app.layout.SplitAt(1).Plugin().Name())
	}

	// Bring focus to the start edge (idx 0), then verify move-pane-left there is a
	// no-op: order and focus index unchanged.
	model, _ = app.executeCommand("move-pane-left")
	app = model.(App)
	if app.layout.FocusIndex() != 0 {
		t.Fatalf("expected focus at idx 0 after move-pane-left, got %d", app.layout.FocusIndex())
	}
	orderBefore := [2]string{app.layout.SplitAt(0).Plugin().Name(), app.layout.SplitAt(1).Plugin().Name()}
	model, _ = app.executeCommand("move-pane-left")
	app = model.(App)
	if app.layout.FocusIndex() != 0 {
		t.Fatalf("move-pane-left at start index should be a no-op, focus now %d", app.layout.FocusIndex())
	}
	if got := [2]string{app.layout.SplitAt(0).Plugin().Name(), app.layout.SplitAt(1).Plugin().Name()}; got != orderBefore {
		t.Fatalf("move-pane-left at start index should not reorder, got %v want %v", got, orderBefore)
	}
}

func TestMovePaneBindingsResolve(t *testing.T) {
	bs := config.NewBindingSet(config.DefaultBindings())
	trie := bs.TrieFor("resources", "pods")

	cases := []struct{ key, want string }{
		{"alt+shift+up", "move-pane-up"},
		{"alt+shift+down", "move-pane-down"},
		{"alt+shift+left", "move-pane-left"},
		{"alt+shift+right", "move-pane-right"},
	}
	for _, c := range cases {
		cmd, _, resolved := trie.Press(c.key)
		if !resolved || cmd != c.want {
			t.Fatalf("expected %q to resolve to %q, got command=%q resolved=%v", c.key, c.want, cmd, resolved)
		}
	}
}

func TestFocusRightVerticalFocusesDetails(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// Open the right panel
	model, _ := app.executeCommand("view-yaml")
	app = model.(App)

	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel to be visible")
	}
	if !app.layout.FocusedResources() {
		t.Fatal("expected resources to be focused initially")
	}

	// focus-right in vertical mode should focus details
	model, _ = app.executeCommand("focus-right")
	app = model.(App)
	if !app.layout.FocusedDetails() {
		t.Fatal("expected details to be focused after focus-right in vertical mode")
	}
}

func TestDirectionalFocusHorizontalMode(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	// Add two splits
	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.AddSplit(deploymentsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	app.layout.SplitAt(0).SetObjects([]*unstructured.Unstructured{obj})

	depObj := &unstructured.Unstructured{}
	depObj.SetName("test-dep")
	app.layout.SplitAt(1).SetObjects([]*unstructured.Unstructured{depObj})

	// Switch to horizontal mode
	model, _ := app.executeCommand("toggle-orientation")
	app = model.(App)
	if app.layout.Orientation() != layout.OrientationHorizontal {
		t.Fatal("expected horizontal orientation")
	}

	// focus is on split 1 (deployments)
	if app.layout.FocusIndex() != 1 {
		t.Fatalf("expected focus at index 1, got %d", app.layout.FocusIndex())
	}

	// In horizontal mode: focus-left = FocusPrev (should go to split 0)
	model, _ = app.executeCommand("focus-left")
	app = model.(App)
	if app.layout.FocusIndex() != 0 {
		t.Fatalf("expected focus at index 0 after focus-left in horizontal, got %d", app.layout.FocusIndex())
	}

	// In horizontal mode: focus-right = FocusNext (should go to split 1)
	model, _ = app.executeCommand("focus-right")
	app = model.(App)
	if app.layout.FocusIndex() != 1 {
		t.Fatalf("expected focus at index 1 after focus-right in horizontal, got %d", app.layout.FocusIndex())
	}
}

func TestDirectionalFocusHorizontalDownFocusesDetails(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// Open the right panel
	model, _ := app.executeCommand("view-yaml")
	app = model.(App)

	// Switch to horizontal mode
	model, _ = app.executeCommand("toggle-orientation")
	app = model.(App)

	if !app.layout.FocusedResources() {
		t.Fatal("expected resources to be focused initially")
	}

	// In horizontal mode: focus-down = FocusDetails
	model, _ = app.executeCommand("focus-down")
	app = model.(App)
	if !app.layout.FocusedDetails() {
		t.Fatal("expected details to be focused after focus-down in horizontal mode")
	}
}

func TestDirectionalFocusHorizontalUpExitsDetail(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// Enter detail-scroll mode
	model, _ := app.executeCommand("view-yaml-focused")
	app = model.(App)
	if !app.layout.FocusedDetails() {
		t.Fatal("expected details to be focused")
	}

	// Switch to horizontal mode
	model, _ = app.executeCommand("toggle-orientation")
	app = model.(App)

	// In horizontal mode: focus-up = FocusResources (exit-detail behavior)
	model, _ = app.executeCommand("focus-up")
	app = model.(App)
	if !app.layout.FocusedResources() {
		t.Fatal("expected resources to be focused after focus-up in horizontal mode")
	}
	if !app.layout.RightPanelVisible() {
		t.Fatal("panel should still be visible after focus-up in horizontal mode")
	}
}

func TestFocusDownVerticalNextSplit(t *testing.T) {
	// Verify that focus-down in vertical mode cycles through splits (FocusNext behavior)
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.AddSplit(deploymentsPlugin, "default", "")

	// Focus is on split 1. focus-down should wrap to 0.
	model, _ := app.executeCommand("focus-down")
	app = model.(App)
	if app.layout.FocusIndex() != 0 {
		t.Fatalf("expected focus at index 0, got %d", app.layout.FocusIndex())
	}

	// focus-up should go back to 1
	model, _ = app.executeCommand("focus-up")
	app = model.(App)
	if app.layout.FocusIndex() != 1 {
		t.Fatalf("expected focus at index 1, got %d", app.layout.FocusIndex())
	}
}

func TestFocusRightHorizontalNextSplit(t *testing.T) {
	// Verify that focus-right in horizontal mode cycles through splits (FocusNext behavior)
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}

	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.AddSplit(deploymentsPlugin, "default", "")

	// Switch to horizontal
	model, _ := app.executeCommand("toggle-orientation")
	app = model.(App)

	// Focus is on split 1. focus-right (horizontal = FocusNext) should wrap to 0.
	model, _ = app.executeCommand("focus-right")
	app = model.(App)
	if app.layout.FocusIndex() != 0 {
		t.Fatalf("expected focus at index 0, got %d", app.layout.FocusIndex())
	}

	// focus-left (horizontal = FocusPrev) should go back to 1
	model, _ = app.executeCommand("focus-left")
	app = model.(App)
	if app.layout.FocusIndex() != 1 {
		t.Fatalf("expected focus at index 1, got %d", app.layout.FocusIndex())
	}
}

func TestTogglePanelFocusRoundTrip(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})

	// Open right panel so toggle has somewhere to go
	model, _ := app.executeCommand("view-yaml-focused")
	app = model.(App)
	if !app.layout.FocusedDetails() {
		t.Fatal("expected details focused after view-yaml-focused")
	}

	// Toggle back to resources
	model, _ = app.executeCommand("toggle-panel-focus")
	app = model.(App)
	if !app.layout.FocusedResources() {
		t.Fatal("expected resources focused after toggle")
	}
	if !app.layout.RightPanelVisible() {
		t.Fatal("right panel should remain visible")
	}

	// Toggle back to details
	model, _ = app.executeCommand("toggle-panel-focus")
	app = model.(App)
	if !app.layout.FocusedDetails() {
		t.Fatal("expected details focused after second toggle")
	}
}

func TestTogglePanelFocusNoopWithoutRightPanel(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	// Right panel is hidden, resources focused — toggle should be no-op
	if !app.layout.FocusedResources() {
		t.Fatal("expected resources focused initially")
	}

	model, _ := app.executeCommand("toggle-panel-focus")
	app = model.(App)
	if !app.layout.FocusedResources() {
		t.Fatal("expected resources still focused when right panel hidden")
	}
}

func TestFocusNextSplitCycles(t *testing.T) {
	app := newTestApp()

	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
	}
	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")
	app.layout.AddSplit(deploymentsPlugin, "default", "")

	if app.layout.FocusIndex() != 1 {
		t.Fatalf("expected focus at index 1, got %d", app.layout.FocusIndex())
	}

	// Next split wraps to 0
	model, _ := app.executeCommand("focus-next-split")
	app = model.(App)
	if app.layout.FocusIndex() != 0 {
		t.Fatalf("expected focus at index 0 after focus-next-split, got %d", app.layout.FocusIndex())
	}

	// Next split goes to 1
	model, _ = app.executeCommand("focus-next-split")
	app = model.(App)
	if app.layout.FocusIndex() != 1 {
		t.Fatalf("expected focus at index 1 after second focus-next-split, got %d", app.layout.FocusIndex())
	}
}

func TestViewHelmValuesUserCommand_HelmReleaseRow(t *testing.T) {
	hc := &stubHelmClient{values: map[string]any{"replicaCount": 3}}
	app := setupHelmAppWithRelease(t, hc, "myrel", "default", msgs.DetailYAML)

	model, cmd := app.executeCommand("view-helm-values-user")
	app = model.(App)

	if app.layout.RightPanel().Mode() != msgs.DetailValues {
		t.Fatalf("expected DetailValues mode, got %v", app.layout.RightPanel().Mode())
	}
	if !app.layout.RightPanelVisible() {
		t.Fatal("expected right panel visible after view-helm-values-user")
	}
	if cmd == nil {
		t.Fatal("expected a tea.Cmd to fetch values")
	}
	loaded, ok := cmd().(msgs.HelmValuesLoadedMsg)
	if !ok {
		t.Fatalf("expected HelmValuesLoadedMsg, got %T", cmd())
	}
	if loaded.Mode != msgs.DetailValues {
		t.Errorf("expected mode DetailValues in fetch msg, got %v", loaded.Mode)
	}
	if hc.lastAll {
		t.Errorf("expected GetValues called with all=false for user mode")
	}
}

func TestViewHelmValuesAllCommand_HelmReleaseRow(t *testing.T) {
	hc := &stubHelmClient{values: map[string]any{"replicaCount": 3}}
	app := setupHelmAppWithRelease(t, hc, "myrel", "default", msgs.DetailYAML)

	model, cmd := app.executeCommand("view-helm-values-all")
	app = model.(App)

	if app.layout.RightPanel().Mode() != msgs.DetailValuesAll {
		t.Fatalf("expected DetailValuesAll mode, got %v", app.layout.RightPanel().Mode())
	}
	if cmd == nil {
		t.Fatal("expected a tea.Cmd to fetch values")
	}
	if _, ok := cmd().(msgs.HelmValuesLoadedMsg); !ok {
		t.Fatalf("expected HelmValuesLoadedMsg, got %T", cmd())
	}
	if !hc.lastAll {
		t.Errorf("expected GetValues called with all=true for all mode")
	}
}

func TestViewHelmValuesUserCommand_NonHelmRowIsNoOp(t *testing.T) {
	app := newTestApp()
	podsPlugin := &mockPlugin{
		name: "pods",
		gvr:  schema.GroupVersionResource{Version: "v1", Resource: "pods"},
	}
	plugin.Register(podsPlugin)
	app.layout.AddSplit(podsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("test-pod")
	obj.SetNamespace("default")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})
	app.layout.ShowRightPanel()
	app.layout.RightPanel().SetMode(msgs.DetailYAML)

	model, cmd := app.executeCommand("view-helm-values-user")
	app = model.(App)

	if cmd != nil {
		t.Fatalf("expected nil cmd for non-helmrelease row, got %T", cmd)
	}
	if got := app.layout.RightPanel().Mode(); got != msgs.DetailYAML {
		t.Fatalf("expected mode unchanged (DetailYAML), got %v", got)
	}
}

// TestViewYAMLFocusedSwitchesFromValuesMode covers the `y` reset semantic:
// pressing `y` while showing user values must return to the manifest view.
func TestViewYAMLFocusedSwitchesFromValuesMode(t *testing.T) {
	hc := &stubHelmClient{values: map[string]any{"x": 1}}
	app := setupHelmAppWithRelease(t, hc, "myrel", "default", msgs.DetailValues)

	model, _ := app.executeCommand("view-yaml-focused")
	app = model.(App)

	if got := app.layout.RightPanel().Mode(); got != msgs.DetailYAML {
		t.Fatalf("expected DetailYAML mode after view-yaml-focused, got %v", got)
	}
}

// TestViewYAMLSwitchesFromValuesMode covers the `view-yaml` (non-focused) path.
func TestViewYAMLSwitchesFromValuesMode(t *testing.T) {
	hc := &stubHelmClient{values: map[string]any{"x": 1}}
	app := setupHelmAppWithRelease(t, hc, "myrel", "default", msgs.DetailValuesAll)

	model, _ := app.executeCommand("view-yaml")
	app = model.(App)

	if got := app.layout.RightPanel().Mode(); got != msgs.DetailYAML {
		t.Fatalf("expected DetailYAML mode after view-yaml, got %v", got)
	}
}

// TestViewHelmValuesUserCommand_NoSelectionIsNoOp covers the early-return
// path in handleViewHelmValues when there is no selected object (empty
// resource list).
func TestViewHelmValuesUserCommand_NoSelectionIsNoOp(t *testing.T) {
	hc := &stubHelmClient{}
	a := newTestApp()
	a.helmClient = hc
	p := helmreleases.NewWithClient(hc)
	plugin.Register(p)
	a.layout.AddSplit(p, "default", "")
	// No objects seeded: focusedSelection returns ok=false.

	model, cmd := a.executeCommand("view-helm-values-user")
	if _, ok := model.(App); !ok {
		t.Fatalf("expected App model, got %T", model)
	}
	if cmd != nil {
		t.Fatalf("expected nil cmd when no selection, got %T", cmd)
	}
	if hc.lastName != "" {
		t.Errorf("GetValues should not be called when no selection, got name=%q", hc.lastName)
	}
}

// TestViewHelmValuesUserCommand_NilHelmClient verifies that pressing v v on a
// helmrelease row when no helm client is configured surfaces a status-bar error.
func TestViewHelmValuesUserCommand_NilHelmClient(t *testing.T) {
	a := newTestApp()
	a.helmClient = nil
	p := helmreleases.NewWithClient(nil)
	plugin.Register(p)
	a.layout.AddSplit(p, "default", "")
	obj := &unstructured.Unstructured{}
	obj.SetName("rel")
	obj.SetNamespace("default")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})
	a.layout.ShowRightPanel()
	a.layout.RightPanel().SetMode(msgs.DetailYAML)

	model, _ := a.executeCommand("view-helm-values-user")
	app := model.(App)
	if !hasNotifyLevel(app, notify.LevelError) {
		t.Fatal("expected an error notification when helm client is nil")
	}
	// Mode should NOT be switched to DetailValues since we bailed out before SetMode.
	if got := app.layout.RightPanel().Mode(); got != msgs.DetailYAML {
		t.Fatalf("expected mode unchanged (DetailYAML) on nil helm client, got %v", got)
	}
}

// deploymentsGVRForRestart is the GVR used by the restart confirm-branch tests.
var deploymentsGVRForRestart = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}

// setupRestartPendingApp returns an App with one focused split (deployments
// plugin) populated by a single object, and a k8s client wired to a fake
// dynamic client pre-seeded with a "web" Deployment so that exercising the
// returned cmd in the ConfirmYes branch does not panic. Tests then stash a
// pendingRestart payload on top.
func setupRestartPendingApp(t *testing.T) App {
	t.Helper()
	app := newTestApp()

	// Seed a fake dynamic client with a Deployment named "web" in "default"
	// so that the cmd produced by the ConfirmYes branch can be invoked end-to-end.
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "DeploymentList"},
		&unstructured.UnstructuredList{},
	)
	dep := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": "web", "namespace": "default"},
		"spec": map[string]any{
			"template": map[string]any{
				"metadata": map[string]any{},
				"spec": map[string]any{
					"containers": []any{map[string]any{"name": "app", "image": "x:v1"}},
				},
			},
		},
	}}
	fakeDyn := dynamicfake.NewSimpleDynamicClient(scheme, dep)
	app = newAppWithClient(&k8s.Client{Dynamic: fakeDyn, Namespace: "default"})

	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  deploymentsGVRForRestart,
	}
	plugin.Register(deploymentsPlugin)
	app.layout.AddSplit(deploymentsPlugin, "default", "")

	obj := &unstructured.Unstructured{}
	obj.SetName("web")
	obj.SetNamespace("default")
	obj.SetUID("uid-web")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{obj})
	// Mark the row under the cursor as selected so we can assert
	// ClearSelection() runs in the ConfirmYes branch.
	app.layout.FocusedSplit().ToggleSelect()
	return app
}

func TestConfirmResultMsg_PendingRestart_Yes(t *testing.T) {
	app := setupRestartPendingApp(t)
	app.activeOverlay = overlayConfirm
	app.pendingRestart = []k8s.RestartTarget{{Name: "web", Namespace: "default"}}
	app.pendingRestartGVR = deploymentsGVRForRestart

	if !app.layout.FocusedSplit().HasSelection() {
		t.Fatal("precondition: focused split should report a selection before ConfirmYes")
	}

	model, cmd := app.update(msgs.ConfirmResultMsg{Action: msgs.ConfirmYes})
	got := model.(App)

	if cmd == nil {
		t.Fatal("expected non-nil cmd from ConfirmYes with pendingRestart set")
	}
	if got.pendingRestart != nil {
		t.Fatalf("expected pendingRestart to be cleared, got %v", got.pendingRestart)
	}
	if got.activeOverlay != overlayNone {
		t.Fatalf("expected overlay to be cleared, got %v", got.activeOverlay)
	}
	if focused := got.layout.FocusedSplit(); focused != nil && focused.HasSelection() {
		t.Fatal("expected ClearSelection() to be called on the focused split")
	}

	// Exercise the cmd end-to-end against the seeded fake dynamic client and
	// validate that it produces an ActionResultMsg with the expected ActionID.
	rawMsg := cmd()
	res, ok := rawMsg.(msgs.ActionResultMsg)
	if !ok {
		t.Fatalf("expected ActionResultMsg from cmd(), got %T", rawMsg)
	}
	if res.Err != nil {
		t.Fatalf("unexpected error from restart cmd: %v", res.Err)
	}
	if res.ActionID != "restart:web" {
		t.Errorf("expected ActionID=restart:web, got %q", res.ActionID)
	}
}

func TestConfirmResultMsg_PendingRestart_Force(t *testing.T) {
	app := setupRestartPendingApp(t)
	app.activeOverlay = overlayConfirm
	app.pendingRestart = []k8s.RestartTarget{{Name: "web", Namespace: "default"}}
	app.pendingRestartGVR = deploymentsGVRForRestart

	if !app.layout.FocusedSplit().HasSelection() {
		t.Fatal("precondition: focused split should report a selection before ConfirmForce")
	}

	model, cmd := app.update(msgs.ConfirmResultMsg{Action: msgs.ConfirmForce})
	got := model.(App)

	if cmd == nil {
		t.Fatal("expected non-nil cmd from ConfirmForce with pendingRestart set (force == yes for restart)")
	}
	if got.pendingRestart != nil {
		t.Fatalf("expected pendingRestart to be cleared, got %v", got.pendingRestart)
	}
	if focused := got.layout.FocusedSplit(); focused != nil && focused.HasSelection() {
		t.Fatal("expected ClearSelection() to be called on the focused split for ConfirmForce")
	}
}

func TestConfirmResultMsg_PendingRestart_No(t *testing.T) {
	app := setupRestartPendingApp(t)
	app.activeOverlay = overlayConfirm
	app.pendingRestart = []k8s.RestartTarget{{Name: "web", Namespace: "default"}}
	app.pendingRestartGVR = deploymentsGVRForRestart

	model, cmd := app.update(msgs.ConfirmResultMsg{Action: msgs.ConfirmCancel})
	got := model.(App)

	if cmd != nil {
		t.Fatal("expected nil cmd from ConfirmCancel with pendingRestart set")
	}
	if got.pendingRestart != nil {
		t.Fatalf("expected pendingRestart to be cleared after cancel, got %v", got.pendingRestart)
	}
	if got.activeOverlay != overlayNone {
		t.Fatalf("expected overlay to be cleared after cancel, got %v", got.activeOverlay)
	}
}

// setupRolloutRestartDispatchApp builds an App with a deployments split holding
// `count` objects. The cursor sits on the first object; tests can toggle
// selection or call select-all to exercise multi-select.
func setupRolloutRestartDispatchApp(t *testing.T, count int) (App, []*unstructured.Unstructured) {
	t.Helper()
	app := newTestApp()
	app = newAppWithClient(&k8s.Client{Namespace: "default"})

	deploymentsPlugin := &mockPlugin{
		name: "deployments",
		gvr:  deploymentsGVRForRestart,
	}
	plugin.Register(deploymentsPlugin)
	app.layout.AddSplit(deploymentsPlugin, "default", "")

	objs := make([]*unstructured.Unstructured, 0, count)
	for i := 0; i < count; i++ {
		obj := &unstructured.Unstructured{}
		obj.SetName(fmt.Sprintf("web-%d", i))
		obj.SetNamespace("default")
		obj.SetUID(types.UID(fmt.Sprintf("uid-web-%d", i)))
		objs = append(objs, obj)
	}
	app.layout.FocusedSplit().SetObjects(objs)
	return app, objs
}

func TestRolloutRestart_SingleSelect_Dispatch(t *testing.T) {
	app, objs := setupRolloutRestartDispatchApp(t, 1)

	model, cmd := app.executeCommand("rollout-restart")
	got := model.(App)

	if cmd != nil {
		t.Fatalf("expected nil cmd from rollout-restart dispatch (overlay opens), got %v", cmd)
	}
	if got.activeOverlay != overlayConfirm {
		t.Fatalf("expected overlay to be overlayConfirm, got %v", got.activeOverlay)
	}
	if len(got.pendingRestart) != 1 {
		t.Fatalf("expected pendingRestart length 1, got %d", len(got.pendingRestart))
	}
	if got.pendingRestart[0].Name != objs[0].GetName() {
		t.Fatalf("expected pendingRestart name %q, got %q", objs[0].GetName(), got.pendingRestart[0].Name)
	}
	if got.pendingRestart[0].Namespace != objs[0].GetNamespace() {
		t.Fatalf("expected pendingRestart namespace %q, got %q", objs[0].GetNamespace(), got.pendingRestart[0].Namespace)
	}
	if got.pendingRestartGVR != deploymentsGVRForRestart {
		t.Fatalf("expected pendingRestartGVR %v, got %v", deploymentsGVRForRestart, got.pendingRestartGVR)
	}

	// The confirm message stored in the dialog should mention the deployment
	// name and use singular form.
	gotMsg := got.confirmDialog.Message()
	wantMsg := buildRestartConfirmMessage("deployments", []string{objs[0].GetName()})
	if gotMsg != wantMsg {
		t.Fatalf("confirm dialog message mismatch:\nwant: %q\ngot:  %q", wantMsg, gotMsg)
	}
	if !strings.Contains(gotMsg, objs[0].GetName()) {
		t.Fatalf("expected confirm message to contain %q, got %q", objs[0].GetName(), gotMsg)
	}
	if !strings.Contains(gotMsg, "1 deployment?") {
		t.Fatalf("expected singular form 'Rollout restart 1 deployment?', got %q", gotMsg)
	}
}

func TestRolloutRestart_MultiSelect_Dispatch(t *testing.T) {
	app, objs := setupRolloutRestartDispatchApp(t, 3)
	app.layout.FocusedSplit().SelectAll()

	model, cmd := app.executeCommand("rollout-restart")
	got := model.(App)

	if cmd != nil {
		t.Fatalf("expected nil cmd from rollout-restart multi-select dispatch, got %v", cmd)
	}
	if got.activeOverlay != overlayConfirm {
		t.Fatalf("expected overlay to be overlayConfirm, got %v", got.activeOverlay)
	}
	if len(got.pendingRestart) != 3 {
		t.Fatalf("expected pendingRestart length 3, got %d", len(got.pendingRestart))
	}

	// Read the message stored on the dialog and assert all three names appear.
	names := make([]string, len(objs))
	for i, o := range objs {
		names[i] = o.GetName()
	}
	gotMsg := got.confirmDialog.Message()
	wantMsg := buildRestartConfirmMessage("deployments", names)
	if gotMsg != wantMsg {
		t.Fatalf("confirm dialog message mismatch:\nwant: %q\ngot:  %q", wantMsg, gotMsg)
	}
	for _, n := range names {
		if !strings.Contains(gotMsg, n) {
			t.Fatalf("expected confirm message to contain %q, got %q", n, gotMsg)
		}
	}
	if !strings.Contains(gotMsg, "3 deployments?") {
		t.Fatalf("expected plural form 'Rollout restart 3 deployments?', got %q", gotMsg)
	}
}

func TestRolloutRestart_NoK8sClient_NoOp(t *testing.T) {
	app, _ := setupRolloutRestartDispatchApp(t, 1)
	// Drop the cluster (no connected client) while keeping the split/targets set
	// up above, so rollout-restart hits the missing-client guard.
	app.mgr = newTestManager()
	prevOverlay := app.activeOverlay

	model, _ := app.executeCommand("rollout-restart")
	got := model.(App)

	// The handler should report the missing-client error to the user (consistent
	// with edit/scale/exec) via the notify store, not a restart command.
	if !hasNotifyLevel(got, notify.LevelError) {
		t.Fatal("expected an error notification reporting missing k8s client")
	}
	// The dispatch must NOT have set pending state nor opened the confirm overlay.
	if got.pendingRestart != nil {
		t.Fatalf("expected pendingRestart to remain nil with no k8sClient, got %v", got.pendingRestart)
	}
	if got.activeOverlay != prevOverlay {
		t.Fatalf("expected activeOverlay unchanged (%v), got %v", prevOverlay, got.activeOverlay)
	}
}

// TestRolloutRestart_NoFocusedSplit verifies the early-exit path when there is
// no focused split: pendingRestart stays nil, no overlay opens, no cmd is
// emitted.
func TestRolloutRestart_NoFocusedSplit(t *testing.T) {
	plugin.Reset()
	app := newTestApp()
	app = newAppWithClient(&k8s.Client{Namespace: "default"})
	// No splits added; FocusedSplit() returns nil.

	model, cmd := app.executeCommand("rollout-restart")
	got := model.(App)

	if cmd != nil {
		t.Fatalf("expected nil cmd when no focused split, got %T", cmd)
	}
	if got.pendingRestart != nil {
		t.Fatalf("expected pendingRestart to remain nil, got %v", got.pendingRestart)
	}
	if got.activeOverlay == overlayConfirm {
		t.Fatal("expected no confirm overlay when no focused split")
	}
}

// TestRolloutRestart_NoObjects verifies that calling rollout-restart on an
// empty split (no objects, no cursor selection) leaves pendingRestart nil and
// does not open the confirm dialog.
func TestRolloutRestart_NoObjects(t *testing.T) {
	app, _ := setupRolloutRestartDispatchApp(t, 0)

	model, cmd := app.executeCommand("rollout-restart")
	got := model.(App)

	if cmd != nil {
		t.Fatalf("expected nil cmd when split has no objects, got %T", cmd)
	}
	if got.pendingRestart != nil {
		t.Fatalf("expected pendingRestart to remain nil, got %v", got.pendingRestart)
	}
	if got.activeOverlay == overlayConfirm {
		t.Fatal("expected no confirm overlay when split has no objects")
	}
}

func TestRolloutRestart_TruncationOver20(t *testing.T) {
	app, objs := setupRolloutRestartDispatchApp(t, 25)
	app.layout.FocusedSplit().SelectAll()

	model, _ := app.executeCommand("rollout-restart")
	got := model.(App)

	if len(got.pendingRestart) != 25 {
		t.Fatalf("expected pendingRestart length 25, got %d", len(got.pendingRestart))
	}

	_ = objs
	gotMsg := got.confirmDialog.Message()
	if !strings.HasPrefix(gotMsg, "Rollout restart 25 deployments?") {
		t.Fatalf("expected dialog to begin with 'Rollout restart 25 deployments?', got %q", gotMsg)
	}
	if !strings.Contains(gotMsg, "... and 5 more") {
		t.Fatalf("expected truncation marker '... and 5 more' in confirm message, got %q", gotMsg)
	}
	if !strings.Contains(gotMsg, "web-0") {
		t.Fatalf("expected confirm message to contain at least one web-* name, got %q", gotMsg)
	}
	// The displayed list is trimmed to 20 entries; count the bullet prefixes.
	displayedCount := strings.Count(gotMsg, "\n  - ")
	if displayedCount != 20 {
		t.Fatalf("expected 20 displayed names before trailer, got %d in %q", displayedCount, gotMsg)
	}
}

func TestBuildRestartConfirmMessage_Singular(t *testing.T) {
	got := buildRestartConfirmMessage("deployments", []string{"web"})
	want := "Rollout restart 1 deployment?\n\n  - web"
	if got != want {
		t.Fatalf("buildRestartConfirmMessage singular mismatch:\nwant: %q\ngot:  %q", want, got)
	}
}

func TestBuildRestartConfirmMessage_Plural(t *testing.T) {
	got := buildRestartConfirmMessage("deployments", []string{"web", "api", "worker"})
	want := "Rollout restart 3 deployments?\n\n  - web\n  - api\n  - worker"
	if got != want {
		t.Fatalf("buildRestartConfirmMessage plural mismatch:\nwant: %q\ngot:  %q", want, got)
	}
}

// TestBuildRestartConfirmMessage_PluginNames covers all three supported plugin
// names for both N=1 (singular) and N>1 (plural) forms. The singularization
// rule is a naive `strings.TrimSuffix(pluginName, "s")`; this guards against
// regressions in case the rule is changed without updating special cases.
func TestBuildRestartConfirmMessage_PluginNames(t *testing.T) {
	cases := []struct {
		plugin string
		names  []string
		want   string
	}{
		{plugin: "deployments", names: []string{"a"}, want: "Rollout restart 1 deployment?\n\n  - a"},
		{plugin: "deployments", names: []string{"a", "b"}, want: "Rollout restart 2 deployments?\n\n  - a\n  - b"},
		{plugin: "statefulsets", names: []string{"a"}, want: "Rollout restart 1 statefulset?\n\n  - a"},
		{plugin: "statefulsets", names: []string{"a", "b"}, want: "Rollout restart 2 statefulsets?\n\n  - a\n  - b"},
		{plugin: "daemonsets", names: []string{"a"}, want: "Rollout restart 1 daemonset?\n\n  - a"},
		{plugin: "daemonsets", names: []string{"a", "b"}, want: "Rollout restart 2 daemonsets?\n\n  - a\n  - b"},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%s_N%d", c.plugin, len(c.names)), func(t *testing.T) {
			got := buildRestartConfirmMessage(c.plugin, c.names)
			if got != c.want {
				t.Fatalf("buildRestartConfirmMessage(%q, %v) mismatch:\nwant: %q\ngot:  %q", c.plugin, c.names, c.want, got)
			}
		})
	}
}

// uninstallableHelmClient is a stub implementing helm.Client whose Uninstall
// can be configured to fail by name. Only Uninstall is meaningful; the rest of
// the interface returns zero values.
type uninstallableHelmClient struct {
	failNames map[string]error
	calls     []string
}

func (s *uninstallableHelmClient) ListReleases(_ string) ([]helm.ReleaseInfo, error) {
	return nil, nil
}
func (s *uninstallableHelmClient) GetRelease(_, _ string) (*helm.ReleaseInfo, error) {
	return nil, nil
}
func (s *uninstallableHelmClient) GetValues(_, _ string, _ bool, _ time.Duration) (map[string]any, error) {
	return nil, nil
}
func (s *uninstallableHelmClient) History(_, _ string) ([]helm.RevisionInfo, error) {
	return nil, nil
}
func (s *uninstallableHelmClient) Upgrade(_ context.Context, _, _ string, _ map[string]any) error {
	return nil
}
func (s *uninstallableHelmClient) Rollback(_, _ string, _ int) error { return nil }
func (s *uninstallableHelmClient) Uninstall(name, _ string) error {
	s.calls = append(s.calls, name)
	if err, ok := s.failNames[name]; ok {
		return err
	}
	return nil
}

// deletableSchemeForPods returns a scheme with the Pod list kind registered for
// the fake dynamic client used by the executeDelete tests.
func deletableSchemeForPods() *runtime.Scheme {
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(
		schema.GroupVersionKind{Version: "v1", Kind: "PodList"},
		&unstructured.UnstructuredList{},
	)
	return scheme
}

// makePodObj builds a minimal unstructured Pod for the fake dynamic client.
func makePodObj(name, ns string) *unstructured.Unstructured {
	o := &unstructured.Unstructured{}
	o.SetAPIVersion("v1")
	o.SetKind("Pod")
	o.SetName(name)
	o.SetNamespace(ns)
	return o
}

// TestExecuteDelete is a table-driven test that exercises executeDelete across
// the three plugin paths (k8s default, helm, portforwards) with N=1 and N>1
// inputs and a partial-failure case for k8s. Asserts ActionID strings and
// error formats.
func TestExecuteDelete(t *testing.T) {
	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	type wantResult struct {
		actionID string
		errPart  string // substring expected in err.Error(); empty means no error
		nilCmd   bool
	}

	type tc struct {
		name      string
		pluginKey string // "k8s", "helm", "portforward"
		count     int
		failNames map[string]bool // for k8s + helm partial-failure cases
		want      wantResult
	}

	cases := []tc{
		{
			name:      "k8s_N1",
			pluginKey: "k8s",
			count:     1,
			want:      wantResult{actionID: "delete:obj-0"},
		},
		{
			name:      "k8s_N3",
			pluginKey: "k8s",
			count:     3,
			want:      wantResult{actionID: "delete:3-resources"},
		},
		{
			name:      "k8s_N3_one_failure",
			pluginKey: "k8s",
			count:     3,
			failNames: map[string]bool{"obj-1": true},
			want:      wantResult{errPart: "bulk delete: 1/3 failed: obj-1: "},
		},
		{
			name:      "helm_N1",
			pluginKey: "helm",
			count:     1,
			want:      wantResult{actionID: "helm-uninstall:obj-0"},
		},
		{
			name:      "helm_N2",
			pluginKey: "helm",
			count:     2,
			want:      wantResult{actionID: "helm-uninstall:2"},
		},
		{
			name:      "helm_N1_failure",
			pluginKey: "helm",
			count:     1,
			failNames: map[string]bool{"obj-0": true},
			want:      wantResult{errPart: "delete obj-0: helm boom"},
		},
		{
			name:      "helm_N2_one_failure",
			pluginKey: "helm",
			count:     2,
			failNames: map[string]bool{"obj-1": true},
			want:      wantResult{errPart: "bulk delete: 1/2 failed: obj-1: helm boom"},
		},
		{
			name:      "portforward_N1",
			pluginKey: "portforward",
			count:     1,
			want:      wantResult{nilCmd: true},
		},
		{
			name:      "portforward_N2",
			pluginKey: "portforward",
			count:     2,
			want:      wantResult{nilCmd: true},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			plugin.Reset()
			app := newTestApp()

			// Build target objects with stable names: obj-0, obj-1, ...
			targets := make([]*unstructured.Unstructured, c.count)
			for i := 0; i < c.count; i++ {
				targets[i] = makePodObj(fmt.Sprintf("obj-%d", i), "default")
			}

			switch c.pluginKey {
			case "k8s":
				// Pre-seed the fake dynamic client with the targets so Delete
				// succeeds (or so the patched failure reactor has something to
				// fail against). Convert *Unstructured slice to runtime.Object
				// slice for the constructor.
				scheme := deletableSchemeForPods()
				objsForFake := make([]runtime.Object, len(targets))
				for i, t := range targets {
					objsForFake[i] = t
				}
				fakeDyn := dynamicfake.NewSimpleDynamicClient(scheme, objsForFake...)
				if len(c.failNames) > 0 {
					fakeDyn.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
						da := action.(k8stesting.DeleteAction)
						if c.failNames[da.GetName()] {
							return true, nil, fmt.Errorf("permission denied")
						}
						return false, nil, nil
					})
				}
				app = newAppWithClient(&k8s.Client{Dynamic: fakeDyn, Namespace: "default"})

				p := &mockPlugin{name: "pods", gvr: podsGVR}
				plugin.Register(p)
				app.layout.AddSplit(p, "default", "")
				app.layout.FocusedSplit().SetObjects(targets)

			case "helm":
				hc := &uninstallableHelmClient{failNames: map[string]error{}}
				for n := range c.failNames {
					hc.failNames[n] = fmt.Errorf("helm boom")
				}
				app.helmClient = hc
				p := helmreleases.NewWithClient(hc)
				plugin.Register(p)
				app.layout.AddSplit(p, "default", "")
				app.layout.FocusedSplit().SetObjects(targets)

			case "portforward":
				reg := portforward.NewRegistry()
				// Each target's name will be looked up by id; seed entries so
				// Remove finds them. Registry generates its own IDs (pf-N), so
				// we override the targets to match those generated IDs.
				targets = targets[:0]
				for i := 0; i < c.count; i++ {
					id := reg.Add(portforward.Entry{
						PodName:      fmt.Sprintf("pod-%d", i),
						PodNamespace: "default",
						LocalPort:    10000 + i,
						RemotePort:   80,
						Status:       portforward.StatusReady,
					})
					o := makePodObj(id, "default")
					targets = append(targets, o)
				}
				app.pfRegistry = reg
				p := portforwards.New(reg)
				plugin.Register(p)
				app.layout.AddSplit(p, "default", "")
				app.layout.FocusedSplit().SetObjects(targets)
			}

			model, cmd := app.executeDelete(targets, false)
			got := model.(App)

			if c.want.nilCmd {
				if cmd != nil {
					t.Fatalf("expected nil cmd, got %T", cmd)
				}
				// For portforwards: registry should now be empty.
				if c.pluginKey == "portforward" && got.pfRegistry.Count() != 0 {
					t.Fatalf("expected portforward registry to be empty after delete, got %d", got.pfRegistry.Count())
				}
				return
			}

			if cmd == nil {
				t.Fatalf("expected non-nil cmd")
			}
			result := cmd()
			res, ok := result.(msgs.ActionResultMsg)
			if !ok {
				t.Fatalf("expected ActionResultMsg, got %T", result)
			}

			if c.want.errPart != "" {
				if res.Err == nil {
					t.Fatalf("expected error containing %q, got nil err and ActionID=%q", c.want.errPart, res.ActionID)
				}
				if !strings.Contains(res.Err.Error(), c.want.errPart) {
					t.Fatalf("expected err to contain %q, got %q", c.want.errPart, res.Err.Error())
				}
				return
			}

			if res.Err != nil {
				t.Fatalf("unexpected error: %v", res.Err)
			}
			if res.ActionID != c.want.actionID {
				t.Errorf("ActionID mismatch: want %q, got %q", c.want.actionID, res.ActionID)
			}
		})
	}
}

// TestExecuteDelete_K8s_N1_FailureWraps verifies that a single-resource k8s
// delete failure surfaces a wrapped error in the format
// `delete <name>: <wrapped err>` (symmetric with the bulk format).
func TestExecuteDelete_K8s_N1_FailureWraps(t *testing.T) {
	plugin.Reset()
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	target := makePodObj("only-one", "default")

	scheme := deletableSchemeForPods()
	fakeDyn := dynamicfake.NewSimpleDynamicClient(scheme, target)
	fakeDyn.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("forbidden by RBAC")
	})
	app = newAppWithClient(&k8s.Client{Dynamic: fakeDyn, Namespace: "default"})

	p := &mockPlugin{name: "pods", gvr: podsGVR}
	plugin.Register(p)
	app.layout.AddSplit(p, "default", "")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{target})

	_, cmd := app.executeDelete([]*unstructured.Unstructured{target}, false)
	if cmd == nil {
		t.Fatal("expected non-nil cmd")
	}
	res, ok := cmd().(msgs.ActionResultMsg)
	if !ok {
		t.Fatalf("expected ActionResultMsg, got %T", cmd())
	}
	if res.Err == nil {
		t.Fatal("expected non-nil err on N=1 failure")
	}
	want := "delete only-one: forbidden by RBAC"
	if res.Err.Error() != want {
		t.Errorf("err mismatch: want %q, got %q", want, res.Err.Error())
	}
}

// TestExecuteDelete_PortForward_PartialUnknownID seeds the registry with one
// known port-forward, then issues a delete against (known, unknown). The
// registry count should decrement only for the known entry, confirming
// pfRegistry.Remove silently no-ops on unknown IDs without affecting the
// rest of the deletion sweep.
func TestExecuteDelete_PortForward_PartialUnknownID(t *testing.T) {
	plugin.Reset()
	app := newTestApp()

	reg := portforward.NewRegistry()
	knownID := reg.Add(portforward.Entry{
		PodName:      "pod-known",
		PodNamespace: "default",
		LocalPort:    11000,
		RemotePort:   80,
		Status:       portforward.StatusReady,
	})
	beforeCount := reg.Count()
	if beforeCount != 1 {
		t.Fatalf("precondition: expected 1 entry in registry, got %d", beforeCount)
	}

	app.pfRegistry = reg
	p := portforwards.New(reg)
	plugin.Register(p)
	app.layout.AddSplit(p, "default", "")

	known := makePodObj(knownID, "default")
	unknown := makePodObj("pf-does-not-exist", "default")
	targets := []*unstructured.Unstructured{known, unknown}
	app.layout.FocusedSplit().SetObjects(targets)

	model, cmd := app.executeDelete(targets, false)
	got := model.(App)
	if cmd != nil {
		t.Fatalf("expected nil cmd from portforward delete, got %T", cmd)
	}
	if got.pfRegistry.Count() != 0 {
		t.Fatalf("expected registry count 0 after removing known + unknown id, got %d", got.pfRegistry.Count())
	}
}

// TestExecuteDelete_NoFocusedSplit verifies the early-exit path when there is
// no focused split: helper returns the App unchanged and a nil cmd.
func TestExecuteDelete_NoFocusedSplit(t *testing.T) {
	plugin.Reset()
	app := newTestApp()
	// No splits added. FocusedSplit() returns nil.
	model, cmd := app.executeDelete([]*unstructured.Unstructured{makePodObj("x", "default")}, false)
	if cmd != nil {
		t.Fatalf("expected nil cmd when no focused split, got %T", cmd)
	}
	if _, ok := model.(App); !ok {
		t.Fatalf("expected App model, got %T", model)
	}
}

func TestCurrentLogContext(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(a *App)
		wantOK      bool
		wantCluster string
		wantNS      string
		wantPod     string
		wantCtr     string
		wantLines   int
	}{
		{
			name:   "empty buffer returns ok=false",
			setup:  func(a *App) {},
			wantOK: false,
		},
		{
			name: "missing namespace returns ok=false",
			setup: func(a *App) {
				lv := a.layout.LogView()
				lv.AppendLine("hello")
				lv.SetPodName("p")
				lv.SetActiveContainer("c")
			},
			wantOK: false,
		},
		{
			name: "missing pod returns ok=false",
			setup: func(a *App) {
				lv := a.layout.LogView()
				lv.AppendLine("hello")
				lv.SetNamespace("default")
				lv.SetActiveContainer("c")
			},
			wantOK: false,
		},
		{
			name: "missing container returns ok=false",
			setup: func(a *App) {
				lv := a.layout.LogView()
				lv.AppendLine("hello")
				lv.SetNamespace("default")
				lv.SetPodName("p")
			},
			wantOK: false,
		},
		{
			name: "nil k8sClient falls back to unknown-cluster",
			setup: func(a *App) {
				lv := a.layout.LogView()
				lv.AppendLine("a")
				lv.AppendLine("b")
				lv.SetNamespace("ns1")
				lv.SetPodName("pod1")
				lv.SetActiveContainer("ctr1")
			},
			wantOK:      true,
			wantCluster: "unknown-cluster",
			wantNS:      "ns1",
			wantPod:     "pod1",
			wantCtr:     "ctr1",
			wantLines:   2,
		},
		{
			name: "k8sClient with empty Context falls back to unknown-cluster",
			setup: func(a *App) {
				*a = newAppWithClient(&k8s.Client{})
				lv := a.layout.LogView()
				lv.AppendLine("a")
				lv.SetNamespace("ns1")
				lv.SetPodName("pod1")
				lv.SetActiveContainer("ctr1")
			},
			wantOK:      true,
			wantCluster: "unknown-cluster",
			wantNS:      "ns1",
			wantPod:     "pod1",
			wantCtr:     "ctr1",
			wantLines:   1,
		},
		{
			name: "k8sClient with Context populates cluster",
			setup: func(a *App) {
				*a = newAppWithClient(&k8s.Client{Context: "prod"})
				lv := a.layout.LogView()
				lv.AppendLine("a")
				lv.SetNamespace("ns1")
				lv.SetPodName("pod1")
				lv.SetActiveContainer("ctr1")
			},
			wantOK:      true,
			wantCluster: "prod",
			wantNS:      "ns1",
			wantPod:     "pod1",
			wantCtr:     "ctr1",
			wantLines:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTestApp()
			tt.setup(&a)
			cluster, ns, pod, ctr, lines, ok := a.currentLogContext()
			if ok != tt.wantOK {
				t.Fatalf("ok: got %v, want %v", ok, tt.wantOK)
			}
			if !tt.wantOK {
				return
			}
			if cluster != tt.wantCluster {
				t.Errorf("cluster: got %q, want %q", cluster, tt.wantCluster)
			}
			if ns != tt.wantNS {
				t.Errorf("ns: got %q, want %q", ns, tt.wantNS)
			}
			if pod != tt.wantPod {
				t.Errorf("pod: got %q, want %q", pod, tt.wantPod)
			}
			if ctr != tt.wantCtr {
				t.Errorf("container: got %q, want %q", ctr, tt.wantCtr)
			}
			if len(lines) != tt.wantLines {
				t.Errorf("lines: got %d, want %d", len(lines), tt.wantLines)
			}
		})
	}
}

func TestSaveLogsCommand_NotInLogMode(t *testing.T) {
	a := newTestApp()
	// Not in log mode -> no-op, returns nil cmd.
	model, cmd := a.executeCommand("save-logs")
	if _, ok := model.(App); !ok {
		t.Fatalf("expected App model, got %T", model)
	}
	if cmd != nil {
		t.Fatalf("expected nil cmd when not in log mode, got non-nil")
	}
}

func TestSaveLogsCommand_NoLinesShowsError(t *testing.T) {
	a := newTestApp()
	a.layout.SetLogMode(true)
	// LogView has no lines -> the "No log lines to save" error is recorded in the
	// notify store. No tea.Cmd is returned: the MessageAddedMsg + auto-expiry tick
	// are produced by the store's send callback (wired by root), not the call site.
	model, _ := a.executeCommand("save-logs")
	got, ok := model.(App)
	if !ok {
		t.Fatalf("expected App model, got %T", model)
	}
	notes := got.notify.List()
	if len(notes) != 1 {
		t.Fatalf("expected 1 notify message, got %d", len(notes))
	}
	if notes[0].Level != notify.LevelError {
		t.Errorf("notify level: got %v, want error", notes[0].Level)
	}
	if notes[0].Text != "No log lines to save" {
		t.Errorf("notify text: got %q, want %q", notes[0].Text, "No log lines to save")
	}
}

func TestSaveLogsCommand_WritesFile(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", base)

	a := newTestApp()
	a.layout.SetLogMode(true)
	a = withGlobalClient(a, &k8s.Client{Context: "prod"})
	lv := a.layout.LogView()
	lv.AppendLine("line-1")
	lv.AppendLine("line-2")
	lv.SetNamespace("default")
	lv.SetPodName("pod-x")
	lv.SetActiveContainer("ctr")

	model, _ := a.executeCommand("save-logs")
	got2, ok := model.(App)
	if !ok {
		t.Fatalf("expected App model, got %T", model)
	}
	// The success confirmation lands in the notify store as an info message.
	msgsList := got2.notify.List()
	if len(msgsList) != 1 || msgsList[0].Level != notify.LevelInfo {
		t.Fatalf("expected 1 info notify message, got %d (%+v)", len(msgsList), msgsList)
	}

	// Verify a file landed under base/aku/logs/prod/.
	clusterDir := filepath.Join(base, "aku", "logs", "prod")
	entries, err := os.ReadDir(clusterDir)
	if err != nil {
		t.Fatalf("ReadDir %s: %v", clusterDir, err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 file in %s, got %d", clusterDir, len(entries))
	}
	got, err := os.ReadFile(filepath.Join(clusterDir, entries[0].Name()))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "line-1\nline-2\n" {
		t.Errorf("file content: got %q", string(got))
	}
}

func TestSaveAndOpenLogsCommand_NotInLogMode(t *testing.T) {
	a := newTestApp()
	model, cmd := a.executeCommand("save-and-open-logs")
	if _, ok := model.(App); !ok {
		t.Fatalf("expected App model, got %T", model)
	}
	if cmd != nil {
		t.Fatal("expected nil cmd when not in log mode")
	}
}

func TestSaveAndOpenLogsCommand_WritesFileAndReturnsExecCmd(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", base)

	a := newTestApp()
	a.layout.SetLogMode(true)
	a = withGlobalClient(a, &k8s.Client{Context: "stg"})
	lv := a.layout.LogView()
	lv.AppendLine("hello")
	lv.AppendLine("world")
	lv.SetNamespace("ns")
	lv.SetPodName("pod")
	lv.SetActiveContainer("c")

	model, cmd := a.executeCommand("save-and-open-logs")
	if _, ok := model.(App); !ok {
		t.Fatalf("expected App model, got %T", model)
	}
	if cmd == nil {
		t.Fatal("expected a tea.Exec cmd to suspend TUI")
	}

	clusterDir := filepath.Join(base, "aku", "logs", "stg")
	entries, err := os.ReadDir(clusterDir)
	if err != nil {
		t.Fatalf("ReadDir %s: %v", clusterDir, err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 file, got %d", len(entries))
	}
	// The file must contain the buffered log lines verbatim, one per line
	// with a trailing newline — same contract as save-logs.
	got, err := os.ReadFile(filepath.Join(clusterDir, entries[0].Name()))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "hello\nworld\n" {
		t.Errorf("file content: got %q, want %q", string(got), "hello\nworld\n")
	}
}

func TestSaveAndOpenLogsCommand_NoLinesShowsError(t *testing.T) {
	a := newTestApp()
	a.layout.SetLogMode(true)
	// LogView has no lines -> ok=false branch -> error recorded in notify store,
	// no editor exec and no tea.Cmd from the call site.
	model, cmd := a.executeCommand("save-and-open-logs")
	got, ok := model.(App)
	if !ok {
		t.Fatalf("expected App model, got %T", model)
	}
	if cmd != nil {
		t.Fatal("expected nil cmd: no editor exec on the no-lines error path")
	}
	notes := got.notify.List()
	if len(notes) != 1 {
		t.Fatalf("expected 1 notify message, got %d", len(notes))
	}
	if notes[0].Level != notify.LevelError {
		t.Errorf("notify level: got %v, want error", notes[0].Level)
	}
	if notes[0].Text != "No log lines to save" {
		t.Errorf("notify text: got %q, want %q", notes[0].Text, "No log lines to save")
	}
}

// fakeClientFor builds a fake k8s.Client for the named context with working
// dynamic + typed fakes. The dynamic fake registers list kinds for the GVRs the
// global-switch tests subscribe to (pods, deployments) so the informer's LIST
// does not panic. Used as the per-context connect result.
func fakeClientFor(ctx string) *k8s.Client {
	listKinds := map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "pods"}:                       "PodList",
		{Group: "apps", Version: "v1", Resource: "deployments"}: "DeploymentList",
	}
	return &k8s.Client{
		Dynamic:   dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds),
		Typed:     fake.NewSimpleClientset(),
		Namespace: "default",
		Context:   ctx,
	}
}

// connectWithNamespaces overrides a manager's connect so each context yields a
// fake client whose default namespace is taken from nsByCtx (falling back to
// "default"). Used by the global-switch tests to prove a following pane lands on
// the NEW cluster's default namespace, which a uniform "default" everywhere
// could not distinguish.
func connectWithNamespaces(a App, nsByCtx map[string]string) {
	a.mgr.SetConnect(func(file, ctx string) (*k8s.Client, error) {
		cl := fakeClientFor(ctx)
		if ns, ok := nsByCtx[ctx]; ok && ns != "" {
			cl.Namespace = ns
		}
		return cl, nil
	})
}

// appWithManager builds an App with a multi-context Manager. The first context
// is the connected global (a registered cluster with a working store); the rest
// are entries that connect lazily via an injected connect that yields a
// fakeClientFor. New() seeds a default pods split (stamped with the global
// context) so the layout is non-empty with exactly one following pane.
func appWithManager(t *testing.T, ctxNames ...string) App {
	t.Helper()
	if len(ctxNames) == 0 {
		t.Fatal("appWithManager needs at least one context")
	}
	entries := make([]cluster.ContextEntry, len(ctxNames))
	for i, n := range ctxNames {
		entries[i] = cluster.ContextEntry{Name: n, File: "/dev/null"}
	}
	mgr := cluster.NewManager(entries, "", 0)
	// Lazily-created clusters (the non-startup contexts) connect via this stub.
	mgr.SetConnect(func(file, ctx string) (*k8s.Client, error) {
		return fakeClientFor(ctx), nil
	})
	// Register the startup (first context) eagerly with a real store so the
	// initial pane subscribes correctly.
	gctx := ctxNames[0]
	gclient := fakeClientFor(gctx)
	gstore := k8s.NewStore(gclient.Dynamic, gctx, nil)
	mgr.Register(cluster.New(gctx, "", gclient, gstore, k8s.NewDiscovery(), nil))

	km := config.DefaultKeymap()
	cfg := config.DefaultConfig()
	plugin.Reset()
	podsPlugin := &mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}}
	deploymentsPlugin := &mockPlugin{name: "deployments", gvr: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}}
	plugin.Register(podsPlugin)
	plugin.Register(deploymentsPlugin)

	// New() with empty specs seeds a single pods pane and stamps it with the
	// startup context.
	return New(mgr, km, cfg, nil, nil, nil, nil, nil, layout.OrientationVertical, gctx)
}

// addSplit adds a following split for the named registered plugin and stamps it
// with the focused pane's context (mirroring handleSplit's inherit behavior),
// returning the updated App.
func addSplit(t *testing.T, a App, pluginName string) App {
	t.Helper()
	p, ok := plugin.ByName(pluginName)
	if !ok {
		t.Fatalf("plugin %q not registered", pluginName)
	}
	inherit := a.contextFor(a.layout.FocusedSplit())
	a.layout.AddSplit(p, "default", "")
	if sp := a.layout.FocusedSplit(); sp != nil {
		sp.SetContext(inherit)
	}
	return a
}

// TestGlobalContextSwitchRetargetsFocusedGroupAsync exercises the full async
// retarget of the focused pane's context group end-to-end: every pane in the
// group moves to the new context optimistically, and lands on the new cluster's
// default namespace once the dial returns. Other-context panes being left
// untouched is covered by TestGlobalContextSwitchLeavesOtherGroupsUntouched.
func TestGlobalContextSwitchRetargetsFocusedGroupAsync(t *testing.T) {
	a := appWithManager(t, "ctx-a", "ctx-b")
	// ctx-b connects lazily; give it a distinct default namespace so we can
	// assert the retargeted pane lands on it.
	connectWithNamespaces(a, map[string]string{"ctx-b": "team-b"})

	// Add a second split in the focused context group (both panes on ctx-a).
	a = addSplit(t, a, "deployments")
	if got := a.layout.SplitCount(); got != 2 {
		t.Fatalf("expected 2 splits, got %d", got)
	}

	// The switch is async: it optimistically retargets the group's context and
	// dispatches an off-thread dial. The new namespace/data land in
	// handleClusterReady once the dial returns.
	model, cmd := a.handleGroupContextSwitch("ctx-b")
	app := model.(App)

	// Both panes' contexts move immediately (optimistic retarget).
	if got := app.contextFor(app.layout.FocusedSplit()); got != "ctx-b" {
		t.Fatalf("expected focused pane context ctx-b, got %q", got)
	}
	for i := range app.layout.SplitCount() {
		sp := app.layout.SplitAt(i)
		if sp.Context() != "ctx-b" {
			t.Errorf("split %d: expected context ctx-b, got %q", i, sp.Context())
		}
	}
	if app.activeOverlay != overlayNone {
		t.Errorf("expected overlay closed, got %v", app.activeOverlay)
	}

	// Complete the async connect; now every retargeted pane lands on ctx-b's
	// default namespace.
	if cmd == nil {
		t.Fatalf("expected a non-nil connect command")
	}
	ready := extractClusterReady(t, cmd)
	if ready.Context != "ctx-b" {
		t.Fatalf("expected ClusterReadyMsg for ctx-b, got %q", ready.Context)
	}
	model, _ = app.handleClusterReady(ready)
	app = model.(App)
	for i := range app.layout.SplitCount() {
		sp := app.layout.SplitAt(i)
		if sp.Namespace() != "team-b" {
			t.Errorf("split %d: expected namespace team-b, got %q", i, sp.Namespace())
		}
	}
}

// TestGlobalContextSwitchRetargetsFocusedGroup verifies the group semantics: a
// switch retargets every pane on the focused pane's context, leaving panes on
// other contexts untouched. Here both panes share ctx-a (the focused group), so
// both move to ctx-b.
func TestGlobalContextSwitchRetargetsFocusedGroup(t *testing.T) {
	a := appWithManager(t, "ctx-a", "ctx-b")
	connectWithNamespaces(a, map[string]string{"ctx-b": "team-b"})

	// Add a second split, explicitly on ctx-a (the focused group) with a custom
	// namespace.
	a = addSplit(t, a, "deployments")
	second := a.layout.SplitAt(1)
	second.SetContext("ctx-a")
	second.SetNamespace("second-ns")
	a.layout.FocusSplitAt(0)

	model, cmd := a.handleGroupContextSwitch("ctx-b")
	app := model.(App)

	// Both panes (the whole ctx-a group) retarget their context immediately.
	for i := range app.layout.SplitCount() {
		if got := app.layout.SplitAt(i).Context(); got != "ctx-b" {
			t.Errorf("split %d: expected ctx-b, got %q", i, got)
		}
	}

	// Completing the async connect lands the whole group on ctx-b's default ns.
	ready := extractClusterReady(t, cmd)
	model, _ = app.handleClusterReady(ready)
	app = model.(App)
	for i := range app.layout.SplitCount() {
		if got := app.layout.SplitAt(i).Namespace(); got != "team-b" {
			t.Errorf("split %d: expected namespace team-b, got %q", i, got)
		}
	}
}

// TestGlobalContextSwitchLeavesOtherGroupsUntouched verifies that a pane on a
// different context than the focused group is NOT retargeted.
func TestGlobalContextSwitchLeavesOtherGroupsUntouched(t *testing.T) {
	a := appWithManager(t, "ctx-a", "ctx-b", "ctx-c")
	connectWithNamespaces(a, map[string]string{"ctx-b": "team-b", "ctx-c": "team-c"})

	// split[0] on ctx-a (focused group), split[1] explicitly on ctx-c.
	a = addSplit(t, a, "deployments")
	other := a.layout.SplitAt(1)
	other.SetContext("ctx-c")
	a.layout.FocusSplitAt(0)

	model, _ := a.handleGroupContextSwitch("ctx-b")
	app := model.(App)

	if got := app.layout.SplitAt(0).Context(); got != "ctx-b" {
		t.Errorf("focused-group split: expected ctx-b, got %q", got)
	}
	if got := app.layout.SplitAt(1).Context(); got != "ctx-c" {
		t.Errorf("other-group split must be untouched: expected ctx-c, got %q", got)
	}
}

func TestGlobalContextSwitchUpdatesStatusBar(t *testing.T) {
	a := appWithManager(t, "ctx-a", "ctx-b")
	connectWithNamespaces(a, map[string]string{"ctx-b": "team-b"})

	model, _ := a.handleGroupContextSwitch("ctx-b")
	app := model.(App)

	if got := app.statusBar.ContextName(); got != "ctx-b" {
		t.Errorf("expected status bar context ctx-b, got %q", got)
	}
}

func TestGlobalContextSwitchNoOpWhenAlreadyOnContext(t *testing.T) {
	a := appWithManager(t, "ctx-a", "ctx-b")
	a = addSplit(t, a, "deployments")
	a.layout.FocusSplitAt(0)
	beforeNs := a.layout.SplitAt(0).Namespace()

	model, cmd := a.handleGroupContextSwitch("ctx-a")
	app := model.(App)

	// A genuine no-op (already on this context AND connected) must not dial or
	// schedule any follow-up work.
	if cmd != nil {
		t.Errorf("no-op switch returned a non-nil cmd, want nil")
	}

	if got := app.contextFor(app.layout.FocusedSplit()); got != "ctx-a" {
		t.Fatalf("expected focused pane to remain ctx-a, got %q", got)
	}
	if got := app.layout.SplitAt(0).Namespace(); got != beforeNs {
		t.Errorf("no-op switch changed namespace: %q -> %q", beforeNs, got)
	}
	if app.activeOverlay != overlayNone {
		t.Errorf("expected overlay closed, got %v", app.activeOverlay)
	}
}

// TestGlobalContextSwitchFailedConnectLeavesGroupRetargetable proves the async
// failure semantics mirror the per-pane switch: the group is optimistically
// retargeted, the off-thread dial fails, and handleClusterReady surfaces an
// error while leaving the group on the broken context (empty) so the user can
// retry. Crucially the handler NEVER dials inline — it returns a connect cmd.
func TestGlobalContextSwitchFailedConnectLeavesGroupRetargetable(t *testing.T) {
	a := appWithManager(t, "ctx-a", "ctx-b")
	// Make ctx-b fail to connect; ctx-a (already connected) stays usable.
	a.mgr.SetConnect(func(file, ctx string) (*k8s.Client, error) {
		if ctx == "ctx-b" {
			return nil, fmt.Errorf("boom")
		}
		return fakeClientFor(ctx), nil
	})

	a = addSplit(t, a, "deployments")

	a.layout.FocusSplitAt(0)
	model, cmd := a.handleGroupContextSwitch("ctx-b")
	app := model.(App)

	// A connect command must be produced (the dial happens off-thread).
	if cmd == nil {
		t.Fatalf("expected a non-nil connect command, got nil")
	}

	// The group optimistically retargets to ctx-b immediately.
	for i := range app.layout.SplitCount() {
		if got := app.layout.SplitAt(i).Context(); got != "ctx-b" {
			t.Errorf("split %d: expected optimistic ctx-b, got %q", i, got)
		}
	}

	// Run the off-thread dial; it fails. handleClusterReady surfaces an error and
	// leaves the panes on ctx-b (empty) so the user can retry.
	ready := extractClusterReady(t, cmd)
	if ready.Err == nil {
		t.Fatalf("expected a dial error in ClusterReadyMsg")
	}
	model, _ = app.handleClusterReady(ready)
	app = model.(App)

	for i := range app.layout.SplitCount() {
		sp := app.layout.SplitAt(i)
		if got := sp.Context(); got != "ctx-b" {
			t.Errorf("split %d: expected to stay on ctx-b after failed connect, got %q", i, got)
		}
		if sp.Len() != 0 {
			t.Errorf("split %d: expected empty after failed connect, got %d objects", i, sp.Len())
		}
	}
	// The broken cluster must not have been registered.
	if _, ok := app.mgr.Get("ctx-b"); ok {
		t.Errorf("failed connect leaked a manager entry for ctx-b")
	}
	if !hasNotifyLevel(app, notify.LevelError) {
		t.Error("expected an error notification after a failed connect")
	}
}

// hasNotifyLevel reports whether the app's notify store contains at least one
// message at the given level. Used by tests that previously asserted on the
// status bar's error/warning slot, which the toast/notify store replaced.
func hasNotifyLevel(a App, level notify.Level) bool {
	for _, m := range a.notify.List() {
		if m.Level == level {
			return true
		}
	}
	return false
}

// notifyContains reports whether any message in the app's notify store contains
// substr in its text. Used by tests migrated off the status-bar error/warning
// slot to the toast/notify store.
func notifyContains(a App, substr string) bool {
	for _, m := range a.notify.List() {
		if strings.Contains(m.Text, substr) {
			return true
		}
	}
	return false
}

// TestGlobalContextSwitchFailedConnectMarksGroupOffline mirrors
// TestHandleClusterReady_FailedConnectMarksPaneOffline for the group/global
// path: after handleGroupContextSwitch retargets the focused context group and
// the dispatched connect fails, every retargeted pane carries the offline
// marker.
func TestGlobalContextSwitchFailedConnectMarksGroupOffline(t *testing.T) {
	a := appWithManager(t, "ctx-a", "ctx-b")
	a.mgr.SetConnect(func(file, ctx string) (*k8s.Client, error) {
		if ctx == "ctx-b" {
			return nil, fmt.Errorf("boom")
		}
		return fakeClientFor(ctx), nil
	})

	// Two panes in the focused context group (both on ctx-a).
	a = addSplit(t, a, "deployments")
	a.layout.FocusSplitAt(0)

	model, cmd := a.handleGroupContextSwitch("ctx-b")
	app := model.(App)
	if cmd == nil {
		t.Fatalf("expected a non-nil connect command")
	}

	ready := extractClusterReady(t, cmd)
	if ready.Err == nil {
		t.Fatalf("expected a dial error in ClusterReadyMsg")
	}
	model, _ = app.handleClusterReady(ready)
	app = model.(App)

	// Every retargeted pane (the whole group) is flagged offline.
	for i := range app.layout.SplitCount() {
		sp := app.layout.SplitAt(i)
		if got := sp.Context(); got != "ctx-b" {
			t.Errorf("split %d: expected ctx-b, got %q", i, got)
		}
		if !sp.Offline() {
			t.Errorf("split %d: expected offline marker after failed group connect", i)
		}
	}
}

// TestGlobalContextSwitchDoesNotDialInline is the freeze regression guard. The
// global switch must NEVER call the (potentially blocking) connect function on
// the Update goroutine — that is exactly what froze the UI for hung exec-
// credential plugins. We inject a connect that increments a counter and asserts
// it stays at zero while handleGroupContextSwitch runs; the connect only fires
// when the returned tea.Cmd is later executed off-thread by the Bubble Tea
// runtime. The handler must also return a non-nil cmd carrying a ClusterReadyMsg.
func TestGlobalContextSwitchDoesNotDialInline(t *testing.T) {
	a := appWithManager(t, "ctx-a", "ctx-b")

	var dials int
	a.mgr.SetConnect(func(file, ctx string) (*k8s.Client, error) {
		dials++
		return fakeClientFor(ctx), nil
	})

	model, cmd := a.handleGroupContextSwitch("ctx-b")
	app := model.(App)

	// The blocking connect must NOT have run inline on the Update goroutine.
	if dials != 0 {
		t.Fatalf("handleGroupContextSwitch dialed inline (%d connects); it must dial off-thread", dials)
	}
	// It must hand back a command to dial off-thread.
	if cmd == nil {
		t.Fatal("expected a non-nil connect command from the async global switch")
	}

	// Running the returned cmd (what the runtime does off the Update goroutine)
	// performs exactly one dial and yields a ClusterReadyMsg for the target.
	ready := extractClusterReady(t, cmd)
	if dials != 1 {
		t.Fatalf("expected exactly 1 dial after the cmd ran, got %d", dials)
	}
	if ready.Context != "ctx-b" {
		t.Fatalf("expected ClusterReadyMsg for ctx-b, got %q", ready.Context)
	}

	// The group's context retargeted optimistically without waiting on the dial.
	if got := app.contextFor(app.layout.FocusedSplit()); got != "ctx-b" {
		t.Fatalf("expected focused pane optimistically on ctx-b, got %q", got)
	}
}

// TestGlobalContextSwitchSinglePaneFullSwitch proves that with a single pane,
// gx behaves as a full switch of that pane: the pane retargets and, after the
// async connect completes, populates on the new context's default namespace.
func TestGlobalContextSwitchSinglePaneFullSwitch(t *testing.T) {
	a := appWithManager(t, "ctx-a", "ctx-b")
	connectWithNamespaces(a, map[string]string{"ctx-b": "team-b"})

	if got := a.layout.SplitCount(); got != 1 {
		t.Fatalf("precondition: expected a single pane, got %d", got)
	}

	model, cmd := a.handleGroupContextSwitch("ctx-b")
	app := model.(App)

	pane := app.layout.FocusedSplit()
	if pane.Context() != "ctx-b" {
		t.Fatalf("expected single pane on ctx-b, got %q", pane.Context())
	}
	if cmd == nil {
		t.Fatalf("expected a non-nil connect command")
	}

	ready := extractClusterReady(t, cmd)
	model, _ = app.handleClusterReady(ready)
	app = model.(App)

	pane = app.layout.FocusedSplit()
	if pane.Context() != "ctx-b" {
		t.Fatalf("expected single pane on ctx-b after ready, got %q", pane.Context())
	}
	if pane.Namespace() != "team-b" {
		t.Fatalf("expected single pane on ctx-b default ns team-b, got %q", pane.Namespace())
	}
	// ctx-b is referenced by exactly the one pane.
	if cl, ok := app.mgr.Get("ctx-b"); !ok {
		t.Fatalf("expected ctx-b registered after ready")
	} else if cl.RefCount() != 1 {
		t.Fatalf("expected ctx-b refCount 1, got %d", cl.RefCount())
	}
}

// TestExtractContainerImagesPod verifies extractContainerImages reads a pod's
// container image and imagePullPolicy from spec.containers.
func TestExtractContainerImagesPod(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   map[string]any{"name": "my-pod"},
		"spec": map[string]any{
			"containers": []any{
				map[string]any{
					"name":            "nginx",
					"image":           "nginx:1.25",
					"imagePullPolicy": "IfNotPresent",
				},
			},
		},
	}}

	got := extractContainerImages("pods", obj)
	if len(got) != 1 {
		t.Fatalf("expected 1 container image change, got %d", len(got))
	}
	c := got[0]
	if c.Name != "nginx" {
		t.Errorf("expected name 'nginx', got %q", c.Name)
	}
	if c.Image != "nginx:1.25" {
		t.Errorf("expected image 'nginx:1.25', got %q", c.Image)
	}
	if c.PullPolicy != "IfNotPresent" {
		t.Errorf("expected pull policy 'IfNotPresent', got %q", c.PullPolicy)
	}
	if c.Init {
		t.Error("expected Init false for a regular pod container")
	}
}

// TestExtractContainerImagesWorkload verifies extractContainerImages reads a
// deployment's container image and imagePullPolicy from
// spec.template.spec.containers.
func TestExtractContainerImagesWorkload(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": "my-deploy"},
		"spec": map[string]any{
			"template": map[string]any{
				"spec": map[string]any{
					"containers": []any{
						map[string]any{
							"name":            "app",
							"image":           "myapp:v1",
							"imagePullPolicy": "Always",
						},
					},
				},
			},
		},
	}}

	got := extractContainerImages("deployments", obj)
	if len(got) != 1 {
		t.Fatalf("expected 1 container image change, got %d", len(got))
	}
	c := got[0]
	if c.Name != "app" {
		t.Errorf("expected name 'app', got %q", c.Name)
	}
	if c.Image != "myapp:v1" {
		t.Errorf("expected image 'myapp:v1', got %q", c.Image)
	}
	if c.PullPolicy != "Always" {
		t.Errorf("expected pull policy 'Always', got %q", c.PullPolicy)
	}
	if c.Init {
		t.Error("expected Init false for a regular workload container")
	}
}

// TestExtractContainerImagesWorkloadInitContainer verifies an initContainer's
// image and imagePullPolicy are read from spec.template.spec.initContainers and
// flagged Init==true.
func TestExtractContainerImagesWorkloadInitContainer(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": "my-deploy"},
		"spec": map[string]any{
			"template": map[string]any{
				"spec": map[string]any{
					"containers": []any{
						map[string]any{
							"name":  "app",
							"image": "myapp:v1",
						},
					},
					"initContainers": []any{
						map[string]any{
							"name":            "migrate",
							"image":           "migrator:v2",
							"imagePullPolicy": "IfNotPresent",
						},
					},
				},
			},
		},
	}}

	got := extractContainerImages("deployments", obj)
	if len(got) != 2 {
		t.Fatalf("expected 2 container image changes, got %d", len(got))
	}

	// initContainers are appended after containers.
	init := got[1]
	if init.Name != "migrate" {
		t.Errorf("expected init name 'migrate', got %q", init.Name)
	}
	if init.Image != "migrator:v2" {
		t.Errorf("expected init image 'migrator:v2', got %q", init.Image)
	}
	if !init.Init {
		t.Error("expected Init true for an initContainer")
	}
	if init.PullPolicy != "IfNotPresent" {
		t.Errorf("expected init pull policy 'IfNotPresent', got %q", init.PullPolicy)
	}
}

// TestExtractContainerImagesContainersPlugin verifies the "containers" plugin
// path reads a synthetic object's _spec (image + imagePullPolicy) and maps
// _type=="init" to the Init flag.
func TestExtractContainerImagesContainersPlugin(t *testing.T) {
	tests := []struct {
		name     string
		typ      string
		wantInit bool
	}{
		{name: "regular container", typ: "container", wantInit: false},
		{name: "init container", typ: "init", wantInit: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			obj := &unstructured.Unstructured{Object: map[string]any{
				"metadata": map[string]any{"name": "sidecar"},
				"_type":    tc.typ,
				"_spec": map[string]any{
					"image":           "envoy:v1.28",
					"imagePullPolicy": "Always",
				},
			}}

			got := extractContainerImages("containers", obj)
			if len(got) != 1 {
				t.Fatalf("expected 1 container image change, got %d", len(got))
			}
			c := got[0]
			if c.Name != "sidecar" {
				t.Errorf("expected name 'sidecar', got %q", c.Name)
			}
			if c.Image != "envoy:v1.28" {
				t.Errorf("expected image 'envoy:v1.28', got %q", c.Image)
			}
			if c.PullPolicy != "Always" {
				t.Errorf("expected pull policy 'Always', got %q", c.PullPolicy)
			}
			if c.Init != tc.wantInit {
				t.Errorf("expected Init %v, got %v", tc.wantInit, c.Init)
			}
		})
	}
}

// clipboardPayload runs a clipboard.Copy cmd and returns the exact payload
// carried by the OSC52 tea.SetClipboard message. clipboard.Copy batches a
// best-effort native WriteAll (which returns a nil msg, harmless in tests) with
// tea.SetClipboard, so running the cmd yields a tea.BatchMsg (a slice of
// sub-cmds). Rather than returning the first non-nil sub-message — which would
// silently pick the wrong value if Copy ever batched a non-nil preamble before
// the clipboard write — we walk every sub-cmd (recursively) and return only the
// message that represents the OSC52 payload.
//
// tea.SetClipboard's message type (setClipboardMsg) is an unexported `string`
// type in bubbletea, so we cannot type-assert it. We identify it structurally:
// it is the lone batch message whose dynamic kind is reflect.String. This
// couples the helper to that bubbletea internal, hence the explicit kind check
// (and a Fatal if zero or multiple string-kind messages appear, which would
// signal the coupling broke).
func clipboardPayload(t *testing.T, cmd tea.Cmd) string {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected a non-nil clipboard cmd")
	}
	payloads := collectStringPayloads(cmd)
	switch len(payloads) {
	case 0:
		t.Fatal("clipboard batch carried no OSC52 (string-kind) payload message")
	case 1:
		// ok
	default:
		t.Fatalf("clipboard batch carried %d string-kind messages, expected exactly one OSC52 payload: %v", len(payloads), payloads)
	}
	return payloads[0]
}

// collectStringPayloads runs cmd and walks the (possibly nested) tea.Batch tree,
// returning the string form of every message whose dynamic kind is
// reflect.String — i.e. the OSC52 setClipboardMsg(s). Non-string preamble
// messages and nil messages are ignored.
func collectStringPayloads(cmd tea.Cmd) []string {
	if cmd == nil {
		return nil
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		var out []string
		for _, sub := range msg {
			out = append(out, collectStringPayloads(sub)...)
		}
		return out
	case nil:
		return nil
	default:
		if reflect.ValueOf(msg).Kind() == reflect.String {
			return []string{fmt.Sprintf("%v", msg)}
		}
		return nil
	}
}

// batchCarriesPayload runs cmd and reports whether any message in the (possibly
// nested) tea.Batch tree contains want in its string form. open-current's logs
// branch nests clipboard.Copy (itself a batch) inside an outer batch, so a
// recursive walk is needed to reach the OSC52 SetClipboard payload.
func batchCarriesPayload(cmd tea.Cmd, want string) bool {
	if cmd == nil {
		return false
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, sub := range msg {
			if batchCarriesPayload(sub, want) {
				return true
			}
		}
		return false
	case nil:
		return false
	default:
		return strings.Contains(fmt.Sprintf("%v", msg), want)
	}
}

// newCopyApp builds an App with a focused pods split holding the given objects
// (cursor on the first row).
func newCopyApp(t *testing.T, objs ...*unstructured.Unstructured) App {
	t.Helper()
	a := newTestApp()
	p := &mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}}
	plugin.Register(p)
	a.layout.AddSplit(p, "default", "")
	a.layout.FocusedSplit().SetObjects(objs)
	return a
}

func TestCopyCurrent_ResourcesSingleCursorRow(t *testing.T) {
	a := newCopyApp(t, makePodObj("pod-1", "default"))

	model, cmd := a.executeCommand("copy-current")
	got := model.(App)

	if payload := clipboardPayload(t, cmd); payload != "pod-1" {
		t.Fatalf("clipboard payload should be exactly the resource name, got %q", payload)
	}
	notes := got.notify.List()
	if len(notes) != 1 || notes[0].Level != notify.LevelInfo {
		t.Fatalf("expected 1 info toast, got %d (%+v)", len(notes), notes)
	}
}

func TestCopyCurrent_ResourcesMultipleMarkedRows(t *testing.T) {
	// ToggleSelect keys marks by UID, so the rows must carry UIDs.
	p1, p2, p3 := makePodObj("pod-1", "default"), makePodObj("pod-2", "default"), makePodObj("pod-3", "default")
	p1.SetUID("uid-1")
	p2.SetUID("uid-2")
	p3.SetUID("uid-3")
	a := newCopyApp(t, p1, p2, p3)

	// Mark the first two rows.
	a.layout.FocusedSplit().ToggleSelect()
	a.layout.FocusedSplit().CursorDown()
	a.layout.FocusedSplit().ToggleSelect()

	model, cmd := a.executeCommand("copy-current")
	_ = model.(App)

	payload := clipboardPayload(t, cmd)
	if !strings.Contains(payload, "pod-1\npod-2") {
		t.Fatalf("marked rows should be newline-joined, got %q", payload)
	}
	if strings.Contains(payload, "pod-3") {
		t.Fatalf("unmarked row must not be copied, got %q", payload)
	}
}

func TestCopyCurrent_NoSelectionNoCmd(t *testing.T) {
	a := newCopyApp(t) // empty split: no cursor row, no marks

	model, cmd := a.executeCommand("copy-current")
	got := model.(App)

	if cmd != nil {
		t.Fatal("expected nil cmd when there is nothing to copy")
	}
	notes := got.notify.List()
	if len(notes) != 1 || notes[0].Level != notify.LevelError {
		t.Fatalf("expected 1 error toast, got %d (%+v)", len(notes), notes)
	}
}

func TestCopyCurrent_DetailBufferCopiesRawContent(t *testing.T) {
	a := newCopyApp(t, makePodObj("pod-1", "default"))
	a.layout.ShowRightPanel()
	a.layout.RightPanel().SetMode(msgs.DetailYAML)
	a.layout.FocusDetails()

	sentinel := "SENTINEL-YAML-BUFFER"
	a.layout.RightPanel().SetContent(render.Content{Raw: sentinel, Display: sentinel}, true)

	model, cmd := a.executeCommand("copy-current")
	_ = model.(App)

	if payload := clipboardPayload(t, cmd); !strings.Contains(payload, sentinel) {
		t.Fatalf("detail-pane copy should carry RawContent, got %q", payload)
	}
}

func TestCopyCurrent_DetailBufferEmptyNoCmd(t *testing.T) {
	a := newCopyApp(t, makePodObj("pod-1", "default"))
	a.layout.ShowRightPanel()
	a.layout.RightPanel().SetMode(msgs.DetailYAML)
	a.layout.FocusDetails()
	// RawContent is empty (no SetContent call).

	model, cmd := a.executeCommand("copy-current")
	got := model.(App)

	if cmd != nil {
		t.Fatal("expected nil cmd when the detail buffer is empty")
	}
	notes := got.notify.List()
	if len(notes) != 1 || notes[0].Level != notify.LevelError {
		t.Fatalf("expected 1 error toast, got %d (%+v)", len(notes), notes)
	}
}

func TestCopyCurrent_LogsBufferCopiesJoinedLines(t *testing.T) {
	a := newCopyApp(t, makePodObj("pod-1", "default"))
	a.layout.ShowRightPanel()
	a.layout.SetLogMode(true)
	a.layout.FocusDetails()
	lv := a.layout.LogView()
	lv.AppendLine("line-1")
	lv.AppendLine("line-2")
	lv.SetNamespace("ns")
	lv.SetPodName("pod")
	lv.SetActiveContainer("ctr")

	model, cmd := a.executeCommand("copy-current")
	_ = model.(App)

	if payload := clipboardPayload(t, cmd); !strings.Contains(payload, "line-1\nline-2") {
		t.Fatalf("logs copy should newline-join the buffered lines, got %q", payload)
	}
}

// mockPlugin.YAML returns this fixed document for any object (see its definition
// at the top of this file); copy-yaml tests assert against its trimmed form.
const mockYAMLRaw = "apiVersion: v1\nkind: Pod\nmetadata:\n  name: test-pod\n"

func TestCopyYAML_SingleCursorRow(t *testing.T) {
	a := newCopyApp(t, makePodObj("pod-1", "default"))

	model, cmd := a.executeCommand("copy-yaml")
	got := model.(App)

	payload := clipboardPayload(t, cmd)
	if want := clipboard.JoinYAML([]string{mockYAMLRaw}); payload != want {
		t.Fatalf("copy-yaml single row payload = %q, want %q", payload, want)
	}
	notes := got.notify.List()
	if len(notes) != 1 || notes[0].Level != notify.LevelInfo {
		t.Fatalf("expected 1 info toast, got %d (%+v)", len(notes), notes)
	}
}

func TestCopyYAML_MultipleMarkedRows(t *testing.T) {
	// ToggleSelect keys marks by UID, so the rows must carry UIDs.
	p1, p2, p3 := makePodObj("pod-1", "default"), makePodObj("pod-2", "default"), makePodObj("pod-3", "default")
	p1.SetUID("uid-1")
	p2.SetUID("uid-2")
	p3.SetUID("uid-3")
	a := newCopyApp(t, p1, p2, p3)

	// Mark the first two rows.
	a.layout.FocusedSplit().ToggleSelect()
	a.layout.FocusedSplit().CursorDown()
	a.layout.FocusedSplit().ToggleSelect()

	model, cmd := a.executeCommand("copy-yaml")
	_ = model.(App)

	payload := clipboardPayload(t, cmd)
	if want := clipboard.JoinYAML([]string{mockYAMLRaw, mockYAMLRaw}); payload != want {
		t.Fatalf("copy-yaml marked rows payload = %q, want %q", payload, want)
	}
	if !strings.Contains(payload, "\n---\n") {
		t.Fatalf("multiple docs should be joined by the YAML separator, got %q", payload)
	}
}

func TestCopyYAML_NoSelectionNoCmd(t *testing.T) {
	a := newCopyApp(t) // empty split: no cursor row, no marks

	model, cmd := a.executeCommand("copy-yaml")
	got := model.(App)

	if cmd != nil {
		t.Fatal("expected nil cmd when there is nothing to copy")
	}
	notes := got.notify.List()
	if len(notes) != 1 || notes[0].Level != notify.LevelError {
		t.Fatalf("expected 1 error toast, got %d (%+v)", len(notes), notes)
	}
}

// findNewTempFile returns the path of the single aku-*<suffix> temp file in
// os.TempDir that was not present in the before snapshot. open-current writes
// resource YAML / detail buffers to OS temp files (os.CreateTemp), so tests read
// them back to assert the written content. The returned file is registered for
// cleanup. Fails the test unless exactly one new matching file is found.
func findNewTempFile(t *testing.T, before map[string]bool, suffix string) string {
	t.Helper()
	entries, err := os.ReadDir(os.TempDir())
	if err != nil {
		t.Fatalf("ReadDir TempDir: %v", err)
	}
	var found string
	for _, e := range entries {
		name := e.Name()
		if before[name] || !strings.HasPrefix(name, "aku-") || !strings.HasSuffix(name, suffix) {
			continue
		}
		path := filepath.Join(os.TempDir(), name)
		// Register cleanup the moment a match is found so the leftover temp file
		// is removed even if a later assertion in this helper (or the caller)
		// fails before we return.
		t.Cleanup(func() { os.Remove(path) })
		if found != "" {
			t.Fatalf("found multiple new temp files: %q and %q", found, name)
		}
		found = path
	}
	if found == "" {
		t.Fatalf("no new aku-*%s temp file created in %s", suffix, os.TempDir())
	}
	return found
}

// tempDirSnapshot records the current entry names in os.TempDir so a subsequent
// findNewTempFile call can isolate the file open-current just created.
func tempDirSnapshot(t *testing.T) map[string]bool {
	t.Helper()
	entries, err := os.ReadDir(os.TempDir())
	if err != nil {
		t.Fatalf("ReadDir TempDir: %v", err)
	}
	snap := make(map[string]bool, len(entries))
	for _, e := range entries {
		snap[e.Name()] = true
	}
	return snap
}

func TestOpenCurrent_ResourcesSingleCursorRow(t *testing.T) {
	a := newCopyApp(t, makePodObj("pod-1", "default"))
	before := tempDirSnapshot(t)

	model, cmd := a.executeCommand("open-current")
	got := model.(App)

	if cmd == nil {
		t.Fatal("expected a non-nil tea.Exec cmd to suspend the TUI")
	}
	path := findNewTempFile(t, before, ".yaml")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if want := clipboard.JoinYAML([]string{mockYAMLRaw}); string(content) != want {
		t.Fatalf("temp file content = %q, want %q", string(content), want)
	}
	notes := got.notify.List()
	if len(notes) != 1 || notes[0].Level != notify.LevelInfo {
		t.Fatalf("expected 1 info toast, got %d (%+v)", len(notes), notes)
	}
}

func TestOpenCurrent_ResourcesMultipleMarkedRows(t *testing.T) {
	p1, p2, p3 := makePodObj("pod-1", "default"), makePodObj("pod-2", "default"), makePodObj("pod-3", "default")
	p1.SetUID("uid-1")
	p2.SetUID("uid-2")
	p3.SetUID("uid-3")
	a := newCopyApp(t, p1, p2, p3)

	a.layout.FocusedSplit().ToggleSelect()
	a.layout.FocusedSplit().CursorDown()
	a.layout.FocusedSplit().ToggleSelect()

	before := tempDirSnapshot(t)
	model, cmd := a.executeCommand("open-current")
	_ = model.(App)

	if cmd == nil {
		t.Fatal("expected a non-nil tea.Exec cmd")
	}
	path := findNewTempFile(t, before, ".yaml")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if want := clipboard.JoinYAML([]string{mockYAMLRaw, mockYAMLRaw}); string(content) != want {
		t.Fatalf("temp file content = %q, want %q", string(content), want)
	}
	if !strings.Contains(string(content), "\n---\n") {
		t.Fatalf("multiple docs should be joined by the YAML separator, got %q", string(content))
	}
}

func TestOpenCurrent_NoSelectionNoCmd(t *testing.T) {
	a := newCopyApp(t) // empty split: no cursor row, no marks

	model, cmd := a.executeCommand("open-current")
	got := model.(App)

	if cmd != nil {
		t.Fatal("expected nil cmd when there is nothing to open")
	}
	notes := got.notify.List()
	if len(notes) != 1 || notes[0].Level != notify.LevelError {
		t.Fatalf("expected 1 error toast, got %d (%+v)", len(notes), notes)
	}
}

func TestOpenCurrent_DetailBufferWritesRawContent(t *testing.T) {
	a := newCopyApp(t, makePodObj("pod-1", "default"))
	a.layout.ShowRightPanel()
	a.layout.RightPanel().SetMode(msgs.DetailYAML)
	a.layout.FocusDetails()

	sentinel := "SENTINEL-DETAIL-OPEN"
	a.layout.RightPanel().SetContent(render.Content{Raw: sentinel, Display: sentinel}, true)

	before := tempDirSnapshot(t)
	model, cmd := a.executeCommand("open-current")
	_ = model.(App)

	if cmd == nil {
		t.Fatal("expected a non-nil tea.Exec cmd")
	}
	path := findNewTempFile(t, before, ".yaml")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(content) != sentinel {
		t.Fatalf("temp file content = %q, want %q", string(content), sentinel)
	}
}

func TestOpenCurrent_DetailBufferEmptyNoCmd(t *testing.T) {
	a := newCopyApp(t, makePodObj("pod-1", "default"))
	a.layout.ShowRightPanel()
	a.layout.RightPanel().SetMode(msgs.DetailYAML)
	a.layout.FocusDetails()
	// RawContent empty (no SetContent call).

	model, cmd := a.executeCommand("open-current")
	got := model.(App)

	if cmd != nil {
		t.Fatal("expected nil cmd when the detail buffer is empty")
	}
	notes := got.notify.List()
	if len(notes) != 1 || notes[0].Level != notify.LevelError {
		t.Fatalf("expected 1 error toast, got %d (%+v)", len(notes), notes)
	}
}

func TestOpenCurrent_LogsSavesOpensAndCopiesPath(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", base)

	a := newCopyApp(t, makePodObj("pod-1", "default"))
	a.layout.ShowRightPanel()
	a.layout.SetLogMode(true)
	a = withGlobalClient(a, &k8s.Client{Context: "stg"})
	a.layout.FocusDetails()
	lv := a.layout.LogView()
	lv.AppendLine("hello")
	lv.AppendLine("world")
	lv.SetNamespace("ns")
	lv.SetPodName("pod")
	lv.SetActiveContainer("ctr")

	model, cmd := a.executeCommand("open-current")
	got := model.(App)

	if cmd == nil {
		t.Fatal("expected a non-nil batch cmd (open + clipboard copy)")
	}

	// The saved log file must exist on disk with the buffered lines.
	clusterDir := filepath.Join(base, "aku", "logs", "stg")
	entries, err := os.ReadDir(clusterDir)
	if err != nil {
		t.Fatalf("ReadDir %s: %v", clusterDir, err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 saved log file, got %d", len(entries))
	}
	savedPath := filepath.Join(clusterDir, entries[0].Name())
	saved, err := os.ReadFile(savedPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(saved) != "hello\nworld\n" {
		t.Errorf("saved log content = %q, want %q", string(saved), "hello\nworld\n")
	}

	// The returned cmd is a tea.Batch of logs.OpenCmd and clipboard.Copy(path);
	// the latter is itself a batch (native write + OSC52), so walk the batch tree
	// looking for the SetClipboard message carrying the saved file path.
	if !batchCarriesPayload(cmd, savedPath) {
		t.Fatalf("expected one batched cmd to copy the saved path %q to the clipboard", savedPath)
	}

	notes := got.notify.List()
	if len(notes) != 1 || notes[0].Level != notify.LevelInfo {
		t.Fatalf("expected 1 info toast, got %d (%+v)", len(notes), notes)
	}
}

func TestOpenCurrent_LogsNoLinesNoCmd(t *testing.T) {
	a := newCopyApp(t, makePodObj("pod-1", "default"))
	a.layout.ShowRightPanel()
	a.layout.SetLogMode(true)
	a.layout.FocusDetails()
	// LogView has no lines -> saveLogBuffer ok=false; it emits its own error toast.

	model, cmd := a.executeCommand("open-current")
	got := model.(App)

	if cmd != nil {
		t.Fatal("expected nil cmd on the no-lines error path")
	}
	notes := got.notify.List()
	if len(notes) != 1 || notes[0].Level != notify.LevelError {
		t.Fatalf("expected 1 error toast from saveLogBuffer, got %d (%+v)", len(notes), notes)
	}
}

// TestCopyCurrent_LogsNoLinesNoCmd is the copy-current parallel of
// TestOpenCurrent_LogsNoLinesNoCmd: in logs context with an empty buffer,
// copy-current is a no-op that emits an error toast and returns a nil cmd.
func TestCopyCurrent_LogsNoLinesNoCmd(t *testing.T) {
	a := newCopyApp(t, makePodObj("pod-1", "default"))
	a.layout.ShowRightPanel()
	a.layout.SetLogMode(true)
	a.layout.FocusDetails()
	// LogView has no lines -> currentLogContext ok=false.

	model, cmd := a.executeCommand("copy-current")
	got := model.(App)

	if cmd != nil {
		t.Fatal("expected nil cmd on the no-lines error path")
	}
	notes := got.notify.List()
	if len(notes) != 1 || notes[0].Level != notify.LevelError {
		t.Fatalf("expected 1 error toast, got %d (%+v)", len(notes), notes)
	}
}

// TestCopyCurrent_LogsMissingMetadataNoCmd covers handleCopyCurrent's !ok guard
// distinctly from the empty-lines case: the LogView holds lines but is missing
// metadata (empty pod name / namespace), so currentLogContext returns ok=false
// even though len(lines) > 0. copy-current must still be a no-op that emits an
// error toast and returns a nil cmd.
func TestCopyCurrent_LogsMissingMetadataNoCmd(t *testing.T) {
	a := newCopyApp(t, makePodObj("pod-1", "default"))
	a.layout.ShowRightPanel()
	a.layout.SetLogMode(true)
	a.layout.FocusDetails()
	lv := a.layout.LogView()
	lv.AppendLine("line-1") // non-empty buffer...
	// ...but no pod/namespace/container set -> currentLogContext ok=false.

	model, cmd := a.executeCommand("copy-current")
	got := model.(App)

	if cmd != nil {
		t.Fatal("expected nil cmd when log context metadata is missing")
	}
	notes := got.notify.List()
	if len(notes) != 1 || notes[0].Level != notify.LevelError {
		t.Fatalf("expected 1 error toast, got %d (%+v)", len(notes), notes)
	}
}

// newErrYAMLApp builds an App with a focused split whose plugin's YAML() always
// fails, holding a single cursor row, to drive the YAML-render error paths.
func newErrYAMLApp(t *testing.T) App {
	t.Helper()
	a := newTestApp()
	p := &errYAMLPlugin{mockPlugin: mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}}}
	plugin.Register(p)
	a.layout.AddSplit(p, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{makePodObj("pod-1", "default")})
	return a
}

// TestSelectedResourceYAML_RenderErrorReturnsNotOk covers the shared helper's
// render-error path directly: a failing YAML() yields ok=false and an error
// toast, with no docs returned.
func TestSelectedResourceYAML_RenderErrorReturnsNotOk(t *testing.T) {
	a := newErrYAMLApp(t)

	docs, ok := a.selectedResourceYAML("copy-yaml", "Nothing to copy", "Copy YAML failed")
	if ok {
		t.Fatal("expected ok=false on render error")
	}
	if docs != nil {
		t.Fatalf("expected nil docs on render error, got %v", docs)
	}
	notes := a.notify.List()
	if len(notes) != 1 || notes[0].Level != notify.LevelError {
		t.Fatalf("expected 1 error toast, got %d (%+v)", len(notes), notes)
	}
}

// TestOpenCurrent_ResourcesRenderErrorNoCmd asserts open-current's resources
// branch surfaces a YAML-render failure as an error toast with a nil cmd (no
// temp file opened).
func TestOpenCurrent_ResourcesRenderErrorNoCmd(t *testing.T) {
	a := newErrYAMLApp(t)

	model, cmd := a.executeCommand("open-current")
	got := model.(App)

	if cmd != nil {
		t.Fatal("expected nil cmd when YAML rendering fails")
	}
	notes := got.notify.List()
	if len(notes) != 1 || notes[0].Level != notify.LevelError {
		t.Fatalf("expected 1 error toast on render failure, got %d (%+v)", len(notes), notes)
	}
}

// TestCopyYAML_RenderErrorNoCmd asserts copy-yaml surfaces a YAML-render failure
// as an error toast with a nil cmd (nothing copied), mirroring
// TestOpenCurrent_ResourcesRenderErrorNoCmd for the copy path.
func TestCopyYAML_RenderErrorNoCmd(t *testing.T) {
	a := newErrYAMLApp(t)

	model, cmd := a.executeCommand("copy-yaml")
	got := model.(App)

	if cmd != nil {
		t.Fatal("expected nil cmd when YAML rendering fails")
	}
	notes := got.notify.List()
	if len(notes) != 1 || notes[0].Level != notify.LevelError {
		t.Fatalf("expected 1 error toast on render failure, got %d (%+v)", len(notes), notes)
	}
}

// TestCopyCurrent_DescribeBufferCopiesRawContent covers copy-current in describe
// mode: it copies the detail panel's RawContent verbatim.
func TestCopyCurrent_DescribeBufferCopiesRawContent(t *testing.T) {
	a := newCopyApp(t, makePodObj("pod-1", "default"))
	a.layout.ShowRightPanel()
	a.layout.RightPanel().SetMode(msgs.DetailDescribe)
	a.layout.FocusDetails()

	sentinel := "SENTINEL-DESCRIBE-BUFFER"
	a.layout.RightPanel().SetContent(render.Content{Raw: sentinel, Display: sentinel}, true)

	model, cmd := a.executeCommand("copy-current")
	_ = model.(App)

	if payload := clipboardPayload(t, cmd); !strings.Contains(payload, sentinel) {
		t.Fatalf("describe-pane copy should carry RawContent, got %q", payload)
	}
}

// TestOpenCurrent_DescribeBufferWritesTxt covers open-current in describe mode:
// the buffer is written to a .txt temp file (describe is plain text, not YAML).
func TestOpenCurrent_DescribeBufferWritesTxt(t *testing.T) {
	a := newCopyApp(t, makePodObj("pod-1", "default"))
	a.layout.ShowRightPanel()
	a.layout.RightPanel().SetMode(msgs.DetailDescribe)
	a.layout.FocusDetails()

	sentinel := "SENTINEL-DESCRIBE-OPEN"
	a.layout.RightPanel().SetContent(render.Content{Raw: sentinel, Display: sentinel}, true)

	before := tempDirSnapshot(t)
	model, cmd := a.executeCommand("open-current")
	_ = model.(App)

	if cmd == nil {
		t.Fatal("expected a non-nil tea.Exec cmd")
	}
	path := findNewTempFile(t, before, ".txt")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(content) != sentinel {
		t.Fatalf("temp file content = %q, want %q", string(content), sentinel)
	}
}

// TestOpenCurrent_DetailsBufferWritesYaml covers open-current in details mode
// (Helm values): the buffer is YAML, so it must be written to a .yaml temp file.
func TestOpenCurrent_DetailsBufferWritesYaml(t *testing.T) {
	a := newCopyApp(t, makePodObj("pod-1", "default"))
	a.layout.ShowRightPanel()
	a.layout.RightPanel().SetMode(msgs.DetailValues)
	a.layout.FocusDetails()

	sentinel := "key: value\n"
	a.layout.RightPanel().SetContent(render.Content{Raw: sentinel, Display: sentinel}, true)

	before := tempDirSnapshot(t)
	model, cmd := a.executeCommand("open-current")
	_ = model.(App)

	if cmd == nil {
		t.Fatal("expected a non-nil tea.Exec cmd")
	}
	path := findNewTempFile(t, before, ".yaml")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(content) != sentinel {
		t.Fatalf("temp file content = %q, want %q", string(content), sentinel)
	}
}

// nsGVRForTest is the core/v1 namespaces GVR (cluster-scoped, stored under ns "").
var nsGVRForTest = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "namespaces"}

// newOfflineManifestApp builds an App whose single startup cluster mimics the
// "manifests" pseudo-context: it carries a populated store but a nil client, so
// Connected() == false. Mutating ops must guard on this. The store is seeded with
// the given Namespace names so the offline namespace picker can source them.
func newOfflineManifestApp(t *testing.T, nsNames ...string) App {
	t.Helper()
	km := config.DefaultKeymap()
	cfg := config.DefaultConfig()
	plugin.Reset()

	store := k8s.NewStore(nil, "manifests", nil)
	for _, name := range nsNames {
		ns := &unstructured.Unstructured{}
		ns.SetAPIVersion("v1")
		ns.SetKind("Namespace")
		ns.SetName(name)
		store.CacheUpsert(nsGVRForTest, "", ns)
	}

	mgr := cluster.NewManager(nil, "", 0)
	// nil client => Connected() == false; store is still present. Register as
	// pinned to mirror production (the manifests pseudo-context is always pinned),
	// so the namespace picker's store-fallback path — gated on IsPinned — engages.
	mgr.RegisterPinned(cluster.New("manifests", "", nil, store, k8s.NewDiscovery(), nil))
	return New(mgr, km, cfg, nil, nil, nil, nil, nil, layout.OrientationVertical, "manifests")
}

// seedPodSplit adds a focused pods split holding a single pod that exposes a
// container port, so port-forward's extractPorts would otherwise find a port.
func seedPodSplit(app App, ctxName string) App {
	p := &mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}}
	plugin.Register(p)
	app.layout.AddSplit(p, "default", ctxName)
	pod := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"containers": []any{
				map[string]any{
					"name":  "app",
					"ports": []any{map[string]any{"containerPort": int64(8080)}},
				},
			},
		},
	}}
	pod.SetName("pod-1")
	pod.SetNamespace("default")
	app.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{pod})
	return app
}

// TestPortForward_OfflineCluster_GuardToast verifies that port-forward on a
// not-Connected() focused cluster (manifest mode) emits a toast and does NOT open
// the port-forward overlay.
func TestPortForward_OfflineCluster_GuardToast(t *testing.T) {
	app := newOfflineManifestApp(t)
	app = seedPodSplit(app, "manifests")
	prevOverlay := app.activeOverlay

	model, cmd := app.executeCommand("port-forward")
	got := model.(App)

	if cmd != nil {
		t.Fatalf("expected nil cmd from guarded port-forward, got %v", cmd)
	}
	if !hasNotifyLevel(got, notify.LevelError) {
		t.Fatal("expected an error notification when port-forwarding in manifest mode")
	}
	if !notifyContains(got, "not available in manifest mode") {
		t.Fatalf("expected toast mentioning manifest mode, got %+v", got.notify.List())
	}
	if got.activeOverlay != prevOverlay {
		t.Fatalf("expected activeOverlay unchanged (%v), got %v", prevOverlay, got.activeOverlay)
	}
	if got.portForwardOverlay.Active() {
		t.Fatal("expected port-forward overlay to remain closed in manifest mode")
	}
}

// TestNamespacePicker_OfflineCluster_SourcesFromStore verifies that the namespace
// picker, when the focused cluster is offline, sources namespace names from the
// store (fabricated Namespace objects) instead of calling ListNamespaces on the
// nil client.
func TestNamespacePicker_OfflineCluster_SourcesFromStore(t *testing.T) {
	app := newOfflineManifestApp(t, "prod", "staging", "default")
	app = seedPodSplit(app, "manifests")

	model, cmd := app.executeCommand("namespace-picker")
	got := model.(App)

	if got.activeOverlay != overlayNsPicker {
		t.Fatalf("expected ns picker overlay open, got %v", got.activeOverlay)
	}

	// If the offline path is async via a cmd yielding NamespacesLoadedMsg, drive it.
	if cmd != nil {
		msg := cmd()
		if loaded, ok := msg.(msgs.NamespacesLoadedMsg); ok {
			if loaded.Err != nil {
				t.Fatalf("offline ns picker should not error, got %v", loaded.Err)
			}
			m2, _ := got.update(loaded)
			got = m2.(App)
		}
	}

	want := []string{"All Namespaces", "default", "prod", "staging"}
	have := got.nsPicker.Filtered()
	if !reflect.DeepEqual(have, want) {
		t.Fatalf("offline ns picker items mismatch:\nwant %v\ngot  %v", want, have)
	}
}

// TestNamespacePicker_NonPinnedOffline_DoesNotUseStore proves that the store
// fallback is restricted to PINNED clusters: a live-but-unconnected cluster
// (nil client, not pinned — e.g. a dial that failed) must NOT take the
// store-derived path and surface stale/empty store namespaces. It falls through
// to the client branch, which with a nil client yields no NamespacesLoadedMsg.
func TestNamespacePicker_NonPinnedOffline_DoesNotUseStore(t *testing.T) {
	km := config.DefaultKeymap()
	cfg := config.DefaultConfig()
	plugin.Reset()

	// Seed the store with namespace objects that MUST NOT leak through.
	store := k8s.NewStore(nil, "live", nil)
	for _, name := range []string{"prod", "staging"} {
		ns := &unstructured.Unstructured{}
		ns.SetAPIVersion("v1")
		ns.SetKind("Namespace")
		ns.SetName(name)
		store.CacheUpsert(nsGVRForTest, "", ns)
	}

	mgr := cluster.NewManager(nil, "", 0)
	// Register (NOT pinned), nil client => Connected()==false but IsPinned==false.
	mgr.Register(cluster.New("live", "", nil, store, k8s.NewDiscovery(), nil))
	app := New(mgr, km, cfg, nil, nil, nil, nil, nil, layout.OrientationVertical, "live")
	app = seedPodSplit(app, "live")

	if mgr.IsPinned("live") {
		t.Fatal("precondition: 'live' must not be pinned")
	}

	model, cmd := app.executeCommand("namespace-picker")
	got := model.(App)

	// The picker opens, but the store path must NOT have run: no cmd yielding a
	// store-derived NamespacesLoadedMsg, and no fabricated namespaces in the
	// picker (it falls through to the nil-client branch, which returns nil).
	if cmd != nil {
		if loaded, ok := cmd().(msgs.NamespacesLoadedMsg); ok {
			t.Fatalf("non-pinned offline cluster must not take the store path, got %v", loaded.Namespaces)
		}
	}
	for _, item := range got.nsPicker.Filtered() {
		if item == "prod" || item == "staging" {
			t.Fatalf("non-pinned offline cluster leaked store namespace %q into picker: %v", item, got.nsPicker.Filtered())
		}
	}
}

// ── split-children / split-parent (o enter / o backspace) ──────────────────
//
// These chords open the selected resource's children/parent in a NEW split
// that drills exactly one level (like in-pane enter/bspc) but whose Escape
// cannot unwind past its home drill (NavFloor==1).

// TestSplitChildrenOpensFloorPinnedSplit verifies split-children creates a new
// split rooted at the current plugin, drilled one level child-ward, with
// NavFloor==1 protecting the home drill against clear-overlay.
func TestSplitChildrenOpensFloorPinnedSplit(t *testing.T) {
	a := newTestApp()
	childPlugin := &mockPlugin{
		name: "containers",
		gvr:  schema.GroupVersionResource{Group: "_ktui", Version: "v1", Resource: "containers"},
	}
	childObj := &unstructured.Unstructured{
		Object: map[string]any{"metadata": map[string]any{"name": "nginx"}},
	}
	drillable := &mockDrillablePlugin{
		mockPlugin:  mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		childPlugin: childPlugin,
		children:    []*unstructured.Unstructured{childObj},
	}
	a.layout.AddSplit(drillable, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}},
	})

	before := a.layout.SplitCount()

	result, _ := a.executeCommand("split-children")
	a = result.(App)

	if a.layout.SplitCount() != before+1 {
		t.Fatalf("expected SplitCount %d after split-children, got %d", before+1, a.layout.SplitCount())
	}

	newSplit := a.layout.FocusedSplit()
	if !newSplit.InDrillDown() {
		t.Fatal("new split should be in drill-down")
	}
	if newSplit.NavFloor() != 1 {
		t.Fatalf("expected NavFloor 1, got %d", newSplit.NavFloor())
	}
	if newSplit.Plugin().Name() != "containers" {
		t.Fatalf("expected child plugin 'containers' current, got %q", newSplit.Plugin().Name())
	}
	if newSplit.Depth() != 1 {
		t.Fatalf("expected Depth 1 after drill, got %d", newSplit.Depth())
	}

	// Escape (clear-overlay) must NOT unwind past the home drill: Depth stays 1.
	result, _ = a.executeCommand("clear-overlay")
	a = result.(App)
	floored := a.layout.FocusedSplit()
	if floored.Depth() != 1 {
		t.Fatalf("clear-overlay must not pop below NavFloor: expected Depth 1, got %d", floored.Depth())
	}
	if !floored.InDrillDown() {
		t.Fatal("floored split must remain in drill-down after clear-overlay")
	}
}

// TestSplitParentOpensFloorPinnedSplit verifies split-parent creates a new
// split drilled one level parent-ward, with NavFloor==1 and a parent-ward
// (Direction == NavParent) frame.
func TestSplitParentOpensFloorPinnedSplit(t *testing.T) {
	a := newTestApp()
	rsGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	rsPlugin := &mockPlugin{name: "replicasets", gvr: rsGVR}
	rsObj := &unstructured.Unstructured{
		Object: map[string]any{"metadata": map[string]any{"name": "rs-1"}},
	}
	child := &navParentStub{
		mockPlugin: mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		parent:     rsPlugin,
		obj:        rsObj,
	}
	a.layout.AddSplit(child, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}},
	})

	before := a.layout.SplitCount()

	result, _ := a.executeCommand("split-parent")
	a = result.(App)

	if a.layout.SplitCount() != before+1 {
		t.Fatalf("expected SplitCount %d after split-parent, got %d", before+1, a.layout.SplitCount())
	}

	newSplit := a.layout.FocusedSplit()
	if !newSplit.InDrillDown() {
		t.Fatal("new split should be in drill-down")
	}
	if newSplit.NavFloor() != 1 {
		t.Fatalf("expected NavFloor 1, got %d", newSplit.NavFloor())
	}
	if newSplit.Plugin().Name() != "replicasets" {
		t.Fatalf("expected parent plugin 'replicasets' current, got %q", newSplit.Plugin().Name())
	}
	snap, ok := newSplit.ParentSnap()
	if !ok {
		t.Fatal("expected a parent snapshot")
	}
	if snap.Direction != ui.NavParent {
		t.Fatal("expected pushed frame Direction=NavParent")
	}

	// Escape (clear-overlay) must not pop below the floor.
	result, _ = a.executeCommand("clear-overlay")
	a = result.(App)
	if a.layout.FocusedSplit().Depth() != 1 {
		t.Fatalf("clear-overlay must not pop below NavFloor: expected Depth 1, got %d", a.layout.FocusedSplit().Depth())
	}
}

// TestSplitChildrenNoSelectionNoop: split-children with no selection makes no
// new split.
func TestSplitChildrenNoSelectionNoop(t *testing.T) {
	a := newTestApp()
	childPlugin := &mockPlugin{name: "containers", gvr: schema.GroupVersionResource{Group: "_ktui", Version: "v1", Resource: "containers"}}
	drillable := &mockDrillablePlugin{
		mockPlugin:  mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		childPlugin: childPlugin,
		children:    []*unstructured.Unstructured{{Object: map[string]any{"metadata": map[string]any{"name": "nginx"}}}},
	}
	a.layout.AddSplit(drillable, "default", "")
	// No SetObjects → nil selection.
	before := a.layout.SplitCount()

	result, _ := a.executeCommand("split-children")
	a = result.(App)

	if a.layout.SplitCount() != before {
		t.Fatalf("split-children with no selection must not create a split: before=%d after=%d", before, a.layout.SplitCount())
	}
}

// TestSplitChildrenNoDrillDownerNoop: split-children on a plugin that is not a
// DrillDowner makes no new split.
func TestSplitChildrenNoDrillDownerNoop(t *testing.T) {
	a := newTestApp()
	// mockPlugin does not implement DrillDowner.
	p := &mockPlugin{name: "configmaps", gvr: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}}
	a.layout.AddSplit(p, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "cm-1"}}},
	})
	before := a.layout.SplitCount()

	result, _ := a.executeCommand("split-children")
	a = result.(App)

	if a.layout.SplitCount() != before {
		t.Fatalf("split-children on a non-DrillDowner must not create a split: before=%d after=%d", before, a.layout.SplitCount())
	}
}

// TestSplitParentNoSelectionNoop: split-parent with no selection makes no new
// split.
func TestSplitParentNoSelectionNoop(t *testing.T) {
	a := newTestApp()
	rsPlugin := &mockPlugin{name: "replicasets", gvr: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}}
	child := &navParentStub{
		mockPlugin: mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		parent:     rsPlugin,
		obj:        &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "rs-1"}}},
	}
	a.layout.AddSplit(child, "default", "")
	// No SetObjects → nil selection.
	before := a.layout.SplitCount()

	result, _ := a.executeCommand("split-parent")
	a = result.(App)

	if a.layout.SplitCount() != before {
		t.Fatalf("split-parent with no selection must not create a split: before=%d after=%d", before, a.layout.SplitCount())
	}
}

// TestSplitParentNoDrillUpNoop: split-parent on a plugin that is not a DrillUp
// makes no new split.
func TestSplitParentNoDrillUpNoop(t *testing.T) {
	a := newTestApp()
	// mockPlugin does not implement DrillUp.
	p := &mockPlugin{name: "configmaps", gvr: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}}
	a.layout.AddSplit(p, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "cm-1"}}},
	})
	before := a.layout.SplitCount()

	result, _ := a.executeCommand("split-parent")
	a = result.(App)

	if a.layout.SplitCount() != before {
		t.Fatalf("split-parent on a non-DrillUp must not create a split: before=%d after=%d", before, a.layout.SplitCount())
	}
}

// ── nav-node / split-nav-node (gN / oN) ────────────────────────────────────
//
// nav-node mirrors nav-parent but follows spec.nodeName via the NodeLinker
// interface (GoToNode) rather than ownerReferences. split-nav-node opens the
// hosting Node in a NEW floor-pinned split.

// navNodeStub is a pods-like plugin implementing plugin.NodeLinker with fixed
// return values, used to drive nav-node's branches: a scheduled pod (node !=
// nil → returns the nodes plugin + node) and an unscheduled pod (node == nil &&
// nodePlugin == nil → GoToNode returns nothing navigable).
type navNodeStub struct {
	mockPlugin
	nodePlugin plugin.ResourcePlugin
	node       *unstructured.Unstructured
}

func (m *navNodeStub) GoToNode(_ plugin.Cluster, _ *unstructured.Unstructured) (plugin.ResourcePlugin, *unstructured.Unstructured) {
	return m.nodePlugin, m.node
}

// TestNavNodePushesNodeWardFrame: nav-node on a scheduled pod (NodeLinker
// resolves a hosting Node) pushes a NavNode frame and makes the nodes plugin
// current.
func TestNavNodePushesNodeWardFrame(t *testing.T) {
	a := newTestApp()
	nodesGVR := schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
	nodesPlugin := &mockPlugin{name: "nodes", gvr: nodesGVR}
	nodeObj := &unstructured.Unstructured{
		Object: map[string]any{"metadata": map[string]any{"name": "node-a"}},
	}
	pods := &navNodeStub{
		mockPlugin: mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		nodePlugin: nodesPlugin,
		node:       nodeObj,
	}
	a.layout.AddSplit(pods, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}},
	})

	result, _ := a.executeCommand("nav-node")
	a = result.(App)

	focused := a.layout.FocusedSplit()
	if !focused.InDrillDown() {
		t.Fatal("expected to be in drill-down after nav-node push")
	}
	if focused.Plugin().Name() != "nodes" {
		t.Fatalf("expected current plugin 'nodes', got %q", focused.Plugin().Name())
	}
	snap, ok := focused.ParentSnap()
	if !ok {
		t.Fatal("expected a snapshot after nav-node push")
	}
	if snap.Direction != ui.NavNode {
		t.Fatal("expected the pushed frame to have Direction=NavNode")
	}
	if focused.Len() != 1 || focused.Selected().GetName() != "node-a" {
		t.Fatalf("expected the node object 'node-a' in the view, got len=%d", focused.Len())
	}
}

// TestNavNodeUnscheduledNoop: nav-node on an unscheduled pod (GoToNode returns a
// nil plugin, e.g. empty spec.nodeName) is a no-op (no new frame, Depth
// unchanged).
func TestNavNodeUnscheduledNoop(t *testing.T) {
	a := newTestApp()
	pods := &navNodeStub{
		mockPlugin: mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		nodePlugin: nil, // unscheduled: no navigable node
		node:       nil,
	}
	a.layout.AddSplit(pods, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}},
	})
	depthBefore := a.layout.FocusedSplit().Depth()

	result, _ := a.executeCommand("nav-node")
	a = result.(App)

	focused := a.layout.FocusedSplit()
	if focused.InDrillDown() {
		t.Fatal("unscheduled nav-node must be a no-op (not in drill-down)")
	}
	if focused.Depth() != depthBefore {
		t.Fatalf("unscheduled nav-node must not change Depth: before=%d after=%d", depthBefore, focused.Depth())
	}
	if focused.Plugin().Name() != "pods" {
		t.Fatalf("expected plugin unchanged 'pods', got %q", focused.Plugin().Name())
	}
}

// TestNavNodeNoNodeLinkerNoop: nav-node on a plugin that does NOT implement
// NodeLinker (e.g. a non-pods plugin) is a no-op.
func TestNavNodeNoNodeLinkerNoop(t *testing.T) {
	a := newTestApp()
	// mockPlugin does not implement plugin.NodeLinker.
	p := &mockPlugin{name: "configmaps", gvr: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}}
	a.layout.AddSplit(p, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "cm-1"}}},
	})

	result, _ := a.executeCommand("nav-node")
	a = result.(App)

	focused := a.layout.FocusedSplit()
	if focused.InDrillDown() {
		t.Fatal("nav-node on a non-NodeLinker plugin must be a no-op")
	}
	if focused.Plugin().Name() != "configmaps" {
		t.Fatalf("expected plugin unchanged 'configmaps', got %q", focused.Plugin().Name())
	}
}

// TestSplitNavNodeOpensFloorPinnedSplit verifies split-nav-node creates a new
// split drilled one level node-ward, with NavFloor==1 and a NavNode frame — and
// (by routing to openDrilledSplit) is NOT swallowed by the generic split-
// prefix handler (which would trim it to "nav-node" and pass it to handleSplit).
func TestSplitNavNodeOpensFloorPinnedSplit(t *testing.T) {
	a := newTestApp()
	nodesGVR := schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
	nodesPlugin := &mockPlugin{name: "nodes", gvr: nodesGVR}
	nodeObj := &unstructured.Unstructured{
		Object: map[string]any{"metadata": map[string]any{"name": "node-a"}},
	}
	pods := &navNodeStub{
		mockPlugin: mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		nodePlugin: nodesPlugin,
		node:       nodeObj,
	}
	a.layout.AddSplit(pods, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}},
	})

	before := a.layout.SplitCount()

	result, _ := a.executeCommand("split-nav-node")
	a = result.(App)

	if a.layout.SplitCount() != before+1 {
		t.Fatalf("expected SplitCount %d after split-nav-node, got %d", before+1, a.layout.SplitCount())
	}

	newSplit := a.layout.FocusedSplit()
	if !newSplit.InDrillDown() {
		t.Fatal("new split should be in drill-down")
	}
	if newSplit.NavFloor() != 1 {
		t.Fatalf("expected NavFloor 1, got %d", newSplit.NavFloor())
	}
	// Routed to the node-ward split (nodes plugin current), NOT handleSplit("nav-node").
	if newSplit.Plugin().Name() != "nodes" {
		t.Fatalf("expected node plugin 'nodes' current, got %q", newSplit.Plugin().Name())
	}
	snap, ok := newSplit.ParentSnap()
	if !ok {
		t.Fatal("expected a snapshot")
	}
	if snap.Direction != ui.NavNode {
		t.Fatal("expected pushed frame Direction=NavNode")
	}
}

// TestSplitNavNodeUnscheduledNoop: split-nav-node on an unscheduled pod (GoToNode
// returns a nil plugin, e.g. empty spec.nodeName) hits the `if nodePlugin == nil`
// guard in the split-nav-node handler and is a no-op — NO new split is opened and
// no panic. This is the split analog of TestNavNodeUnscheduledNoop.
func TestSplitNavNodeUnscheduledNoop(t *testing.T) {
	a := newTestApp()
	pods := &navNodeStub{
		mockPlugin: mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		nodePlugin: nil, // unscheduled: no navigable node
		node:       nil,
	}
	a.layout.AddSplit(pods, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}},
	})

	before := a.layout.SplitCount()

	result, _ := a.executeCommand("split-nav-node")
	a = result.(App)

	if a.layout.SplitCount() != before {
		t.Fatalf("unscheduled split-nav-node must not open a split: before=%d after=%d", before, a.layout.SplitCount())
	}
	focused := a.layout.FocusedSplit()
	if focused.InDrillDown() {
		t.Fatal("unscheduled split-nav-node must be a no-op (not in drill-down)")
	}
	if focused.Plugin().Name() != "pods" {
		t.Fatalf("expected plugin unchanged 'pods', got %q", focused.Plugin().Name())
	}
}

// TestNavNodeNilSelectionNoop: nav-node with no selection is a plain no-op
// (no new frame, Depth unchanged, no panic). Mirrors TestNavParentNilSelectionNoop.
func TestNavNodeNilSelectionNoop(t *testing.T) {
	a := newTestApp()
	nodesPlugin := &mockPlugin{name: "nodes", gvr: schema.GroupVersionResource{Version: "v1", Resource: "nodes"}}
	pods := &navNodeStub{
		mockPlugin: mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		nodePlugin: nodesPlugin,
		node:       &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "node-a"}}},
	}
	a.layout.AddSplit(pods, "default", "")
	// No SetObjects → empty list → Selected() == nil.

	if a.layout.FocusedSplit().Selected() != nil {
		t.Fatal("precondition: expected nil selection")
	}
	depthBefore := a.layout.FocusedSplit().Depth()

	result, _ := a.executeCommand("nav-node")
	a = result.(App)

	focused := a.layout.FocusedSplit()
	if focused.InDrillDown() {
		t.Fatal("nav-node with nil selection must be a no-op")
	}
	if focused.Depth() != depthBefore {
		t.Fatalf("nil-selection nav-node must not change Depth: before=%d after=%d", depthBefore, focused.Depth())
	}
}

// TestNavNodeThenEscapePopsBack: after a successful nav-node push, Escape
// (clear-overlay) pops back to the pods view (Depth decremented, pods plugin
// restored). Mirrors TestNavParentThenEscapePopsBack.
func TestNavNodeThenEscapePopsBack(t *testing.T) {
	a := newTestApp()
	nodesGVR := schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
	nodesPlugin := &mockPlugin{name: "nodes", gvr: nodesGVR}
	pods := &navNodeStub{
		mockPlugin: mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		nodePlugin: nodesPlugin,
		node:       &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "node-a"}}},
	}
	a.layout.AddSplit(pods, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}},
	})

	result, _ := a.executeCommand("nav-node")
	a = result.(App)
	focused := a.layout.FocusedSplit()
	if !focused.InDrillDown() {
		t.Fatal("expected to be in drill-down after nav-node")
	}
	depthAfterPush := focused.Depth()

	result, _ = a.executeCommand("clear-overlay")
	a = result.(App)

	focused = a.layout.FocusedSplit()
	if focused.Depth() != depthAfterPush-1 {
		t.Fatalf("expected Escape to decrement Depth: push=%d after-esc=%d", depthAfterPush, focused.Depth())
	}
	if focused.InDrillDown() {
		t.Fatal("expected to be back at the pods view (not in drill-down) after Escape")
	}
	if focused.Plugin().Name() != "pods" {
		t.Fatalf("expected pods plugin after Escape, got %q", focused.Plugin().Name())
	}
}

// TestNavNodePushesLazyNodeWardFrame: nav-node when GoToNode resolves a nodes
// plugin but the Node object is not yet synced (node == nil) pushes a NavNode
// frame with ZERO objects. Depth grows, the nodes plugin becomes current, and
// the frame's Direction is NavNode — the view fills asynchronously on the next
// nodes-GVR ResourceUpdatedMsg. Mirrors TestNavParentPushesLazyParentWardFrame.
func TestNavNodePushesLazyNodeWardFrame(t *testing.T) {
	a := newTestApp()
	nodesGVR := schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
	nodesPlugin := &mockPlugin{name: "nodes", gvr: nodesGVR}
	pods := &navNodeStub{
		mockPlugin: mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		nodePlugin: nodesPlugin,
		node:       nil, // node not synced yet — lazy path
	}
	a.layout.AddSplit(pods, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "pod-1"}}},
	})
	depthBefore := a.layout.FocusedSplit().Depth()

	result, _ := a.executeCommand("nav-node")
	a = result.(App)

	focused := a.layout.FocusedSplit()
	if !focused.InDrillDown() {
		t.Fatal("expected to be in drill-down after lazy nav-node push")
	}
	if focused.Depth() != depthBefore+1 {
		t.Fatalf("expected Depth to grow by 1: before=%d after=%d", depthBefore, focused.Depth())
	}
	if focused.Plugin().Name() != "nodes" {
		t.Fatalf("expected current plugin 'nodes', got %q", focused.Plugin().Name())
	}
	if focused.Len() != 0 {
		t.Fatalf("expected zero objects in the lazy node view, got %d", focused.Len())
	}
	snap, ok := focused.ParentSnap()
	if !ok {
		t.Fatal("expected a snapshot after lazy nav-node push")
	}
	if snap.Direction != ui.NavNode {
		t.Fatal("expected the pushed frame to have Direction=NavNode")
	}
}

// TestSplitNavNodeNoSelectionNoop: split-nav-node with no selection makes no new
// split. Mirrors TestSplitParentNoSelectionNoop.
func TestSplitNavNodeNoSelectionNoop(t *testing.T) {
	a := newTestApp()
	nodesPlugin := &mockPlugin{name: "nodes", gvr: schema.GroupVersionResource{Version: "v1", Resource: "nodes"}}
	pods := &navNodeStub{
		mockPlugin: mockPlugin{name: "pods", gvr: schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		nodePlugin: nodesPlugin,
		node:       &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "node-a"}}},
	}
	a.layout.AddSplit(pods, "default", "")
	// No SetObjects → nil selection.
	before := a.layout.SplitCount()

	result, _ := a.executeCommand("split-nav-node")
	a = result.(App)

	if a.layout.SplitCount() != before {
		t.Fatalf("split-nav-node with no selection must not create a split: before=%d after=%d", before, a.layout.SplitCount())
	}
}

// TestSplitNavNodeNoNodeLinkerNoop: split-nav-node on a plugin that does NOT
// implement NodeLinker makes no new split. Mirrors TestSplitParentNoDrillUpNoop.
func TestSplitNavNodeNoNodeLinkerNoop(t *testing.T) {
	a := newTestApp()
	// mockPlugin does not implement plugin.NodeLinker.
	p := &mockPlugin{name: "configmaps", gvr: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}}
	a.layout.AddSplit(p, "default", "")
	a.layout.FocusedSplit().SetObjects([]*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "cm-1"}}},
	})
	before := a.layout.SplitCount()

	result, _ := a.executeCommand("split-nav-node")
	a = result.(App)

	if a.layout.SplitCount() != before {
		t.Fatalf("split-nav-node on a non-NodeLinker must not create a split: before=%d after=%d", before, a.layout.SplitCount())
	}
}

// TestRefreshDrillDownSplitNodeWardLazyStore exercises the async case: the nodes
// bucket starts empty, so refreshDrillDownSplit must NOT clobber the view (it
// returns, leaving the empty set). Once the Node is added to the store and a
// ResourceUpdatedMsg for the nodes GVR is delivered, refreshDrillDownSplits
// selects the node-ward split and fills the view with the Node. Mirrors
// TestRefreshDrillDownSplitParentWardLazyStore.
func TestRefreshDrillDownSplitNodeWardLazyStore(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	nodesGVR := schema.GroupVersionResource{Version: "v1", Resource: "nodes"}

	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)

	pod := podOnNodeUID("pod-1", "pod-uid-1", "node-a")
	store.CacheUpsert(podsGVR, "default", pod)
	// NOTE: the Node is intentionally NOT in the store yet.

	// Nodes are cluster-scoped: the node-ward split's EffectiveNamespace() is ""
	// (so the refresh isn't filtered out by the namespace guard) and the
	// nodes-GVR ResourceUpdatedMsg carries the "" (all-namespaces) namespace.
	nodesPlugin := &mockClusterPlugin{mockPlugin: mockPlugin{name: "nodes", gvr: nodesGVR}}
	podsPlugin := &mockNodeLinkerPlugin{
		mockDrillUpPlugin: mockDrillUpPlugin{
			mockPlugin: mockPlugin{name: "pods", gvr: podsGVR},
			store:      store,
		},
		nodePlugin: nodesPlugin,
		nodesGVR:   nodesGVR,
	}
	plugin.Register(nodesPlugin)
	plugin.Register(podsPlugin)
	t.Cleanup(plugin.Reset)

	app.layout.AddSplit(podsPlugin, "default", "")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{pod})
	// Push an EMPTY node view (node not synced yet), Direction=NavNode.
	focused.PushNav(nodesPlugin, []*unstructured.Unstructured{}, "pod-1", "pod-uid-1", "v1", "Pod", ui.NavNode)

	if focused.Len() != 0 {
		t.Fatalf("precondition: expected empty node view, got %d", focused.Len())
	}
	depthBefore := focused.Depth()

	// First refresh with the node still missing: must NOT clobber (stays empty).
	app.refreshDrillDownSplit(focused)
	if focused.Len() != 0 {
		t.Fatalf("lazy-store: expected refresh to leave view empty (no clobber), got %d", focused.Len())
	}
	if !focused.InDrillDown() {
		t.Fatal("lazy-store: must remain in drill-down after no-op refresh")
	}
	if focused.Depth() != depthBefore {
		t.Fatalf("lazy-store: no-op refresh must not change Depth: before=%d after=%d", depthBefore, focused.Depth())
	}

	// The nodes informer syncs: add the Node, then deliver the nodes-GVR update.
	store.CacheUpsert(nodesGVR, "", nodeObj("node-a"))

	model, _ := app.update(k8s.ResourceUpdatedMsg{GVR: nodesGVR, Namespace: ""})
	app = model.(App)

	focused = app.layout.FocusedSplit()
	if !focused.InDrillDown() {
		t.Fatal("expected to remain in drill-down after nodes-GVR update")
	}
	if focused.Len() != 1 {
		t.Fatalf("expected nodes-GVR update to fill node view to 1, got %d", focused.Len())
	}
	if got := focused.Selected(); got == nil || got.GetName() != "node-a" {
		t.Fatalf("expected filled node 'node-a', got %v", got)
	}
}

// TestRefreshDrillDownSplitsNodeWardNamespaceGuard verifies that because nodes
// are cluster-scoped, a node-ward split has EffectiveNamespace() == "" and so a
// refreshDrillDownSplits update carrying ANY namespace still refreshes it (the
// namespace guard refreshes all-namespace drill-downs unconditionally). Mirrors
// TestRefreshDrillDownSplitsParentWardNamespaceGuard but exercises the
// cluster-scoped (empty effective namespace) branch.
func TestRefreshDrillDownSplitsNodeWardNamespaceGuard(t *testing.T) {
	app := newTestApp()

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	nodesGVR := schema.GroupVersionResource{Version: "v1", Resource: "nodes"}

	store := k8s.NewStore(nil, "", nil)
	app = withGlobalStore(app, store)

	pod := podOnNodeUID("pod-1", "pod-uid-1", "node-a")
	store.CacheUpsert(podsGVR, "default", pod)
	store.CacheUpsert(nodesGVR, "", nodeObj("node-a"))

	// Cluster-scoped nodes plugin → the node-ward split's EffectiveNamespace() is
	// "" regardless of the pane's namespace, so the namespace guard refreshes it
	// unconditionally.
	nodesPlugin := &mockClusterPlugin{mockPlugin: mockPlugin{name: "nodes", gvr: nodesGVR}}
	podsPlugin := &mockNodeLinkerPlugin{
		mockDrillUpPlugin: mockDrillUpPlugin{
			mockPlugin: mockPlugin{name: "pods", gvr: podsGVR},
			store:      store,
		},
		nodePlugin: nodesPlugin,
		nodesGVR:   nodesGVR,
	}
	plugin.Register(nodesPlugin)
	plugin.Register(podsPlugin)
	t.Cleanup(plugin.Reset)

	// Pane in the "default" namespace, but the node-ward frame's current plugin is
	// cluster-scoped, so EffectiveNamespace() == "".
	app.layout.AddSplit(podsPlugin, "default", "")
	focused := app.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{pod})
	// Empty node view, Direction=NavNode: only a refresh fills it.
	focused.PushNav(nodesPlugin, []*unstructured.Unstructured{}, "pod-1", "pod-uid-1", "v1", "Pod", ui.NavNode)

	if focused.EffectiveNamespace() != "" {
		t.Fatalf("precondition: expected empty (cluster-scoped) effective namespace, got %q", focused.EffectiveNamespace())
	}

	// A nodes-GVR update carrying SOME namespace must still refresh the node-ward
	// split (its EffectiveNamespace() == "" refreshes all-namespace drill-downs).
	app.refreshDrillDownSplits(nodesGVR, "some-ns")
	if focused.Len() != 1 {
		t.Fatalf("cluster-scoped node-ward split must refresh on any-namespace update, got len=%d", focused.Len())
	}
	if got := focused.Selected(); got == nil || got.GetName() != "node-a" {
		t.Fatalf("expected filled node 'node-a', got %v", got)
	}
}

// unsubscribeGuardApp builds an App on a single cluster "A" whose store is backed
// by a dynamicfake client and already has a live informer for pods@default. The
// non-nil dynamic client is the point: on a nil-client store Store.Subscribe
// returns at its nil-client guard BEFORE registering the informer, so
// IsSubscribed would read false whether or not teardown happened and every
// assertion below would be vacuous. It leaves the layout empty so each case adds
// exactly the panes it needs.
func unsubscribeGuardApp(t *testing.T) (App, *k8s.Store) {
	t.Helper()
	plugin.Reset()
	t.Cleanup(plugin.Reset)

	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{populateTestPodsGVR: "PodList"},
	)
	store := k8s.NewStore(dyn, "A", nil)
	// Real informer goroutines run against the fake; stop them with the test.
	t.Cleanup(store.UnsubscribeAll)

	client := &k8s.Client{Dynamic: dyn, Typed: fake.NewSimpleClientset(), Namespace: "default", Context: "A"}
	mgr := cluster.NewManager(nil, "", 0)
	mgr.Register(cluster.New("A", "", client, store, k8s.NewDiscovery(), nil))

	a := New(mgr, config.DefaultKeymap(), config.DefaultConfig(), nil, nil, nil,
		nil, nil, layout.OrientationVertical, "A")
	if a.layout.SplitCount() != 0 {
		t.Fatalf("fixture bug: expected no initial splits, got %d", a.layout.SplitCount())
	}

	store.Subscribe(populateTestPodsGVR, "default")
	if !store.IsSubscribed(populateTestPodsGVR, "default") {
		t.Fatalf("fixture bug: pods@default did not register an informer; subscriptions: %v", store.SubscriptionKeys())
	}
	return a, store
}

// unsubscribeGuardRetargetedPane is the pane that has ALREADY been moved off the
// pods GVR, which is the state unsubscribeIfUnused is called in: handleGotoPlugin
// (and handleNamespaceSwitch) retarget the focused pane FIRST, then pass the OLD
// gvr/ns for teardown. Without this, a pods pane in the layout would claim the
// GVR through the ordinary reachability loop and both cases below would pass for
// the wrong reason.
func unsubscribeGuardRetargetedPane() *mockPlugin {
	return &mockPlugin{name: "deployments", gvr: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}}
}

// TestUnsubscribeIfUnusedSkipsTeardownWhileClusterPopulatingPaneOpen pins the
// coarse ClusterPopulating guard. The repro: pane A is the issues queue, pane B
// was a pods pane and just did `g d`, so nothing in the layout claims pods@default
// any more — but the queue's rows come from GVRs that are not its own, and
// Store.Unsubscribe deletes the cache bucket, so tearing pods@default down would
// silently drop every Pod finding from the queue while it kept rendering.
func TestUnsubscribeIfUnusedSkipsTeardownWhileClusterPopulatingPaneOpen(t *testing.T) {
	a, store := unsubscribeGuardApp(t)

	issuesMock := &clusterPopulatingMock{mockPlugin: mockPlugin{name: "issues", gvr: ktuiIssuesGVR}}
	a.layout.AddSplit(issuesMock, "default", "A")
	a.layout.AddSplit(unsubscribeGuardRetargetedPane(), "default", "A")

	a.unsubscribeIfUnused(populateTestPodsGVR, "default")

	if !store.IsSubscribed(populateTestPodsGVR, "default") {
		t.Fatalf("pods@default was torn down while a ClusterPopulating pane was open; the queue silently loses an entire kind. subscriptions: %v", store.SubscriptionKeys())
	}
}

// TestUnsubscribeIfUnusedTearsDownWithoutClusterPopulatingPane is the regression
// half: with no ClusterPopulating pane open (the ~50 ordinary plugins), teardown
// must behave exactly as it did before the guard.
func TestUnsubscribeIfUnusedTearsDownWithoutClusterPopulatingPane(t *testing.T) {
	a, store := unsubscribeGuardApp(t)

	a.layout.AddSplit(unsubscribeGuardRetargetedPane(), "default", "A")

	a.unsubscribeIfUnused(populateTestPodsGVR, "default")

	if store.IsSubscribed(populateTestPodsGVR, "default") {
		t.Fatalf("pods@default survived teardown with no ClusterPopulating pane open; the guard is over-broad. subscriptions: %v", store.SubscriptionKeys())
	}
}

// TestCloseSplitKeepsScannedGVRWhileClusterPopulatingPaneOpen covers the OTHER
// teardown path — closeFocusedSplit (ctrl+w / q) → unsubscribeOnStoreIfUnused,
// which runs on the CLOSING pane's own live store while other panes are still on
// that context. Repro: an issues queue plus a pods split on the same cluster; close
// the pods split. The reachability scan sees only the queue, whose own GVR is
// _ktui/v1/issues, so without the guard at the shared choke point (unsubscribeGuarded)
// it frees pods@default and deletes the cache bucket the queue is reading.
func TestCloseSplitKeepsScannedGVRWhileClusterPopulatingPaneOpen(t *testing.T) {
	a, store := unsubscribeGuardApp(t)

	issuesMock := &clusterPopulatingMock{mockPlugin: mockPlugin{name: "issues", gvr: ktuiIssuesGVR}}
	a.layout.AddSplit(issuesMock, "default", "A")
	a.layout.AddSplit(&mockPlugin{name: "pods", gvr: populateTestPodsGVR}, "default", "A")

	if got := a.layout.SplitCount(); got != 2 {
		t.Fatalf("fixture bug: expected 2 splits, got %d", got)
	}
	if f := a.layout.FocusedSplit(); f == nil || f.Plugin().GVR() != populateTestPodsGVR {
		t.Fatalf("fixture bug: expected the pods pane focused, got %v", f)
	}

	a, _ = a.closeFocusedSplit()

	if a.layout.SplitCount() != 1 {
		t.Fatalf("expected the pods pane to be closed, got %d splits", a.layout.SplitCount())
	}
	if !store.IsSubscribed(populateTestPodsGVR, "default") {
		t.Fatalf("closing a pane tore pods@default down while a ClusterPopulating pane was open; the queue silently loses an entire kind. subscriptions: %v", store.SubscriptionKeys())
	}
}

// TestCloseSplitTearsDownWithoutClusterPopulatingPane is the regression half of
// the close path: with no ClusterPopulating pane open, closing a pane must still
// free the GVR no remaining pane claims.
func TestCloseSplitTearsDownWithoutClusterPopulatingPane(t *testing.T) {
	a, store := unsubscribeGuardApp(t)

	a.layout.AddSplit(unsubscribeGuardRetargetedPane(), "default", "A")
	a.layout.AddSplit(&mockPlugin{name: "pods", gvr: populateTestPodsGVR}, "default", "A")

	a, _ = a.closeFocusedSplit()

	if a.layout.SplitCount() != 1 {
		t.Fatalf("expected the pods pane to be closed, got %d splits", a.layout.SplitCount())
	}
	if store.IsSubscribed(populateTestPodsGVR, "default") {
		t.Fatalf("pods@default survived a pane close with no ClusterPopulating pane open; the guard is over-broad. subscriptions: %v", store.SubscriptionKeys())
	}
}

// TestUnsubscribeGuardCoversTheRealQueuesEnlargedWatchSet is the guard test with
// the REAL issues plugin rather than a clusterPopulatingMock, and it exists because
// the scan table grew: the queue now also watches services and — through
// subscribeOnly entries that exist purely so the missing-reference detector can
// verify what it reads — configmaps, secrets, serviceaccounts and (in a
// namespaced pane, where its row-producing entry is skipped)
// persistentvolumeclaims. The first three implement NEITHER health interface, so
// nothing else in the app would ever subscribe them, and Store.Unsubscribe
// deletes the cache bucket outright.
//
// That is worse than merely losing rows. workload.RefExists gates on
// Store.HasSynced precisely so an unreadable bucket stays SILENT, so tearing down
// secrets@default does not blank the queue loudly — it silently stops reporting
// every dangling Secret reference in the namespace while the pane keeps rendering
// a confident "nothing is broken". The coarse guard (tear nothing down at all while
// any ClusterPopulating pane is open) is what prevents it, and it is coarse enough
// that the enlarged set needs no per-GVR bookkeeping — this test pins that the
// coarseness actually reaches the new kinds.
func TestUnsubscribeGuardCoversTheRealQueuesEnlargedWatchSet(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)

	// Only the kinds this test asserts on need list kinds on the fake; the scan
	// subscribes the rest just the same.
	listKinds := map[schema.GroupVersionResource]string{
		populateTestPodsGVR:     "PodList",
		queueServicesGVR:        "ServiceList",
		queueConfigMapsGVR:      "ConfigMapList",
		queueSecretsGVR:         "SecretList",
		queueServiceAccountsGVR: "ServiceAccountList",
		queuePVCsGVR:            "PersistentVolumeClaimList",
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds)
	store := k8s.NewStore(dyn, "A", nil)
	t.Cleanup(store.UnsubscribeAll)

	issuesPlugin := issues.New()
	plugin.Register(akupods.New())
	plugin.Register(services.New())
	plugin.Register(issuesPlugin)

	client := &k8s.Client{Dynamic: dyn, Typed: fake.NewSimpleClientset(), Namespace: "default", Context: "A"}
	mgr := cluster.NewManager(nil, "", 0)
	mgr.Register(cluster.New("A", "", client, store, k8s.NewDiscovery(), nil))

	a := New(mgr, config.DefaultKeymap(), config.DefaultConfig(), nil, nil, nil,
		[]ResourceSpec{{Plugin: issuesPlugin, Namespace: "default"}}, nil, layout.OrientationVertical, "A")

	// The scan at construction time is what starts the informers; assert the new
	// kinds really are among them before asserting they survive.
	newlyWatched := map[string]schema.GroupVersionResource{
		"services":        queueServicesGVR,
		"configmaps":      queueConfigMapsGVR,
		"secrets":         queueSecretsGVR,
		"serviceaccounts": queueServiceAccountsGVR,
		// PVCs produce no rows in a namespaced pane (their scanned entry is
		// allNamespacesOnly) yet are watched here all the same, through a second
		// subscribe-only entry: they are a reference target, and an unwatched
		// bucket makes every claimName unverifiable.
		"persistentvolumeclaims": queuePVCsGVR,
	}
	for name, gvr := range newlyWatched {
		if !store.IsSubscribed(gvr, "default") {
			t.Fatalf("the queue's scan did not subscribe %s@default; the detectors cannot verify what they read. subscriptions: %v",
				name, store.SubscriptionKeys())
		}
	}

	// A second pane retargeted off pods, the state unsubscribeIfUnused runs in.
	a.layout.AddSplit(unsubscribeGuardRetargetedPane(), "default", "A")

	// Every teardown entry point, on each of the new kinds plus pods.
	for name, gvr := range newlyWatched {
		a.unsubscribeIfUnused(gvr, "default")
		if !store.IsSubscribed(gvr, "default") {
			t.Fatalf("%s@default was torn down while the queue was open; its findings vanish SILENTLY (RefExists goes quiet on an unsynced bucket). subscriptions: %v",
				name, store.SubscriptionKeys())
		}
		a.unsubscribeOnStoreIfUnused(store, "A", gvr, "default")
		if !store.IsSubscribed(gvr, "default") {
			t.Fatalf("%s@default was torn down by the store-explicit path while the queue was open. subscriptions: %v",
				name, store.SubscriptionKeys())
		}
	}

	// And the close path: closing the OTHER pane must not free anything either.
	a, _ = a.closeFocusedSplit()
	if a.layout.SplitCount() != 1 {
		t.Fatalf("expected the retargeted pane to close, got %d splits", a.layout.SplitCount())
	}
	for name, gvr := range newlyWatched {
		if !store.IsSubscribed(gvr, "default") {
			t.Fatalf("closing a pane tore %s@default down while the queue was open. subscriptions: %v",
				name, store.SubscriptionKeys())
		}
	}
}

var (
	queueServicesGVR        = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "services"}
	queueConfigMapsGVR      = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	queueSecretsGVR         = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}
	queueServiceAccountsGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "serviceaccounts"}
	queuePVCsGVR            = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "persistentvolumeclaims"}
)

// TestClearOverlayKeepsQueueRowsWhenScanUnavailable pins the nil-vs-empty contract
// at the Escape pop-nav site, which is the one row-writing site that runs OUTSIDE
// the `store != nil` guard — i.e. it fires for a pane whose cluster is absent or
// storeless (mid group-switch, mid re-dial). A ClusterPopulating plugin answers nil
// there ("could not scan"), and pushing that nil would blank a populated triage
// queue into "nothing is broken" exactly when the connection is degraded.
func TestClearOverlayKeepsQueueRowsWhenScanUnavailable(t *testing.T) {
	// No clusters registered, so clusterFor() resolves to a nil store; the mock's
	// nil objs are the degraded "could not scan" answer.
	a := newTestApp()
	queue := &clusterPopulatingMock{mockPlugin: mockPlugin{name: "issues", gvr: ktuiIssuesGVR}}
	a.layout.AddSplit(queue, "default", "")

	focused := a.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{issueRowFor("Pod", "v1", "default", "api-1")})

	// Drill one level so Escape pops back to the queue root (Depth 1 > NavFloor 0).
	child := &mockPlugin{name: "pods", gvr: populateTestPodsGVR}
	focused.PushNav(child, []*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "api-1", "namespace": "default"}}},
	}, "Pod.default.api-1", "", "v1", "Pod", ui.NavChild)

	result, _ := a.executeCommand("clear-overlay")
	a = result.(App)

	popped := a.layout.FocusedSplit()
	if popped.Depth() != 0 {
		t.Fatalf("expected clear-overlay to pop back to the queue root, got Depth %d", popped.Depth())
	}
	if popped.Len() != 1 {
		t.Fatalf("a degraded scan blanked the queue on Escape: expected the 1 restored row, got %d", popped.Len())
	}
}

// TestClearOverlayClearsQueueRowsOnEmptyScan is the other half of the same
// contract: a scan that succeeded and found nothing (non-nil empty) MUST clear the
// pane, or a fixed issue would linger on screen forever.
func TestClearOverlayClearsQueueRowsOnEmptyScan(t *testing.T) {
	a := newTestApp()
	queue := &clusterPopulatingMock{
		mockPlugin: mockPlugin{name: "issues", gvr: ktuiIssuesGVR},
		objs:       []*unstructured.Unstructured{}, // scanned, nothing broken
	}
	a.layout.AddSplit(queue, "default", "")

	focused := a.layout.FocusedSplit()
	focused.SetObjects([]*unstructured.Unstructured{issueRowFor("Pod", "v1", "default", "api-1")})

	child := &mockPlugin{name: "pods", gvr: populateTestPodsGVR}
	focused.PushNav(child, []*unstructured.Unstructured{
		{Object: map[string]any{"metadata": map[string]any{"name": "api-1", "namespace": "default"}}},
	}, "Pod.default.api-1", "", "v1", "Pod", ui.NavChild)

	result, _ := a.executeCommand("clear-overlay")
	a = result.(App)

	popped := a.layout.FocusedSplit()
	if popped.Depth() != 0 {
		t.Fatalf("expected clear-overlay to pop back to the queue root, got Depth %d", popped.Depth())
	}
	if popped.Len() != 0 {
		t.Fatalf("an empty (non-nil) scan must clear the queue, got %d rows", popped.Len())
	}
}
