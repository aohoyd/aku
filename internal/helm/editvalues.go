package helm

import (
	"context"
	"errors"
	"fmt"
	"io"

	tea "charm.land/bubbletea/v2"
	"github.com/aohoyd/aku/internal/editor"
	"github.com/aohoyd/aku/internal/msgs"
	sigsyaml "sigs.k8s.io/yaml"
)

// marshalValues serialises a Helm values map to YAML for the $EDITOR buffer,
// returning a friendly placeholder comment for the empty case so the editor
// does not show `null` or `{}` for releases without user-supplied values.
func marshalValues(values map[string]any) ([]byte, error) {
	if len(values) == 0 {
		return []byte("# No user-supplied values\n"), nil
	}
	return sigsyaml.Marshal(values)
}

type editValuesCommand struct {
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer

	helmClient  Client
	releaseName string
	namespace   string
}

func (e *editValuesCommand) SetStdin(r io.Reader)  { e.stdin = r }
func (e *editValuesCommand) SetStdout(w io.Writer) { e.stdout = w }
func (e *editValuesCommand) SetStderr(w io.Writer) { e.stderr = w }

// Run fetches the release's user-supplied values and delegates the edit-retry
// loop to the shared editor.Loop engine, with apply as the per-release hook.
// Returns nil on success or cancel, error only for unrecoverable failures.
// Built here, not at construction: bubbletea sets stdio after EditValuesCmd
// creates the command.
func (e *editValuesCommand) Run() error {
	values, err := e.helmClient.GetValues(e.releaseName, e.namespace, false, editor.ApplyTimeout)
	if err != nil {
		return fmt.Errorf("get values: %w", err)
	}

	yamlBytes, err := marshalValues(values)
	if err != nil {
		return fmt.Errorf("marshal values: %w", err)
	}
	loop := &editor.Loop{
		Stdin:       e.stdin,
		Stdout:      e.stdout,
		Stderr:      e.stderr,
		Initial:     string(yamlBytes),
		TempPattern: "ktui-helm-values-*.yaml",
		Apply:       e.apply,
	}
	return loop.Run()
}

// apply parses the edited buffer as a values map and upgrades the release,
// bounding the API call with editor.ApplyTimeout. On a parse, upgrade, or
// timeout error the user's edits come back as the retry content.
func (e *editValuesCommand) apply(cleaned string) (string, error) {
	var newValues map[string]any
	if err := sigsyaml.Unmarshal([]byte(cleaned), &newValues); err != nil {
		return cleaned, err
	}

	// The terminal is released to us during exec, so a status line keeps a
	// slow upgrade from looking like a dead terminal.
	fmt.Fprintf(e.stdout, "applying %s...\n", e.releaseName)
	ctx, cancel := context.WithTimeout(context.Background(), editor.ApplyTimeout)
	defer cancel()
	err := e.helmClient.Upgrade(ctx, e.releaseName, e.namespace, newValues)
	if err == nil {
		return "", nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("request timed out after %s waiting for the API server: %w", editor.ApplyTimeout, err)
	}
	return cleaned, err
}

// EditValuesCmd returns a tea.Cmd that suspends the TUI, opens the release
// values in an editor, and performs helm upgrade on save.
func EditValuesCmd(helmClient Client, name, namespace string) tea.Cmd {
	ec := &editValuesCommand{
		helmClient:  helmClient,
		releaseName: name,
		namespace:   namespace,
	}
	return tea.Exec(ec, func(err error) tea.Msg {
		if err != nil {
			return msgs.ActionResultMsg{Err: err}
		}
		return msgs.ActionResultMsg{ActionID: "helm-edit-values:" + name}
	})
}
