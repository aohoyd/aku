package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestBindingMatchesContext_Global(t *testing.T) {
	b := Binding{Key: "q", Help: "quit", Command: "quit"}
	if !b.matchesContext("resources", "pods") {
		t.Fatal("global binding should match any context")
	}
	if !b.matchesContext("details", "deployments") {
		t.Fatal("global binding should match any context")
	}
}

func TestBindingMatchesContext_Scoped(t *testing.T) {
	b := Binding{Key: "tab", Help: "next", Command: "focus-next", Scope: "resources"}
	if !b.matchesContext("resources", "pods") {
		t.Fatal("should match matching scope")
	}
	if b.matchesContext("details", "pods") {
		t.Fatal("should not match different scope")
	}
}

func TestBindingMatchesContext_ForFilter(t *testing.T) {
	b := Binding{Key: "l", Help: "logs", Command: "logs", For: []string{"pods", "containers"}}
	if !b.matchesContext("resources", "pods") {
		t.Fatal("should match listed resource")
	}
	if b.matchesContext("resources", "deployments") {
		t.Fatal("should not match unlisted resource")
	}
}

func TestBindingMatchesContext_ScopeAndFor(t *testing.T) {
	b := Binding{Key: "x", Help: "env", Command: "env", Scope: "details", For: []string{"pods"}}
	if !b.matchesContext("details", "pods") {
		t.Fatal("should match when both scope and for match")
	}
	if b.matchesContext("resources", "pods") {
		t.Fatal("should not match when scope differs")
	}
	if b.matchesContext("details", "deployments") {
		t.Fatal("should not match when resource differs")
	}
}

func TestNewBindingSet_TrieFor_GlobalBinding(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "q", Help: "quit", Command: "quit"},
	})
	trie := bs.TrieFor("resources", "pods")
	cmd, _, resolved := trie.Press("q")
	if !resolved || cmd != "quit" {
		t.Fatalf("expected quit, got resolved=%v cmd=%q", resolved, cmd)
	}
}

func TestNewBindingSet_TrieFor_ScopedBinding(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "tab", Help: "next", Command: "focus-next", Scope: "resources"},
	})
	trie := bs.TrieFor("resources", "pods")
	cmd, _, resolved := trie.Press("tab")
	if !resolved || cmd != "focus-next" {
		t.Fatalf("expected focus-next, got resolved=%v cmd=%q", resolved, cmd)
	}
	trie2 := bs.TrieFor("details", "pods")
	cmd, _, resolved = trie2.Press("tab")
	if !resolved || cmd != "" {
		t.Fatalf("scoped binding should not appear in different scope, got resolved=%v cmd=%q", resolved, cmd)
	}
}

func TestNewBindingSet_TrieFor_ForFilter(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "l", Help: "logs", Command: "logs", For: []string{"pods", "containers"}},
	})
	trie := bs.TrieFor("resources", "pods")
	cmd, _, resolved := trie.Press("l")
	if !resolved || cmd != "logs" {
		t.Fatalf("expected logs for pods, got resolved=%v cmd=%q", resolved, cmd)
	}
	trie2 := bs.TrieFor("resources", "deployments")
	cmd, _, resolved = trie2.Press("l")
	if !resolved || cmd != "" {
		t.Fatalf("for-filtered binding should not appear for deployments, got resolved=%v cmd=%q", resolved, cmd)
	}
}

func TestNewBindingSet_TrieFor_NestedChords(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "g", Help: "go to", Scope: "resources", Keys: []Binding{
			{Key: "g", Help: "top", Command: "cursor-top"},
			{Key: "p", Help: "pods", Command: "goto-pods"},
		}},
	})
	trie := bs.TrieFor("resources", "pods")
	cmd, _, resolved := trie.Press("g")
	if resolved {
		t.Fatal("g should descend into branch")
	}
	cmd, _, resolved = trie.Press("p")
	if !resolved || cmd != "goto-pods" {
		t.Fatalf("expected goto-pods, got resolved=%v cmd=%q", resolved, cmd)
	}
}

