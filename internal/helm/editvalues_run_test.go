package helm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aohoyd/aku/internal/editor"
	"github.com/aohoyd/aku/internal/editor/editortest"
)

type fakeHelmClient struct {
	values       map[string]any
	getValuesErr error
	upgradeErr   error
	// lastGetValuesAll records the most recent value of the `all` flag
	// passed to GetValues so tests can assert that editValuesCommand always
	// requests user-only values (all=false).
	lastGetValuesAll bool
	// lastGetValuesTimeout records the transport bound the edit loop hands to
	// GetValues, so tests can assert it is editor.ApplyTimeout (the edit path's
	// fixed budget) rather than a config-driven value.
	lastGetValuesTimeout time.Duration
	getValuesCalls       int
	upgradeCalls     int
	// lastUpgradeValues records the values map passed to the most recent
	// Upgrade call.
	lastUpgradeValues map[string]any
	// upgradeCtxDeadline / upgradeCtxHasDeadline record the deadline (and
	// whether one was present) on the ctx passed to the most recent Upgrade
	// call, so tests can assert the apply hook bounds the call with
	// editor.ApplyTimeout — not merely that some deadline exists.
	upgradeCtxDeadline    time.Time
	upgradeCtxHasDeadline bool
}

func (f *fakeHelmClient) ListReleases(namespace string) ([]ReleaseInfo, error)    { return nil, nil }
func (f *fakeHelmClient) GetRelease(name, namespace string) (*ReleaseInfo, error) { return nil, nil }
func (f *fakeHelmClient) GetValues(name, namespace string, all bool, timeout time.Duration) (map[string]any, error) {
	f.lastGetValuesAll = all
	f.lastGetValuesTimeout = timeout
	f.getValuesCalls++
	if f.getValuesErr != nil {
		return nil, f.getValuesErr
	}
	return f.values, nil
}
func (f *fakeHelmClient) History(name, namespace string) ([]RevisionInfo, error) { return nil, nil }
func (f *fakeHelmClient) Upgrade(ctx context.Context, name, namespace string, values map[string]any) error {
	f.upgradeCalls++
	f.lastUpgradeValues = values
	f.upgradeCtxDeadline, f.upgradeCtxHasDeadline = ctx.Deadline()
	return f.upgradeErr
}
func (f *fakeHelmClient) Rollback(name, namespace string, revision int) error { return nil }
func (f *fakeHelmClient) Uninstall(name, namespace string) error              { return nil }

// runValuesEditRetryOnce runs the values-edit loop with an editor that writes
// modifiedContent on the first call and saves the retry buffer unchanged on
// the second (cancel), returning the retry buffer the editor saw.
func runValuesEditRetryOnce(t *testing.T, client *fakeHelmClient, modifiedContent string) string {
	t.Helper()
	counterPath := filepath.Join(t.TempDir(), "counter")
	retryContentPath := filepath.Join(t.TempDir(), "retry_content")
	editorScript := editortest.WriteCapturingScript(t, counterPath, modifiedContent, retryContentPath)
	t.Setenv("EDITOR", editorScript)

	ec := &editValuesCommand{
		helmClient:  client,
		releaseName: "myrelease",
		namespace:   "default",
		stdin:       os.Stdin,
		stdout:      os.Stdout,
		stderr:      os.Stderr,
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

// TestEditValuesUpgradeErrorPreservesUserEdits covers the full upgrade-failure
// scenario: runValuesEditRetryOnce edits once then saves the retry buffer
// unchanged (cancel), asserting the editor is called exactly twice and Run
// returns nil. On top of that the retry buffer must carry the user's edit under
// the server error, GetValues must be requested user-only (all=false) and
// exactly once (no refetch-and-discard on error).
func TestEditValuesUpgradeErrorPreservesUserEdits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	client := &fakeHelmClient{
		values:     map[string]any{"replicaCount": 10, "image": "nginx:latest"},
		upgradeErr: errors.New("upgrade failed: chart validation error"),
	}

	content := runValuesEditRetryOnce(t, client, "replicaCount: 5")

	if !strings.Contains(content, "replicaCount: 5") {
		t.Errorf("expected retry content to preserve the user's edit 'replicaCount: 5', got:\n%s", content)
	}
	if !strings.Contains(content, "# Error from server:") {
		t.Errorf("expected retry content to contain the error comment, got:\n%s", content)
	}
	if !strings.Contains(content, "chart validation error") {
		t.Errorf("expected retry content to contain the upgrade error, got:\n%s", content)
	}
	// Edit values workflow must always request user-only values; full coalesced
	// values would include chart defaults that would then be re-uploaded on
	// Upgrade and clobber the chart-default merge layer.
	if client.lastGetValuesAll {
		t.Fatalf("editValuesCommand must call GetValues with all=false, got all=true")
	}
	// No refetch-and-discard: exactly one GetValues, the user's buffer preserved.
	if client.getValuesCalls != 1 {
		t.Errorf("expected exactly one GetValues call (no refetch on error), got %d", client.getValuesCalls)
	}
}

func TestEditValuesParseErrorPreservesUserEdits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	client := &fakeHelmClient{values: map[string]any{"replicaCount": 3}}

	content := runValuesEditRetryOnce(t, client, "key: [unclosed")

	if !strings.Contains(content, "key: [unclosed") {
		t.Errorf("expected retry content to preserve the user's invalid YAML, got:\n%s", content)
	}
	if !strings.Contains(content, "# Error from server:") {
		t.Errorf("expected retry content to contain the error comment, got:\n%s", content)
	}
	if client.upgradeCalls != 0 {
		t.Errorf("expected no Upgrade call on parse error, got %d", client.upgradeCalls)
	}
}

func TestEditValuesSuccessUpgradesOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	// No user-supplied values: the editor opens on the placeholder comment,
	// which StripComments turns into empty content — typing real values must
	// still apply (the engine cancels only on empty or hash-unchanged saves).
	client := &fakeHelmClient{}

	counterPath := filepath.Join(t.TempDir(), "counter")
	editorScript := editortest.WriteScript(t, counterPath, "replicaCount: 5")
	t.Setenv("EDITOR", editorScript)

	ec := &editValuesCommand{
		helmClient:  client,
		releaseName: "myrelease",
		namespace:   "default",
		stdin:       os.Stdin,
		stdout:      os.Stdout,
		stderr:      os.Stderr,
	}

	before := time.Now()
	if err := ec.Run(); err != nil {
		t.Fatalf("expected nil (success), got: %v", err)
	}
	after := time.Now()

	countBytes, _ := os.ReadFile(counterPath)
	if string(countBytes) != "1" {
		t.Fatalf("expected editor to be called once, got %s", countBytes)
	}
	if client.upgradeCalls != 1 {
		t.Fatalf("expected exactly one Upgrade call, got %d", client.upgradeCalls)
	}
	if got := client.lastUpgradeValues["replicaCount"]; got != float64(5) {
		t.Errorf("expected Upgrade to receive parsed replicaCount=5, got %v (%T)", got, got)
	}
	// The pre-loop GetValues must be bounded by editor.ApplyTimeout, the edit
	// path's fixed budget — not a config-driven APITimeout, which is only for
	// the async values-detail fetch.
	if client.lastGetValuesTimeout != editor.ApplyTimeout {
		t.Errorf("expected GetValues bounded by editor.ApplyTimeout %v, got %v",
			editor.ApplyTimeout, client.lastGetValuesTimeout)
	}
	// The apply hook must bound the upgrade with editor.ApplyTimeout: the
	// deadline is set to (call time)+ApplyTimeout, and the call ran between
	// before and after, so it must land in that window — asserting the value,
	// not merely that some deadline is present.
	if !client.upgradeCtxHasDeadline {
		t.Fatalf("expected Upgrade ctx to carry a deadline")
	}
	lo := before.Add(editor.ApplyTimeout)
	hi := after.Add(editor.ApplyTimeout)
	if client.upgradeCtxDeadline.Before(lo) || client.upgradeCtxDeadline.After(hi) {
		t.Errorf("Upgrade ctx deadline %v not within [%v, %v] (want ~now+%v)",
			client.upgradeCtxDeadline, lo, hi, editor.ApplyTimeout)
	}
}

func TestEditValuesTimeoutMessage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	client := &fakeHelmClient{
		values:     map[string]any{"replicaCount": 3},
		upgradeErr: context.DeadlineExceeded,
	}

	content := runValuesEditRetryOnce(t, client, "replicaCount: 5")

	if !strings.Contains(content, "timed out after 10s") {
		t.Errorf("expected retry content to contain the timeout message, got:\n%s", content)
	}
	if !strings.Contains(content, "replicaCount: 5") {
		t.Errorf("expected retry content to preserve the user's edit after timeout, got:\n%s", content)
	}
}

// TestEditValuesGetValuesErrorAborts covers the pre-loop GetValues failure
// path: Run must return the wrapped error and the editor must never open (the
// counter file it would write stays absent) and no Upgrade is attempted.
func TestEditValuesGetValuesErrorAborts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	wantErr := errors.New("release not found")
	client := &fakeHelmClient{getValuesErr: wantErr}

	counterPath := filepath.Join(t.TempDir(), "counter")
	t.Setenv("EDITOR", editortest.WriteScript(t, counterPath, "replicaCount: 5"))

	ec := &editValuesCommand{
		helmClient:  client,
		releaseName: "myrelease",
		namespace:   "default",
		stdin:       os.Stdin,
		stdout:      os.Stdout,
		stderr:      os.Stderr,
	}

	err := ec.Run()
	if err == nil {
		t.Fatal("expected an error from the pre-loop GetValues failure, got nil")
	}
	if !errors.Is(err, wantErr) {
		t.Errorf("expected wrapped GetValues error, got: %v", err)
	}
	if !strings.Contains(err.Error(), "get values:") {
		t.Errorf("expected error wrapped as 'get values:', got: %v", err)
	}
	if _, statErr := os.Stat(counterPath); !os.IsNotExist(statErr) {
		t.Error("expected the editor never to run (no counter file), but it did")
	}
	if client.upgradeCalls != 0 {
		t.Errorf("expected no Upgrade call, got %d", client.upgradeCalls)
	}
}
