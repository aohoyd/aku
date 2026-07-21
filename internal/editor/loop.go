package editor

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// ApplyTimeout bounds API calls made from inside an edit loop. The loop runs
// on the tea.Exec path, where the event loop is suspended with the terminal
// released, so an unbounded call would freeze the whole app. An admission
// webhook may legally take longer; if a timed-out update actually landed, the
// next save conflicts and the adapter re-fetches the server copy — the
// timeout self-heals.
const ApplyTimeout = 10 * time.Second

// Loop is the shared edit-retry engine behind the k8s and Helm edit commands.
// It owns everything that must not drift between them: the temp-file
// lifecycle, editor invocation, comment stripping, cancel detection, and
// error-comment retries. Apply is the only per-resource hook. The loop runs
// while the TUI event loop is suspended (tea.Exec), so Apply implementations
// must bound their API calls with ApplyTimeout.
type Loop struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer

	// Initial is the first buffer content presented in the editor.
	Initial string
	// TempPattern is the os.CreateTemp pattern for the edit buffer, letting a
	// caller give its temp files a recognisable name. Empty defaults to
	// "ktui-edit-*.yaml".
	TempPattern string
	// Apply attempts to apply the comment-stripped buffer. A nil error ends
	// the loop (success). On error, retry is the content presented on the
	// next round under FormatErrComment(err) — return cleaned unchanged to
	// preserve the user's edits, or fresh content (e.g. the server's copy on
	// a conflict) to replace them.
	Apply func(cleaned string) (retry string, err error)
}

// Run executes the edit loop: editor -> strip comments -> apply -> retry on
// error. Returns nil on success or cancel (empty buffer, or saving the
// last-presented content unchanged), error only for unrecoverable
// editor/tmpfile failures. The cancel hash advances to the retry content
// every round, so saving a retry buffer unchanged always exits — the loop
// can never trap the user.
func (l *Loop) Run() error {
	// cancelHash tracks the payload last presented in the editor; saving it
	// back unchanged means cancel.
	cancelHash := sha256.Sum256([]byte(l.Initial))

	tmpFile, err := os.CreateTemp("", cmp.Or(l.TempPattern, "ktui-edit-*.yaml"))
	if err != nil {
		return fmt.Errorf("tmpfile: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	if _, err := tmpFile.WriteString(l.Initial); err != nil {
		tmpFile.Close()
		return fmt.Errorf("write: %w", err)
	}
	tmpFile.Close()

	for {
		// Open editor
		parts := strings.Fields(ResolveEditor())
		parts = append(parts, tmpPath)
		cmd := exec.Command(parts[0], parts[1:]...)
		cmd.Stdin = l.Stdin
		cmd.Stdout = l.Stdout
		cmd.Stderr = l.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("editor: %w", err)
		}

		// Read edited content
		edited, err := os.ReadFile(tmpPath)
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}

		// Strip comments and check for cancel
		cleaned := StripComments(string(edited))
		if strings.TrimSpace(cleaned) == "" {
			return nil // cancelled: empty
		}
		if sha256.Sum256([]byte(cleaned)) == cancelHash {
			return nil // cancelled: unchanged from last presented content
		}

		retry, err := l.Apply(cleaned)
		if err == nil {
			return nil // success
		}

		// Rewrite the buffer with the error rendered as a comment header
		// above the retry content, then advance the cancel hash to the retry
		// content so saving it unchanged exits.
		full := FormatErrComment(err) + "\n" + retry
		if err := os.WriteFile(tmpPath, []byte(full), 0600); err != nil {
			return fmt.Errorf("write retry: %w", err)
		}
		cancelHash = sha256.Sum256([]byte(retry))
	}
}