func TestNewBindingSet_TrieFor_ChordInheritsFor(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "v", Help: "view", For: []string{"pods"}, Keys: []Binding{
			{Key: "l", Help: "logs", Command: "view-logs"},
		}},
	})
	trie := bs.TrieFor("resources", "pods")
	cmd, _, resolved := trie.Press("v")
	if resolved {
		t.Fatal("v should descend for pods")
	}
	cmd, _, resolved = trie.Press("l")
	if !resolved || cmd != "view-logs" {
		t.Fatalf("expected view-logs, got resolved=%v cmd=%q", resolved, cmd)
	}
	trie2 := bs.TrieFor("resources", "deployments")
	cmd, _, resolved = trie2.Press("v")
	if !resolved || cmd != "" {
		t.Fatalf("chord should not exist for deployments, got resolved=%v cmd=%q", resolved, cmd)
	}
}

func TestNewBindingSet_TrieFor_CacheReturnsFreshTrie(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "q", Help: "quit", Command: "quit"},
	})
	trie1 := bs.TrieFor("resources", "pods")
	trie2 := bs.TrieFor("resources", "pods")
	if trie1 == trie2 {
		t.Fatal("TrieFor should return fresh trie instances")
	}
}

func TestNewBindingSet_TrieFor_LaterBindingWins(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "x", Help: "global-x", Command: "global-action"},
		{Key: "x", Help: "exec", Command: "exec", For: []string{"pods"}},
	})
	trie := bs.TrieFor("resources", "pods")
	cmd, _, resolved := trie.Press("x")
	if !resolved || cmd != "exec" {
		t.Fatalf("later binding should win, got resolved=%v cmd=%q", resolved, cmd)
	}
}

func TestBindingSet_StatusHints_OnlyVisible(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "q", Help: "quit", Command: "quit", Visible: true},
		{Key: "j", Help: "down", Command: "cursor-down"},
		{Key: "l", Help: "logs", Command: "logs", Visible: true, For: []string{"pods"}},
	})
	hints := bs.StatusHints("resources", "pods")
	if len(hints) != 2 {
		t.Fatalf("expected 2 visible hints, got %d: %v", len(hints), hints)
	}
	keys := map[string]bool{}
	for _, h := range hints {
		keys[h.Key] = true
	}
	if !keys["q"] || !keys["l"] {
		t.Fatalf("expected q and l, got %v", hints)
	}
}

func TestBindingSet_StatusHints_ForFiltering(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "l", Help: "logs", Command: "logs", Visible: true, For: []string{"pods"}},
	})
	hints := bs.StatusHints("resources", "pods")
	if len(hints) != 1 {
		t.Fatalf("expected 1 hint for pods, got %d", len(hints))
	}
	hints = bs.StatusHints("resources", "deployments")
	if len(hints) != 0 {
		t.Fatalf("expected 0 hints for deployments, got %d", len(hints))
	}
}

func TestBindingSet_StatusHints_ChordPrefix(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "g", Help: "go to", Visible: true, Keys: []Binding{
			{Key: "g", Help: "top", Command: "cursor-top"},
		}},
	})
	hints := bs.StatusHints("resources", "pods")
	if len(hints) != 1 || hints[0].Key != "g" {
		t.Fatalf("expected 1 hint for branch 'g', got %v", hints)
	}
}

func TestBindingSet_HelpGroups_IncludesAll(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "q", Help: "quit", Command: "quit", Visible: true},
		{Key: "j", Help: "down", Command: "cursor-down"},
		{Key: "tab", Help: "next", Command: "focus-next", Scope: "resources"},
		{Key: "l", Help: "logs", Command: "logs", For: []string{"pods"}},
	})
	groups := bs.HelpGroups("resources", "pods")
	totalHints := 0
	for _, g := range groups {
		totalHints += len(g.Hints)
	}
	if totalHints != 4 {
		t.Fatalf("expected 4 total hints (including hidden), got %d", totalHints)
	}
}

