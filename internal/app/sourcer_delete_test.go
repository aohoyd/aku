package app

import (
	"context"
	"strings"
	"testing"

	"github.com/aohoyd/aku/internal/k8s"
	"github.com/aohoyd/aku/internal/msgs"
	"github.com/aohoyd/aku/internal/notify"
	"github.com/aohoyd/aku/internal/plugin"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// sourcerPlugin is a synthetic pane plugin whose rows proxy real objects, the
// shape of the `all` table: `_gvr` names the owning kind and `_source` carries
// the object. Source resolves through the registry exactly as the real one does.
type sourcerPlugin struct {
	mockPlugin
}

var _ plugin.Sourcer = (*sourcerPlugin)(nil)

func (s *sourcerPlugin) Source(obj *unstructured.Unstructured) (plugin.ResourcePlugin, *unstructured.Unstructured, bool) {
	enc, _, _ := unstructured.NestedString(obj.Object, "_gvr")
	parts := strings.Split(enc, "/")
	if len(parts) != 3 {
		return nil, nil, false
	}
	src, ok := plugin.ByGVR(schema.GroupVersionResource{Group: parts[0], Version: parts[1], Resource: parts[2]})
	if !ok {
		return nil, nil, false
	}
	raw, ok := obj.Object["_source"].(map[string]any)
	if !ok || len(raw) == 0 {
		return nil, nil, false
	}
	return src, &unstructured.Unstructured{Object: raw}, true
}

var (
	sourcerTestPodsGVR        = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	sourcerTestDeploymentsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	sourcerTestAllGVR         = schema.GroupVersionResource{Group: "_ktui", Version: "v1", Resource: "all"}
)

func makeDeploymentObj(name, ns string) *unstructured.Unstructured {
	o := &unstructured.Unstructured{}
	o.SetAPIVersion("apps/v1")
	o.SetKind("Deployment")
	o.SetName(name)
	o.SetNamespace(ns)
	return o
}

// proxyRow wraps obj the way the `all` table does: a synthetic row named
// <kind>.<ns>.<name> carrying `_gvr` and `_source`.
func proxyRow(gvr schema.GroupVersionResource, obj *unstructured.Unstructured) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{
			"name":      strings.ToLower(obj.GetKind()) + "." + obj.GetNamespace() + "." + obj.GetName(),
			"namespace": obj.GetNamespace(),
			"uid":       string(obj.GetUID()), // selection is uid-keyed
		},
		"_gvr":    gvr.Group + "/" + gvr.Version + "/" + gvr.Resource,
		"_source": obj.Object,
	}}
}

// sourcerApp builds an App focused on a sourcer pane over a fake dynamic client
// seeded with pod "api" and deployment "web" in "default", returning the two
// proxy rows in that order.
func sourcerApp(t *testing.T) (App, *dynamicfake.FakeDynamicClient, []*unstructured.Unstructured) {
	t.Helper()
	pod := makePodObj("api", "default")
	pod.SetUID("uid-pod-api")
	dep := makeDeploymentObj("web", "default")
	dep.SetUID("uid-dep-web")
	fakeDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		sourcerTestPodsGVR:        "PodList",
		sourcerTestDeploymentsGVR: "DeploymentList",
	}, pod, dep)
	app := newAppWithClient(&k8s.Client{Dynamic: fakeDyn, Namespace: "default"})

	plugin.Register(&mockPlugin{name: "pods", gvr: sourcerTestPodsGVR})
	plugin.Register(&mockPlugin{name: "deployments", gvr: sourcerTestDeploymentsGVR})
	all := &sourcerPlugin{mockPlugin{name: "all", gvr: sourcerTestAllGVR}}
	plugin.Register(all)
	app.layout.AddSplit(all, "default", "")

	rows := []*unstructured.Unstructured{proxyRow(sourcerTestPodsGVR, pod), proxyRow(sourcerTestDeploymentsGVR, dep)}
	app.layout.FocusedSplit().SetObjects(rows)
	return app, fakeDyn, rows
}

func exists(t *testing.T, dyn *dynamicfake.FakeDynamicClient, gvr schema.GroupVersionResource, ns, name string) bool {
	t.Helper()
	_, err := dyn.Resource(gvr).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
	return err == nil
}

