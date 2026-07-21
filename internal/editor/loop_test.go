package editor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aohoyd/aku/internal/editor/editortest"
)

// newTestLoop builds a Loop wired to the test process stdio.
func newTestLoop(initial string, apply func(cleaned string) (string, error)) *Loop {
	return &Loop{
		Stdin:   os.Stdin,
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
		Initial: initial,
		Apply:   apply,
	}
}

// editorCalls reads the invocation counter written by the fake editor scripts.
func editorCalls(t *testing.T, counterPath string) string {
	t.Helper()
	b, _ := os.ReadFile(counterPath)
	return string(b)
}

func TestLoopCancelOnEmptyBuffer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	t.Setenv("EDITOR", editortest.WriteRawScript(t, ": > \"$1\"\n"))

	applyCalls := 0
	l := newTestLoop("key: value\n", func(string) (string, error) {
		applyCalls++
		return "", nil
	})

	if err := l.Run(); err != nil {
		t.Fatalf("expected nil (cancel), got: %v", err)
	}
	if applyCalls != 0 {
		t.Errorf("expected Apply not to be called on empty buffer, got %d calls", applyCalls)
	}
}

func TestLoopCancelOnSaveUnchanged(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	t.Setenv("EDITOR", editortest.WriteRawScript(t, "exit 0\n"))

	applyCalls := 0
	l := newTestLoop("key: value\n", func(string) (string, error) {
		applyCalls++
		return "", nil
	})

	if err := l.Run(); err != nil {
		t.Fatalf("expected nil (cancel), got: %v", err)
	}
	if applyCalls != 0 {
		t.Errorf("expected Apply not to be called on unchanged save, got %d calls", applyCalls)
	}
}

func TestLoopSuccessAfterOneApply(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	counterPath := filepath.Join(t.TempDir(), "counter")
	t.Setenv("EDITOR", editortest.WriteScript(t, counterPath, "key: modified"))

	var applied []string
	l := newTestLoop("key: value\n", func(cleaned string) (string, error) {
		applied = append(applied, cleaned)
		return "", nil
	})

	if err := l.Run(); err != nil {
		t.Fatalf("expected nil (success), got: %v", err)
	}
	if len(applied) != 1 {
		t.Fatalf("expected exactly 1 Apply call, got %d", len(applied))
	}
	if applied[0] != "key: modified\n" {
		t.Errorf("expected Apply to receive %q, got %q", "key: modified\n", applied[0])
	}
	if got := editorCalls(t, counterPath); got != "1" {
		t.Errorf("expected editor to be called 1 time, got %s", got)
	}
}

func TestLoopApplyReceivesCommentStrippedContent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	counterPath := filepath.Join(t.TempDir(), "counter")
	t.Setenv("EDITOR", editortest.WriteScript(t, counterPath, `# a comment on top
# another comment line

key: modified`))

	var applied []string
	l := newTestLoop("key: value\n", func(cleaned string) (string, error) {
		applied = append(applied, cleaned)
		return "", nil
	})

	if err := l.Run(); err != nil {
		t.Fatalf("expected nil (success), got: %v", err)
	}
	if len(applied) != 1 {
		t.Fatalf("expected exactly 1 Apply call, got %d", len(applied))
	}
	if applied[0] != "key: modified\n" {
		t.Errorf("expected Apply to receive comment-stripped content %q, got %q", "key: modified\n", applied[0])
	}
}

func TestLoopErrorRewritesRetryBuffer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	counterPath := filepath.Join(t.TempDir(), "counter")
	capturePath := filepath.Join(t.TempDir(), "capture")
	t.Setenv("EDITOR", editortest.WriteCapturingScript(t, counterPath, "key: modified", capturePath))

	applyErr := errors.New("validation error: field is invalid")
	applyCalls := 0
	l := newTestLoop("key: value\n", func(cleaned string) (string, error) {
		applyCalls++
		return "fixed: true", applyErr
	})

	// Saving the retry buffer unchanged must cancel: the cancel hash advanced
	// to the retry content even though it differs from Initial.
	if err := l.Run(); err != nil {
		t.Fatalf("expected nil (cancel on unchanged retry buffer), got: %v", err)
	}
	if applyCalls != 1 {
		t.Fatalf("expected exactly 1 Apply call, got %d", applyCalls)
	}
	if got := editorCalls(t, counterPath); got != "2" {
		t.Fatalf("expected editor to be called 2 times, got %s", got)
	}

	captured, err := os.ReadFile(capturePath)
	if err != nil {
		t.Fatalf("failed to read captured retry buffer: %v", err)
	}
	want := FormatErrComment(applyErr) + "\n" + "fixed: true"
	if string(captured) != want {
		t.Errorf("retry buffer mismatch:\nwant:\n%s\ngot:\n%s", want, captured)
	}
}

func TestLoopCancelHashAdvancesEachRound(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	// Writes a fresh edit on calls 1 and 2, saves unchanged on call 3, and
	// fails loudly from call 4 on so a broken cancel hash errors the test
	// instead of looping forever.
	counterPath := filepath.Join(t.TempDir(), "counter")
	scriptPath := filepath.Join(t.TempDir(), "editor.sh")
	script := fmt.Sprintf(`#!/bin/sh
count=$(cat %q 2>/dev/null || echo 0)
count=$((count + 1))
printf '%%s' "$count" > %q
if [ "$count" -ge 4 ]; then
    exit 1
fi
if [ "$count" = "1" ]; then
    cat > "$1" << 'CONTENT'
first: edit
CONTENT
elif [ "$count" = "2" ]; then
    cat > "$1" << 'CONTENT'
second: edit
CONTENT
fi
`, counterPath, counterPath)
	if err := os.WriteFile(scriptPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EDITOR", scriptPath)

	var applied []string
	l := newTestLoop("key: value\n", func(cleaned string) (string, error) {
		applied = append(applied, cleaned)
		// Preserve the user's edits, like a parse or generic API error.
		return cleaned, errors.New("still broken")
	})

	if err := l.Run(); err != nil {
		t.Fatalf("expected nil (cancel on third, unchanged save), got: %v", err)
	}
	if len(applied) != 2 {
		t.Fatalf("expected exactly 2 Apply calls, got %d: %q", len(applied), applied)
	}
	if applied[0] != "first: edit\n" || applied[1] != "second: edit\n" {
		t.Errorf("unexpected Apply inputs: %q", applied)
	}
	if got := editorCalls(t, counterPath); got != "3" {
		t.Errorf("expected editor to be called 3 times, got %s", got)
	}
}

func TestLoopEditorFailureAborts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts not supported on Windows")
	}

	t.Setenv("EDITOR", editortest.WriteRawScript(t, "exit 1\n"))

	l := newTestLoop("key: value\n", func(string) (string, error) {
		t.Error("Apply must not be called when the editor fails")
		return "", nil
	})

	err := l.Run()
	if err == nil || !strings.Contains(err.Error(), "editor:") {
		t.Fatalf("expected wrapped editor error, got: %v", err)
	}
}