func TestBindingSet_HelpGroups_GroupedByScope(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "q", Help: "quit", Command: "quit"},
		{Key: "tab", Help: "next", Command: "focus-next", Scope: "resources"},
		{Key: "l", Help: "logs", Command: "logs", For: []string{"pods"}},
	})
	groups := bs.HelpGroups("resources", "pods")
	if len(groups) < 2 {
		t.Fatalf("expected at least 2 groups, got %d", len(groups))
	}
	if groups[0].Scope != "global" {
		t.Fatalf("first group should be global, got %q", groups[0].Scope)
	}
}

func TestBindingSet_HelpGroups_FlattensBranches(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "g", Help: "go to", Keys: []Binding{
			{Key: "p", Help: "pods", Command: "goto-pods"},
			{Key: "d", Help: "deploys", Command: "goto-deployments"},
		}},
	})
	groups := bs.HelpGroups("resources", "")
	found := map[string]bool{}
	for _, g := range groups {
		for _, h := range g.Hints {
			found[h.Key] = true
		}
	}
	if !found["g p"] {
		t.Fatal("should have flattened 'g p'")
	}
	if !found["g d"] {
		t.Fatal("should have flattened 'g d'")
	}
}

func TestBindingSet_HelpGroups_ForFiltering(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "l", Help: "logs", Command: "logs", For: []string{"pods"}},
	})
	groups := bs.HelpGroups("resources", "pods")
	totalHints := 0
	for _, g := range groups {
		totalHints += len(g.Hints)
	}
	if totalHints != 1 {
		t.Fatalf("expected 1 hint for pods, got %d", totalHints)
	}
	groups = bs.HelpGroups("resources", "deployments")
	totalHints = 0
	for _, g := range groups {
		totalHints += len(g.Hints)
	}
	if totalHints != 0 {
		t.Fatalf("expected 0 hints for deployments, got %d", totalHints)
	}
}

func TestKeymap_BindingSetFromDefault(t *testing.T) {
	km := DefaultKeymap()
	bs := km.BindingSet()
	trie := bs.TrieFor("resources", "pods")
	cmd, _, resolved := trie.Press("q")
	if !resolved || cmd != "quit" {
		t.Fatalf("expected quit from default config, got resolved=%v cmd=%q", resolved, cmd)
	}
}

func TestLoadKeymap_NewFormat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	data := []byte("bindings:\n  - key: x\n    help: custom\n    command: custom-action\n    visible: true\n")
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	km, err := LoadKeymap(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bs := km.BindingSet()
	trie := bs.TrieFor("resources", "pods")
	cmd, _, resolved := trie.Press("x")
	if !resolved || cmd != "custom-action" {
		t.Fatalf("expected custom-action, got resolved=%v cmd=%q", resolved, cmd)
	}
	cmd, _, resolved = trie.Press("q")
	if !resolved || cmd != "quit" {
		t.Fatalf("defaults should be preserved, got resolved=%v cmd=%q", resolved, cmd)
	}
}

func TestBindingWithRunConfig(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "L", Help: "stern", Run: &RunConfig{Command: "stern $NAME"}, For: []string{"pods"}, Visible: true},
	})
	trie := bs.TrieFor("resources", "pods")
	cmd, run, resolved := trie.Press("L")
	if !resolved {
		t.Fatal("should resolve immediately")
	}
	if cmd != "" {
		t.Fatalf("command should be empty for run binding, got %q", cmd)
	}
	if run == nil || run.Command != "stern $NAME" {
		t.Fatal("run config should be populated")
	}
}

func TestBindingWithRunBackground(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "o", Help: "open", Run: &RunConfig{Command: "open http://example.com", Background: true, Confirm: true}},
	})
	trie := bs.TrieFor("resources", "pods")
	cmd, run, resolved := trie.Press("o")
	if !resolved || cmd != "" {
		t.Fatalf("expected resolved with empty cmd, got resolved=%v cmd=%q", resolved, cmd)
	}
	if run == nil || !run.Background || !run.Confirm {
		t.Fatal("run config should have background and confirm set")
	}
}