// A mixed selection on a Sourcer pane deletes each row against ITS OWN kind's
// GVR — never against the synthetic `_ktui` GVR the pane is titled with.
func TestExecuteDelete_SourcerPaneDeletesProxiedObjectsPerKind(t *testing.T) {
	app, dyn, rows := sourcerApp(t)

	model, cmd := app.executeDelete(rows, false)
	if cmd == nil {
		t.Fatal("expected a delete cmd, got nil")
	}
	res, ok := cmd().(msgs.ActionResultMsg)
	if !ok || res.Err != nil {
		t.Fatalf("delete result = %#v, want success", res)
	}
	if res.ActionID != "delete:2-resources" {
		t.Errorf("ActionID = %q, want delete:2-resources", res.ActionID)
	}
	if exists(t, dyn, sourcerTestPodsGVR, "default", "api") {
		t.Error("pod api still exists after delete")
	}
	if exists(t, dyn, sourcerTestDeploymentsGVR, "default", "web") {
		t.Error("deployment web still exists after delete")
	}
	if got := model.(App); len(got.notify.List()) != 0 {
		t.Errorf("unexpected notifications: %v", got.notify.List())
	}
}

// A row with no resolvable source is DROPPED from the batch; the rest proceed,
// and the count reflects what was actually issued.
func TestExecuteDelete_SourcerPaneSkipsRowsWithoutSource(t *testing.T) {
	app, dyn, rows := sourcerApp(t)
	malformed := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "junk"}}}

	_, cmd := app.executeDelete([]*unstructured.Unstructured{rows[0], malformed}, false)
	if cmd == nil {
		t.Fatal("expected a delete cmd, got nil")
	}
	res := cmd().(msgs.ActionResultMsg)
	if res.Err != nil || res.ActionID != "delete:api" {
		t.Fatalf("result = %#v, want delete:api with no error", res)
	}
	if exists(t, dyn, sourcerTestPodsGVR, "default", "api") {
		t.Error("pod api still exists after delete")
	}
	if !exists(t, dyn, sourcerTestDeploymentsGVR, "default", "web") {
		t.Error("deployment web was deleted but was not a target")
	}
}

// Nothing resolvable: no request is made and the user is told why, instead of
// a request against `_ktui/v1/all` failing with an opaque API error.
func TestExecuteDelete_SourcerPaneAllRowsUnresolvable(t *testing.T) {
	app, _, _ := sourcerApp(t)
	malformed := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "junk"}}}

	model, cmd := app.executeDelete([]*unstructured.Unstructured{malformed}, false)
	if cmd != nil {
		t.Fatal("expected nil cmd when no row resolves")
	}
	msgsList := model.(App).notify.List()
	if len(msgsList) != 1 || msgsList[0].Level != notify.LevelError || !strings.Contains(msgsList[0].Text, "no source object") {
		t.Fatalf("notifications = %v, want one error about no source object", msgsList)
	}
}

// The confirm prompt names the REAL resource, singular and bulk, so the user
// is asked "Delete deployments default/web?" and not
// "Delete all default/deployment.default.web?".
func TestDeleteCommand_SourcerPaneConfirmMessageNamesSource(t *testing.T) {
	app, _, _ := sourcerApp(t)

	// SetObjects sorts by row name, so the cursor sits on deployment.default.web.
	model, _ := app.executeCommand("delete")
	got := model.(App)
	if got.activeOverlay != overlayConfirm {
		t.Fatalf("activeOverlay = %v, want confirm", got.activeOverlay)
	}
	if msg := got.confirmDialog.Message(); msg != "Delete deployments default/web?" {
		t.Errorf("single confirm = %q", msg)
	}

	app.layout.FocusedSplit().SelectAll()
	model, _ = app.executeCommand("delete")
	got = model.(App)
	want := "Delete 2 resources?\n\n  deployments default/web\n  pods default/api"
	if msg := got.confirmDialog.Message(); msg != want {
		t.Errorf("bulk confirm = %q, want %q", msg, want)
	}
	if len(got.pendingDelete) != 2 {
		t.Errorf("pendingDelete has %d rows, want 2", len(got.pendingDelete))
	}
}
