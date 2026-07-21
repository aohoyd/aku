package k8s

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aohoyd/aku/internal/editor"
	"github.com/aohoyd/aku/internal/editor/editortest"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestEditRunConflictRefetch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	obj := editTestObj()

	// The "latest" version on the server after an external change.
	latestObj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":            "test",
			"namespace":       "default",
			"resourceVersion": "456",
		},
		"data": map[string]any{"key": "externally-changed"},
	}}

	client := dynamicfake.NewSimpleDynamicClient(k8sruntime.NewScheme(), latestObj)
	// Make Update fail with 409 Conflict.
	client.PrependReactor("update", "*", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, apierrors.NewConflict(
			schema.GroupResource{Resource: "configmaps"}, "test",
			fmt.Errorf("the object has been modified"),
		)
	})

	content := runEditRetryOnce(t, client, obj, `apiVersion: v1
kind: ConfigMap
metadata:
  name: test
  namespace: default
  resourceVersion: "123"
data:
  key: modified`)

	if !strings.Contains(content, "externally-changed") {
		t.Errorf("expected retry content to contain re-fetched value 'externally-changed', got:\n%s", content)
	}
	if !strings.Contains(content, "resourceVersion: \"456\"") {
		t.Errorf("expected retry content to contain new resourceVersion '456', got:\n%s", content)
	}
}

// editTestObj returns the ConfigMap fixture shared by the retry-loop tests.
func editTestObj() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":            "test",
			"namespace":       "default",
			"resourceVersion": "123",
		},
		"data": map[string]any{"key": "value"},
	}}
}

// runEditRetryOnce runs the edit loop with an editor that writes
// modifiedContent on the first call and saves the retry buffer unchanged on
// the second (cancel), returning the retry buffer the editor saw.
func runEditRetryOnce(t *testing.T, client dynamic.Interface, obj *unstructured.Unstructured, modifiedContent string) string {
	t.Helper()
	counterPath := filepath.Join(t.TempDir(), "counter")
	retryContentPath := filepath.Join(t.TempDir(), "retry_content")
	editorScript := editortest.WriteCapturingScript(t, counterPath, modifiedContent, retryContentPath)
	t.Setenv("EDITOR", editorScript)

	ec := &editCommand{
		obj:       obj,
		gvr:       schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
		dynClient: client,
		stdin:     os.Stdin,
		stdout:    os.Stdout,
		stderr:    os.Stderr,
	}

	if err := ec.Run(); err != nil {
		t.Fatalf("expected nil (cancel), got: %v", err)
	}
	countBytes, _ := os.ReadFile(counterPath)
	if string(countBytes) != "2" {
		t.Fatalf("expected editor to be called 2 times, got %s", countBytes)
	}
	retryContent, err := os.ReadFile(retryContentPath)
	if err != nil {
		t.Fatalf("failed to read retry content: %v", err)
	}
	return string(retryContent)
}

// ctxCapturingClient wraps a dynamic.Interface and records the context handed
// to Update and Get. dynamicfake's reactors never see the request context, so
// this is the only seam that can prove apply() bounds every API call with a
// deadline — a regression back to context.Background() would silently drop it.
type ctxCapturingClient struct {
	dynamic.Interface
	updateCtx context.Context
	getCtx    context.Context
}

func (c *ctxCapturingClient) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return &ctxCapturingNamespaceable{NamespaceableResourceInterface: c.Interface.Resource(gvr), parent: c}
}

type ctxCapturingNamespaceable struct {
	dynamic.NamespaceableResourceInterface
	parent *ctxCapturingClient
}

func (n *ctxCapturingNamespaceable) Namespace(ns string) dynamic.ResourceInterface {
	return &ctxCapturingResource{ResourceInterface: n.NamespaceableResourceInterface.Namespace(ns), parent: n.parent}
}

type ctxCapturingResource struct {
	dynamic.ResourceInterface
	parent *ctxCapturingClient
}

func (r *ctxCapturingResource) Update(ctx context.Context, obj *unstructured.Unstructured, opts metav1.UpdateOptions, subresources ...string) (*unstructured.Unstructured, error) {
	r.parent.updateCtx = ctx
	return r.ResourceInterface.Update(ctx, obj, opts, subresources...)
}