func TestStatusHints_IncludesRunBindings(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "L", Help: "stern", Run: &RunConfig{Command: "stern $NAME"}, Visible: true},
	})
	hints := bs.StatusHints("resources", "pods")
	if len(hints) != 1 || hints[0].Key != "L" {
		t.Fatalf("expected 1 hint for run binding, got %v", hints)
	}
}

func TestHelpGroups_IncludesRunBindings(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "L", Help: "stern", Run: &RunConfig{Command: "stern $NAME"}},
	})
	groups := bs.HelpGroups("resources", "pods")
	total := 0
	for _, g := range groups {
		total += len(g.Hints)
	}
	if total != 1 {
		t.Fatalf("expected 1 hint for run binding, got %d", total)
	}
}

func TestLoadKeymap_WithRunConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keymap.yaml")
	data := []byte(`bindings:
  - key: L
    help: stern logs
    run:
      command: stern $NAME -n $NAMESPACE
    for: [pods]
    visible: true
  - key: o
    help: open browser
    run:
      command: open https://example.com/$NAMESPACE/$NAME
      background: true
      confirm: true
    for: [pods]
`)
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	km, err := LoadKeymap(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bs := km.BindingSet()

	// Test foreground run binding
	trie := bs.TrieFor("resources", "pods")
	cmd, run, resolved := trie.Press("L")
	if !resolved || cmd != "" {
		t.Fatalf("expected resolved with empty cmd, got resolved=%v cmd=%q", resolved, cmd)
	}
	if run == nil || run.Command != "stern $NAME -n $NAMESPACE" {
		t.Fatal("run config should be populated with stern command")
	}
	if run.Background {
		t.Fatal("foreground command should not be background")
	}

	// Test background run binding with confirm
	trie2 := bs.TrieFor("resources", "pods")
	cmd, run, resolved = trie2.Press("o")
	if !resolved || cmd != "" {
		t.Fatalf("expected resolved, got resolved=%v cmd=%q", resolved, cmd)
	}
	if run == nil || !run.Background || !run.Confirm {
		t.Fatal("run config should have background and confirm")
	}

	// Should not appear for deployments
	trie3 := bs.TrieFor("resources", "deployments")
	cmd, run, resolved = trie3.Press("L")
	if !resolved || run != nil {
		t.Fatalf("run binding should not appear for deployments, got resolved=%v run=%v", resolved, run)
	}
}

func TestDefaultBindings_PodsExecNotInDeployments(t *testing.T) {
	bs := NewBindingSet(DefaultBindings())

	// "s" is a prefix key; press it once to enter the submenu, then "s" again to select exec
	trie := bs.TrieFor("resources", "pods")
	cmd, _, resolved := trie.Press("s")
	if resolved {
		t.Fatalf("expected prefix (resolved=false) for first 's', got resolved=%v cmd=%q", resolved, cmd)
	}
	cmd, _, resolved = trie.Press("s")
	if !resolved || cmd != "exec" {
		t.Fatalf("expected exec for pods, got resolved=%v cmd=%q", resolved, cmd)
	}

	// For deployments, "s" prefix should still exist (nodes share it) but inner "s" (exec)
	// should NOT be available because exec is scoped to pods/containers only
	trie2 := bs.TrieFor("resources", "deployments")
	cmd, _, resolved = trie2.Press("s")
	// If "s" prefix doesn't exist for deployments, that's fine too
	if !resolved {
		// We entered a submenu; try pressing "s" for exec
		cmd, _, resolved = trie2.Press("s")
		if cmd == "exec" {
			t.Fatal("exec should not be available for deployments")
		}
	} else if cmd == "exec" {
		t.Fatal("exec should not be available for deployments")
	}
}

