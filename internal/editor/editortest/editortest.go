// Package editortest provides fake-$EDITOR shell-script helpers shared by the
// edit-retry-loop tests across the editor, k8s, and helm packages. Each helper
// writes an executable /bin/sh script and returns its path, ready to hand to
// t.Setenv("EDITOR", ...). Callers must skip on Windows (shell scripts are not
// supported there).
package editortest

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// WriteRawScript writes body as an executable shell-script editor (prefixed
// with the #!/bin/sh shebang) and returns its path.
func WriteRawScript(t *testing.T, body string) string {
	t.Helper()
	scriptPath := filepath.Join(t.TempDir(), "editor.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\n"+body), 0755); err != nil {
		t.Fatal(err)
	}
	return scriptPath
}

// WriteScript creates a shell script that writes modifiedContent to the buffer
// on the first call and does nothing on subsequent calls, simulating "edit,
// then save unchanged to cancel". It records its invocation count at
// counterPath.
func WriteScript(t *testing.T, counterPath, modifiedContent string) string {
	t.Helper()
	scriptPath := filepath.Join(t.TempDir(), "editor.sh")
	script := fmt.Sprintf(`#!/bin/sh
count=$(cat %q 2>/dev/null || echo 0)
count=$((count + 1))
printf '%%s' "$count" > %q
if [ "$count" = "1" ]; then
    cat > "$1" << 'CONTENT'
%s
CONTENT
fi
`, counterPath, counterPath, modifiedContent)
	if err := os.WriteFile(scriptPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	return scriptPath
}

// WriteCapturingScript creates a shell script that writes modifiedContent on
// the first call and copies the buffer it was given to capturePath on
// subsequent calls without modifying it, simulating "edit, then save the retry
// unchanged to cancel". It records its invocation count at counterPath.
func WriteCapturingScript(t *testing.T, counterPath, modifiedContent, capturePath string) string {
	t.Helper()
	scriptPath := filepath.Join(t.TempDir(), "editor.sh")
	script := fmt.Sprintf(`#!/bin/sh
count=$(cat %q 2>/dev/null || echo 0)
count=$((count + 1))
printf '%%s' "$count" > %q
if [ "$count" = "1" ]; then
    cat > "$1" << 'CONTENT'
%s
CONTENT
else
    cp "$1" %q
fi
`, counterPath, counterPath, modifiedContent, capturePath)
	if err := os.WriteFile(scriptPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	return scriptPath
}