func (r *ctxCapturingResource) Get(ctx context.Context, name string, opts metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
	r.parent.getCtx = ctx
	return r.ResourceInterface.Get(ctx, name, opts, subresources...)
}

// TestEditRunApplyBoundsCallsWithDeadline proves apply() bounds both the Update
// and the conflict-path Get with editor.ApplyTimeout. The fake client's
// reactors can't observe the request context, so this captures it through a
// wrapper; a regression reverting apply() to context.Background() (no deadline)
// would fail here even though every reactor-based test would still pass.
func TestEditRunApplyBoundsCallsWithDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	obj := editTestObj()
	fake := dynamicfake.NewSimpleDynamicClient(k8sruntime.NewScheme(), obj)
	// 409 so apply() also runs the conflict-path Get, letting us assert both
	// the Update and Get contexts carry the deadline.
	fake.PrependReactor("update", "*", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, apierrors.NewConflict(
			schema.GroupResource{Resource: "configmaps"}, "test",
			fmt.Errorf("the object has been modified"),
		)
	})
	client := &ctxCapturingClient{Interface: fake}

	before := time.Now()
	runEditRetryOnce(t, client, obj, `apiVersion: v1
kind: ConfigMap
metadata:
  name: test
  namespace: default
  resourceVersion: "123"
data:
  key: modified`)
	after := time.Now()

	assertDeadline := func(ctx context.Context, name string) {
		t.Helper()
		if ctx == nil {
			t.Fatalf("%s: apply() passed no context", name)
		}
		dl, ok := ctx.Deadline()
		if !ok {
			t.Fatalf("%s: expected a deadline (regression to context.Background()?)", name)
		}
		// The deadline is set to (call time)+ApplyTimeout, and the call ran
		// somewhere between before and after, so it must land in that window.
		lo := before.Add(editor.ApplyTimeout)
		hi := after.Add(editor.ApplyTimeout)
		if dl.Before(lo) || dl.After(hi) {
			t.Errorf("%s: deadline %v not within [%v, %v] (want ~now+%v)", name, dl, lo, hi, editor.ApplyTimeout)
		}
	}
	assertDeadline(client.updateCtx, "Update")
	assertDeadline(client.getCtx, "Get")
}

func TestEditRunAPIErrorPreservesUserEdits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	obj := editTestObj()
	client := dynamicfake.NewSimpleDynamicClient(k8sruntime.NewScheme(), obj)
	client.PrependReactor("update", "*", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, fmt.Errorf("validation error: field is invalid")
	})

	content := runEditRetryOnce(t, client, obj, `apiVersion: v1
kind: ConfigMap
metadata:
  name: test
  namespace: default
  resourceVersion: "123"
data:
  key: modified`)

	if !strings.Contains(content, "key: modified") {
		t.Errorf("expected retry content to preserve the user's edit 'key: modified', got:\n%s", content)
	}
	if !strings.Contains(content, "# Error from server:") {
		t.Errorf("expected retry content to contain the error comment, got:\n%s", content)
	}
	if !strings.Contains(content, "validation error: field is invalid") {
		t.Errorf("expected retry content to contain the server error, got:\n%s", content)
	}
}

func TestEditRunParseErrorPreservesUserEdits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	obj := editTestObj()
	client := dynamicfake.NewSimpleDynamicClient(k8sruntime.NewScheme(), obj)

	content := runEditRetryOnce(t, client, obj, "key: [unclosed")

	if !strings.Contains(content, "key: [unclosed") {
		t.Errorf("expected retry content to preserve the user's invalid YAML, got:\n%s", content)
	}
	if !strings.Contains(content, "# Error from server:") {
		t.Errorf("expected retry content to contain the error comment, got:\n%s", content)
	}
}

func TestEditRunTimeoutMessage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	obj := editTestObj()
	client := dynamicfake.NewSimpleDynamicClient(k8sruntime.NewScheme(), obj)
	client.PrependReactor("update", "*", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, context.DeadlineExceeded
	})

	content := runEditRetryOnce(t, client, obj, `apiVersion: v1
kind: ConfigMap
metadata:
  name: test
  namespace: default
  resourceVersion: "123"
data:
  key: modified`)

	if !strings.Contains(content, "timed out after 10s") {
		t.Errorf("expected retry content to contain the timeout message, got:\n%s", content)
	}
	if !strings.Contains(content, "key: modified") {
		t.Errorf("expected retry content to preserve the user's edit after timeout, got:\n%s", content)
	}
}