func TestBindingSet_IsCaptured_Mixed(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "a", Help: "alpha", Command: "alpha", Capture: true},
		{Key: "b", Help: "beta", Command: "beta"},
		{Key: "c", Help: "gamma", Command: "gamma", Capture: true},
	})
	if !bs.IsCaptured("a") || !bs.IsCaptured("c") {
		t.Fatal("expected a and c captured")
	}
	if bs.IsCaptured("b") {
		t.Fatal("b should not be captured")
	}
}

func TestBindingSet_IsCaptured_None(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "a", Help: "alpha", Command: "alpha"},
		{Key: "b", Help: "beta", Command: "beta"},
	})
	if bs.IsCaptured("a") || bs.IsCaptured("b") || bs.IsCaptured("missing") {
		t.Fatal("expected nothing captured")
	}
}

// TestBindingSet_IsCaptured_StableAcrossCalls guards the memoization: the
// internal map is computed once and never handed out, so repeated calls return
// consistent answers and a caller cannot corrupt the singleton.
func TestBindingSet_IsCaptured_StableAcrossCalls(t *testing.T) {
	bs := NewBindingSet([]Binding{
		{Key: "a", Help: "alpha", Command: "alpha", Capture: true},
	})
	for i := 0; i < 3; i++ {
		if !bs.IsCaptured("a") {
			t.Fatalf("call %d: a should be captured", i)
		}
		if bs.IsCaptured("b") {
			t.Fatalf("call %d: b should not be captured", i)
		}
	}
}

func TestBindingSet_IsCaptured_IgnoresNestedChildren(t *testing.T) {
	bs := NewBindingSet([]Binding{
		// Top-level branch key is not captured, but a nested child is.
		{Key: "g", Help: "go to", Keys: []Binding{
			{Key: "p", Help: "pods", Command: "goto-pods", Capture: true},
		}},
		// Top-level branch key itself captured; that follows the top-level rule.
		{Key: "v", Help: "view", Capture: true, Keys: []Binding{
			{Key: "l", Help: "logs", Command: "view-logs"},
		}},
	})
	if bs.IsCaptured("p") {
		t.Fatal("nested child 'p' should not be captured")
	}
	if bs.IsCaptured("g") {
		t.Fatal("non-captured branch 'g' should not be captured")
	}
	if !bs.IsCaptured("v") {
		t.Fatal("captured top-level branch 'v' should be captured")
	}
}

func TestBinding_CaptureYAMLRoundTrip(t *testing.T) {
	data := []byte("key: a\nhelp: alpha\ncommand: alpha\ncapture: true\n")
	var b Binding
	if err := yaml.Unmarshal(data, &b); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !b.Capture {
		t.Fatalf("expected Capture to be true after unmarshal, got %+v", b)
	}
}

func TestDefaultBindings_CapturedKeys(t *testing.T) {
	bs := NewBindingSet(DefaultBindings())
	want := []string{"alt+z", "shift+left", "shift+right", "shift+up", "shift+down"}
	for _, k := range want {
		if !bs.IsCaptured(k) {
			t.Fatalf("expected default binding %q to be captured", k)
		}
	}
	// A non-captured default key must NOT report as captured.
	for _, k := range []string{"alt+shift+up", "q", "g"} {
		if bs.IsCaptured(k) {
			t.Fatalf("did not expect %q to be captured", k)
		}
	}
}

func TestDefaultBindings_ZoomMovedToAltZ(t *testing.T) {
	trie := DefaultKeyTrie()
	cmd, _, resolved := trie.Press("alt+z")
	if !resolved || cmd != "toggle-zoom" {
		t.Fatalf("expected alt+z -> toggle-zoom, got resolved=%v cmd=%q", resolved, cmd)
	}

	trie2 := DefaultKeyTrie()
	cmd, _, resolved = trie2.Press("Z")
	if cmd == "toggle-zoom" {
		t.Fatalf("Z should no longer resolve to toggle-zoom, got resolved=%v cmd=%q", resolved, cmd)
	}
}

