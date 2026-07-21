package k8s

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"

	tea "charm.land/bubbletea/v2"
	"github.com/aohoyd/aku/internal/editor"
	"github.com/aohoyd/aku/internal/msgs"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	sigsyaml "sigs.k8s.io/yaml"
)

// marshalForEdit produces clean YAML from an Unstructured object,
// stripping managedFields. The original object is not mutated.
func marshalForEdit(obj *unstructured.Unstructured) ([]byte, error) {
	clean := obj.DeepCopy()
	if md, ok := clean.Object["metadata"].(map[string]any); ok {
		delete(md, "managedFields")
	}
	return sigsyaml.Marshal(clean.Object)
}

// editCommand implements tea.ExecCommand for the edit-retry loop.
type editCommand struct {
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer

	obj           *unstructured.Unstructured
	gvr           schema.GroupVersionResource
	clusterScoped bool
	dynClient     dynamic.Interface
}

func (e *editCommand) SetStdin(r io.Reader)  { e.stdin = r }
func (e *editCommand) SetStdout(w io.Writer) { e.stdout = w }
func (e *editCommand) SetStderr(w io.Writer) { e.stderr = w }

// Run marshals the resource and delegates the edit-retry loop to the shared
// editor.Loop engine, with apply as the per-resource hook. Returns nil on
// success or cancel, error only for unrecoverable failures. Built here, not
// at construction: bubbletea sets stdio after EditCmd creates the command.
func (e *editCommand) Run() error {
	yamlBytes, err := marshalForEdit(e.obj)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	loop := &editor.Loop{
		Stdin:   e.stdin,
		Stdout:  e.stdout,
		Stderr:  e.stderr,
		Initial: string(yamlBytes),
		Apply:   e.apply,
	}
	return loop.Run()
}

// apply parses the edited buffer and updates the resource, bounding every API
// call with editor.ApplyTimeout. On a parse or generic API error the user's
// edits come back as the retry content; on conflict the latest server version
// does instead — the stale resourceVersion in the buffer can never win.
func (e *editCommand) apply(cleaned string) (string, error) {
	var newObj unstructured.Unstructured
	if err := sigsyaml.Unmarshal([]byte(cleaned), &newObj.Object); err != nil {
		return cleaned, err
	}

	var res dynamic.ResourceInterface
	if e.clusterScoped {
		res = e.dynClient.Resource(e.gvr)
	} else {
		ns := cmp.Or(newObj.GetNamespace(), e.obj.GetNamespace())
		res = e.dynClient.Resource(e.gvr).Namespace(ns)
	}

	// The terminal is released to us during exec, so a status line keeps a
	// slow apply from looking like a dead terminal.
	fmt.Fprintf(e.stdout, "applying %s...\n", newObj.GetName())
	ctx, cancel := context.WithTimeout(context.Background(), editor.ApplyTimeout)
	defer cancel()
	_, err := res.Update(ctx, &newObj, metav1.UpdateOptions{})
	if err == nil {
		return "", nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("request timed out after %s waiting for the API server: %w", editor.ApplyTimeout, err)
	}
	if apierrors.IsConflict(err) {
		if freshYAML, ok := e.refetchLatest(); ok {
			return freshYAML, err
		}
	}
	return cleaned, err
}

// refetchLatest re-reads the current server version after a 409 conflict and
// returns it as clean YAML, so the retry buffer presents the value the stale
// resourceVersion in the user's buffer lost to. ok is false when the fetch or
// marshal fails, in which case the caller falls back to the user's buffer. Like
// apply's Update, the Get is bounded by editor.ApplyTimeout.
func (e *editCommand) refetchLatest() (string, bool) {
	var res dynamic.ResourceInterface
	if e.clusterScoped {
		res = e.dynClient.Resource(e.gvr)
	} else {
		res = e.dynClient.Resource(e.gvr).Namespace(e.obj.GetNamespace())
	}
	ctx, cancel := context.WithTimeout(context.Background(), editor.ApplyTimeout)
	defer cancel()
	latest, err := res.Get(ctx, e.obj.GetName(), metav1.GetOptions{})
	if err != nil {
		return "", false
	}
	freshYAML, err := marshalForEdit(latest)
	if err != nil {
		return "", false
	}
	return string(freshYAML), true
}

// EditCmd returns a tea.Cmd that suspends the TUI and opens the resource
// in an external editor with a retry loop on errors.
func EditCmd(dynClient dynamic.Interface, gvr schema.GroupVersionResource,
	clusterScoped bool, obj *unstructured.Unstructured) tea.Cmd {
	ec := &editCommand{
		obj:           obj,
		gvr:           gvr,
		clusterScoped: clusterScoped,
		dynClient:     dynClient,
	}
	return tea.Exec(ec, func(err error) tea.Msg {
		if err != nil {
			return msgs.ActionResultMsg{Err: err}
		}
		return msgs.ActionResultMsg{ActionID: "edit:" + obj.GetName()}
	})
}