// TestEditRunNamespacedUpdate drives editCommand through the ordinary
// namespaced apply path (clusterScoped: false) to a successful update. Unlike
// the cluster-scoped test it exercises the namespace-resolution branch in
// apply() (ns := cmp.Or(newObj.GetNamespace(), e.obj.GetNamespace()) and
// .Namespace(ns)): the edit must land in the object's namespace, verified by
// re-fetching from that namespace via the fake client's tracker.
func TestEditRunNamespacedUpdate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	obj := editTestObj() // ConfigMap "test" in namespace "default".
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	client := dynamicfake.NewSimpleDynamicClient(k8sruntime.NewScheme(), obj)

	// A successful apply exits after the first editor round, so the
	// non-capturing script (edit once, then no-op) is enough.
	counterPath := filepath.Join(t.TempDir(), "counter")
	t.Setenv("EDITOR", editortest.WriteScript(t, counterPath, `apiVersion: v1
kind: ConfigMap
metadata:
  name: test
  namespace: default
  resourceVersion: "123"
data:
  key: modified`))

	ec := &editCommand{
		obj:       obj,
		gvr:       gvr,
		dynClient: client,
		stdin:     os.Stdin,
		stdout:    os.Stdout,
		stderr:    os.Stderr,
	}

	if err := ec.Run(); err != nil {
		t.Fatalf("expected nil (success), got: %v", err)
	}

	countBytes, _ := os.ReadFile(counterPath)
	if string(countBytes) != "1" {
		t.Fatalf("expected editor to be called once, got %s", countBytes)
	}

	// Re-fetch from the "default" namespace: a hit with the edited value proves
	// apply() resolved the namespace and issued the Update under .Namespace("default").
	got, err := client.Resource(gvr).Namespace("default").Get(t.Context(), "test", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to re-fetch configmap from namespace 'default' after update: %v", err)
	}
	data, _ := got.Object["data"].(map[string]any)
	if data["key"] != "modified" {
		t.Errorf("expected namespaced update to set data.key=modified in namespace 'default', got %v", data["key"])
	}
}

// TestEditRunClusterScopedUpdate drives editCommand with clusterScoped: true (a
// Node, which has no namespace) through a successful update, exercising the
// cluster-scoped Update path — apply() must call Resource(gvr) without a
// Namespace and the edit must land.
func TestEditRunClusterScopedUpdate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	node := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata": map[string]any{
			"name":            "node-1",
			"resourceVersion": "100",
		},
		"spec": map[string]any{"unschedulable": false},
	}}

	gvr := schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
	client := dynamicfake.NewSimpleDynamicClient(k8sruntime.NewScheme(), node)

	// A successful apply exits after the first editor round, so the
	// non-capturing script (edit once, then no-op) is enough.
	counterPath := filepath.Join(t.TempDir(), "counter")
	t.Setenv("EDITOR", editortest.WriteScript(t, counterPath, `apiVersion: v1
kind: Node
metadata:
  name: node-1
  resourceVersion: "100"
spec:
  unschedulable: true`))

	ec := &editCommand{
		obj:           node,
		gvr:           gvr,
		clusterScoped: true,
		dynClient:     client,
		stdin:         os.Stdin,
		stdout:        os.Stdout,
		stderr:        os.Stderr,
	}

	if err := ec.Run(); err != nil {
		t.Fatalf("expected nil (success), got: %v", err)
	}

	countBytes, _ := os.ReadFile(counterPath)
	if string(countBytes) != "1" {
		t.Fatalf("expected editor to be called once, got %s", countBytes)
	}

	got, err := client.Resource(gvr).Get(t.Context(), "node-1", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to re-fetch node after update: %v", err)
	}
	spec, _ := got.Object["spec"].(map[string]any)
	if spec["unschedulable"] != true {
		t.Errorf("expected cluster-scoped update to set unschedulable=true, got %v", spec["unschedulable"])
	}
}