func TestBindingMatchesContext_DetailsHierarchy(t *testing.T) {
	b := Binding{Key: "w", Help: "wrap", Command: "toggle-wrap", Scope: "details"}
	for _, ct := range []string{"details", "yaml", "describe", "logs"} {
		if !b.matchesContext(ct, "pods") {
			t.Fatalf("details scope should match %q context", ct)
		}
	}
	if b.matchesContext("resources", "pods") {
		t.Fatal("details scope should not match list context")
	}
}

func TestBindingMatchesContext_LogsScope(t *testing.T) {
	b := Binding{Key: "a", Help: "autoscroll", Command: "toggle-autoscroll", Scope: "logs"}
	if !b.matchesContext("logs", "pods") {
		t.Fatal("logs scope should match logs context")
	}
	if b.matchesContext("yaml", "pods") {
		t.Fatal("logs scope should not match yaml context")
	}
	if b.matchesContext("describe", "pods") {
		t.Fatal("logs scope should not match describe context")
	}
	if b.matchesContext("details", "pods") {
		t.Fatal("logs scope should not match generic details context")
	}
	if b.matchesContext("resources", "pods") {
		t.Fatal("logs scope should not match list context")
	}
}

// findChord returns the top-level chord bound to key, or nil.
func findChord(bindings []Binding, key string) *Binding {
	for i := range bindings {
		if bindings[i].Key == key && len(bindings[i].Keys) > 0 {
			return &bindings[i]
		}
	}
	return nil
}

func TestDefaultBindings_IssuesChordEntries(t *testing.T) {
	bindings := DefaultBindings()

	for _, tc := range []struct{ chord, command string }{
		{"g", "goto-issues"},
		{"o", "split-issues"},
	} {
		chord := findChord(bindings, tc.chord)
		if chord == nil {
			t.Fatalf("no %q chord in default bindings", tc.chord)
		}
		var found []Binding
		for _, b := range chord.Keys {
			if b.Key == "I" {
				found = append(found, b)
			}
		}
		if len(found) != 1 {
			t.Fatalf("%s chord: want exactly one \"I\" entry, got %d", tc.chord, len(found))
		}
		if found[0].Command != tc.command {
			t.Errorf("%s I: want command %q, got %q", tc.chord, tc.command, found[0].Command)
		}
		if found[0].Help != "issues" {
			t.Errorf("%s I: want help %q, got %q", tc.chord, "issues", found[0].Help)
		}
	}
}

func TestDefaultBindings_AllChordEntries(t *testing.T) {
	bindings := DefaultBindings()

	for _, tc := range []struct{ chord, command string }{
		{"g", "goto-all"},
		{"o", "split-all"},
	} {
		chord := findChord(bindings, tc.chord)
		if chord == nil {
			t.Fatalf("no %q chord in default bindings", tc.chord)
		}
		var found []Binding
		for _, b := range chord.Keys {
			if b.Key == "a" {
				found = append(found, b)
			}
		}
		if len(found) != 1 {
			t.Fatalf("%s chord: want exactly one \"a\" entry, got %d", tc.chord, len(found))
		}
		if found[0].Command != tc.command {
			t.Errorf("%s a: want command %q, got %q", tc.chord, tc.command, found[0].Command)
		}
		if found[0].Help != "all" {
			t.Errorf("%s a: want help %q, got %q", tc.chord, "all", found[0].Help)
		}
	}
}

// The all view's DefaultSort is KIND; without a sort-KIND bound for it the
// default kind grouping is one-way, exactly as SEVERITY would be for issues.
func TestDefaultBindings_SortChordKindCoversAll(t *testing.T) {
	chord := findChord(DefaultBindings(), "S")
	if chord == nil {
		t.Fatal("no \"S\" sort chord in default bindings")
	}
	for _, b := range chord.Keys {
		if b.Command == "sort-KIND" {
			if !slices.Contains(b.For, "all") {
				t.Errorf("sort-KIND For = %v, want it to include \"all\"", b.For)
			}
			return
		}
	}
	t.Fatal("no sort-KIND entry in the \"S\" chord")
}

// The issues queue's DefaultSort is SEVERITY, and sort-<COLUMN> is a generic
// prefix dispatcher, so without a bound sort-SEVERITY the default order is
// one-way: sorting by NAME or AGE could never be undone. Capital "S" is the
// shift-for-the-second-claimant pick (lowercase "s" is already status), and the
// For filter keeps it out of every other view's sort chord.
func TestDefaultBindings_SortChordHasSeverity(t *testing.T) {
	chord := findChord(DefaultBindings(), "S")
	if chord == nil {
		t.Fatal("no \"S\" sort chord in default bindings")
	}
	var found []Binding
	for _, b := range chord.Keys {
		if b.Command == "sort-SEVERITY" {
			found = append(found, b)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want exactly one sort-SEVERITY entry in the S chord, got %d", len(found))
	}
	if found[0].Key != "S" {
		t.Errorf("sort-SEVERITY key = %q, want %q", found[0].Key, "S")
	}
	if len(found[0].For) != 1 || found[0].For[0] != "issues" {
		t.Errorf("sort-SEVERITY For = %v, want [issues]", found[0].For)
	}

	// Reachable as S S from the issues view, and only from it.
	bs := NewBindingSet(DefaultBindings())
	trie := bs.TrieFor("resources", "issues")
	if _, _, resolved := trie.Press("S"); resolved {
		t.Fatal("S should descend into the sort chord on the issues view")
	}
	if cmd, _, resolved := trie.Press("S"); !resolved || cmd != "sort-SEVERITY" {
		t.Errorf("S S on the issues view = (%q, resolved=%v), want sort-SEVERITY", cmd, resolved)
	}
	other := bs.TrieFor("resources", "pods")
	if _, _, resolved := other.Press("S"); resolved {
		t.Fatal("S should descend into the sort chord on the pods view too")
	}
	if cmd, _, resolved := other.Press("S"); !resolved || cmd != "" {
		t.Errorf("S S on the pods view = (%q, resolved=%v), want unbound", cmd, resolved)
	}
}

// Capital I was chosen because lowercase "i" already belongs to ingresses. If a
// later change reassigns it, the shift-for-the-second-claimant convention breaks
// and users lose a binding they have in muscle memory.
func TestDefaultBindings_LowercaseIStillIngresses(t *testing.T) {
	bindings := DefaultBindings()

	for _, tc := range []struct{ chord, command string }{
		{"g", "goto-ingresses"},
		{"o", "split-ingresses"},
	} {
		chord := findChord(bindings, tc.chord)
		if chord == nil {
			t.Fatalf("no %q chord in default bindings", tc.chord)
		}
		var got string
		for _, b := range chord.Keys {
			if b.Key == "i" {
				got = b.Command
			}
		}
		if got != tc.command {
			t.Errorf("%s i: want command %q, got %q", tc.chord, tc.command, got)
		}
	}
}

// A chord's direct children are all reachable from the same prefix, so a
// duplicate key there silently shadows the earlier entry (see
// TestNewBindingSet_TrieFor_LaterBindingWins) with no error anywhere.
func TestDefaultBindings_NoDuplicateKeysWithinChords(t *testing.T) {
	var check func(path string, bindings []Binding)
	check = func(path string, bindings []Binding) {
		seen := make(map[string]string, len(bindings))
		for _, b := range bindings {
			if prev, dup := seen[b.Key]; dup {
				t.Errorf("chord %q: duplicate key %q (%q shadowed by %q)", path, b.Key, prev, b.Command)
			}
			seen[b.Key] = b.Command
			if len(b.Keys) > 0 {
				check(path+" "+b.Key, b.Keys)
			}
		}
	}
	// Only chords: the top level intentionally repeats keys across differing
	// Scope/For filters (e.g. "s" is both scale and the exec chord).
	for _, b := range DefaultBindings() {
		if len(b.Keys) > 0 {
			check(b.Key, b.Keys)
		}
	}
}
