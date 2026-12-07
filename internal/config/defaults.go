package config

// DefaultBindings returns the default key bindings as a flat list.
func DefaultBindings() []Binding {
	return []Binding{
		// ── Global, visible in statusbar ──
		{Key: "q", Help: "quit/close", Command: "quit", Visible: true},
		{Key: "ctrl+n", Help: "namespace", Command: "namespace-picker", Visible: true},
		{Key: "y", Help: "yaml", Command: "view-yaml-focused", Visible: true},
		{Key: "d", Help: "describe", Command: "view-describe-focused", Visible: true},
		{Key: "x", Help: "uncovered", Command: "view-describe-uncovered", Scope: "resources",
			For: []string{"pods", "secrets", "containers", "deployments", "statefulsets", "daemonsets"}, Visible: true},
		{Key: "alt+z", Help: "zoom", Command: "toggle-zoom", Capture: true, Visible: true},
		{Key: "e", Help: "edit", Command: "edit", Visible: true},
		{Key: "g", Help: "go to", Visible: true, Keys: []Binding{
			{Key: "g", Help: "top", Command: "cursor-top"},
			{Key: "p", Help: "pods", Command: "goto-pods"},
			{Key: "d", Help: "deployments", Command: "goto-deployments"},
			{Key: "s", Help: "secrets", Command: "goto-secrets"},
			{Key: "v", Help: "services", Command: "goto-services"},
			{Key: "c", Help: "configmaps", Command: "goto-configmaps"},
			{Key: "n", Help: "namespaces", Command: "goto-namespaces"},
			{Key: "S", Help: "statefulsets", Command: "goto-statefulsets"},
			{Key: "D", Help: "daemonsets", Command: "goto-daemonsets"},
			{Key: "N", Help: "node", Command: "nav-node", For: []string{"pods"}},
			{Key: "f", Help: "port-forwards", Command: "goto-portforwards"},
			{Key: "H", Help: "helm", Command: "goto-helmreleases"},
			{Key: "i", Help: "ingresses", Command: "goto-ingresses"},
			{Key: "I", Help: "issues", Command: "goto-issues"},
			{Key: "a", Help: "all", Command: "goto-all"},
			{Key: "P", Help: "pvc", Command: "goto-pvc"},
			{Key: "X", Help: "context", Command: "context-picker"},
			{Key: "x", Help: "pane context", Command: "goto-contexts"},
			{Key: "m", Help: "messages", Command: "goto-aku-messages"},
		}},
		{Key: "G", Help: "bottom", Command: "cursor-bottom"},
		{Key: "o", Help: "split", Visible: true, Keys: []Binding{
			{Key: "p", Help: "pods", Command: "split-pods"},
			{Key: "d", Help: "deployments", Command: "split-deployments"},
			{Key: "s", Help: "secrets", Command: "split-secrets"},
			{Key: "v", Help: "services", Command: "split-services"},
			{Key: "c", Help: "configmaps", Command: "split-configmaps"},
			{Key: "n", Help: "namespaces", Command: "split-namespaces"},
			{Key: "S", Help: "statefulsets", Command: "split-statefulsets"},
			{Key: "D", Help: "daemonsets", Command: "split-daemonsets"},
			{Key: "N", Help: "split node", Command: "split-nav-node", For: []string{"pods"}},
			{Key: "f", Help: "port-forwards", Command: "split-portforwards"},
			{Key: "H", Help: "helm", Command: "split-helmreleases"},
			{Key: "i", Help: "ingresses", Command: "split-ingresses"},
			{Key: "I", Help: "issues", Command: "split-issues"},
			{Key: "a", Help: "all", Command: "split-all"},
			{Key: "P", Help: "pvc", Command: "split-pvc"},
			{Key: "x", Help: "contexts", Command: "split-contexts"},
			{Key: "enter", Help: "split children", Command: "split-children"},
			{Key: "backspace", Help: "split parent", Command: "split-parent"},
		}},
		{Key: "c", Help: "copy", Visible: true, Keys: []Binding{
			{Key: "c", Help: "copy", Command: "copy-current"},
			{Key: "y", Help: "copy yaml", Command: "copy-yaml"},
			{Key: "o", Help: "open", Command: "open-current"},
		}},
		{Key: "ctrl+x", Help: "clear msgs", Command: "clear-notifications"},
		{Key: "ctrl+d", Help: "delete", Command: "delete", Visible: true},
		{Key: "ctrl+f", Help: "page down", Command: "page-down"},
		{Key: "ctrl+b", Help: "page up", Command: "page-up"},
		{Key: "shift+left", Help: "focus left", Command: "focus-left", Capture: true},
		{Key: "shift+right", Help: "focus right", Command: "focus-right", Capture: true},
		{Key: "shift+up", Help: "focus up", Command: "focus-up", Capture: true},
		{Key: "shift+down", Help: "focus down", Command: "focus-down", Capture: true},
		{Key: "alt+shift+up", Help: "move pane up", Command: "move-pane-up"},
		{Key: "alt+shift+down", Help: "move pane down", Command: "move-pane-down"},
		{Key: "alt+shift+left", Help: "move pane left", Command: "move-pane-left"},
		{Key: "alt+shift+right", Help: "move pane right", Command: "move-pane-right"},
		{Key: "tab", Help: "switch panel", Command: "toggle-panel-focus", Visible: true},
		{Key: "shift+tab", Help: "next split", Command: "focus-next-split"},
		{Key: "%", Help: "layout", Command: "toggle-orientation", Visible: true},
		{Key: "0", Help: "line start", Command: "scroll-home"},
		{Key: "$", Help: "line end", Command: "scroll-end"},

		// ── Global, hidden from statusbar (default) ──
		{Key: ":", Help: "resource picker", Command: "resource-picker"},
		{Key: "esc", Help: "close/clear", Command: "clear-overlay"},
		{Key: "ctrl+w", Help: "close panel", Command: "close-current-panel", Visible: true},
		{Key: "ctrl+r", Help: "reload", Command: "reload-all"},
		{Key: "j", Help: "down", Command: "cursor-down"},
		{Key: "k", Help: "up", Command: "cursor-up"},
		{Key: "h", Help: "scroll left", Command: "scroll-left"},
		{Key: "l", Help: "scroll right", Command: "scroll-right"},
		{Key: "up", Help: "up", Command: "cursor-up"},
		{Key: "down", Help: "down", Command: "cursor-down"},
		{Key: "left", Help: "scroll left", Command: "scroll-left"},
		{Key: "right", Help: "scroll right", Command: "scroll-right"},
		{Key: "n", Help: "next match", Command: "search-next"},
		{Key: "N", Help: "prev match", Command: "search-prev"},
		{Key: "/", Help: "search", Command: "search-open", Visible: true},
		{Key: "ctrl+/", Help: "filter", Command: "filter-open"},
		{Key: "|", Help: "filter", Command: "filter-open", Visible: true},
		{Key: "?", Help: "help", Command: "help"},

		// ── Resources scope ──
		{Key: "enter", Help: "detail", Command: "enter-detail", Scope: "resources"},
		{Key: "backspace", Help: "parent", Command: "nav-parent", Scope: "resources"},
		{Key: "space", Help: "select", Command: "toggle-select", Scope: "resources"},
		{Key: "ctrl+a", Help: "select all", Command: "select-all", Scope: "resources"},
		{Key: "pgdown", Help: "page down", Command: "page-down", Scope: "resources"},
		{Key: "pgup", Help: "page up", Command: "page-up", Scope: "resources"},
		{Key: "home", Help: "top", Command: "cursor-top", Scope: "resources"},
		{Key: "end", Help: "bottom", Command: "cursor-bottom", Scope: "resources"},
		{Key: "S", Help: "sort", Scope: "resources", Visible: true, Keys: []Binding{
			{Key: "n", Help: "by name", Command: "sort-NAME"},
			{Key: "N", Help: "by namespace", Command: "sort-NAMESPACE"},
			{Key: "a", Help: "by age", Command: "sort-AGE"},
			{Key: "s", Help: "by status", Command: "sort-STATUS"},
			// Shift-for-the-second-claimant, as with g i / g I: lowercase "s" is
			// already status, and without this entry the issues queue's default
			// SEVERITY order is one-way — sorting by NAME or AGE could never be
			// undone (and S s is an inert no-op there, since the queue has no
			// STATUS column).
			{Key: "S", Help: "by severity", Command: "sort-SEVERITY", For: []string{"issues"}},
			// The all view's DefaultSort is KIND, so like SEVERITY above it needs
			// a bound sort-KIND or the default grouping could never be restored.
			{Key: "k", Help: "by kind", Command: "sort-KIND", For: []string{"helmmanifest", "all"}},
		}},

		// ── Details scope ──
		{Key: "x", Help: "env resolve", Command: "toggle-env-resolve", Scope: "details",
			For: []string{"pods", "secrets", "containers", "helmmanifest", "deployments", "statefulsets", "daemonsets"}, Visible: true},
		{Key: "w", Help: "wrap", Command: "toggle-wrap", Scope: "details", Visible: true},
		{Key: "alt+e", Help: "header", Command: "toggle-header", Scope: "details", Visible: true},
		{Key: "r", Help: "refresh", Command: "refresh-detail", Scope: "details"},
		{Key: "esc", Help: "close/clear", Command: "clear-overlay", Scope: "details"},
		{Key: "pgdown", Help: "page down", Command: "page-down", Scope: "details"},
		{Key: "pgup", Help: "page up", Command: "page-up", Scope: "details"},
		{Key: "home", Help: "top", Command: "cursor-top", Scope: "details"},
		{Key: "end", Help: "bottom", Command: "cursor-bottom", Scope: "details"},

		// ── Log pager controls ──
		{Key: "a", Help: "autoscroll", Command: "toggle-autoscroll", Scope: "logs", Visible: true},
		{Key: "s", Help: "syntax", Command: "toggle-log-syntax", Scope: "logs", Visible: true},
		{Key: "C", Help: "container", Command: "select-container", Scope: "logs", Visible: true},
		{Key: "t", Help: "time range", Command: "select-time-range", Scope: "logs", Visible: true},
		{Key: "enter", Help: "mark", Command: "log-insert-marker", Scope: "logs"},
		{Key: "ctrl+s", Help: "save logs", Command: "save-logs", Scope: "logs", Visible: true},
		{Key: "ctrl+shift+s", Help: "save & open logs", Command: "save-and-open-logs", Scope: "logs", Visible: true},

		// ── Terminal scope ──
		// Applies to a focused terminal pane. A LIVE terminal never reaches the
		// trie — its keys are owned by the pane's tmux-style prefix machine
		// (routeTerminalKey intercepts before the trie). These bindings therefore
		// govern an EXITED terminal pane (a frozen, closeable split) and drive the
		// statusbar/help hints for any focused terminal. They reuse the same
		// command strings prefix-nav dispatches (routeTerminalKey runs
		// focus-{left,right,up,down} for ctrl+a h/l/k/j, exactly as the captured
		// shift+arrow bindings do), so the two paths stay in lockstep —
		// orientation-aware, and able to reach the detail panel.
		// close-current-panel / toggle-zoom / focus moves are already
		// bound globally; these scope entries make them discoverable in help and
		// give the exited pane its own visible hint group.
		{Key: "ctrl+w", Help: "close", Command: "close-current-panel", Scope: "terminal", Visible: true},
		// Capture here is redundant: IsCaptured ignores scope and the global
		// alt+z entry (above) already marks the key captured. This scoped entry is
		// kept only to drive the terminal help/statusbar hint.
		{Key: "alt+z", Help: "zoom", Command: "toggle-zoom", Scope: "terminal", Capture: true, Visible: true},
		{Key: "pgup", Help: "scroll up", Command: "page-up", Scope: "terminal", Visible: true},
		{Key: "pgdown", Help: "scroll down", Command: "page-down", Scope: "terminal", Visible: true},

		// ── Resource-specific ──
		{Key: "l", Help: "logs", Command: "view-logs-focused",
			For: []string{"pods", "containers"}, Visible: true},
		{Key: "i", Help: "set image", Command: "set-image",
			For: []string{"pods", "containers", "deployments", "statefulsets", "daemonsets"}, Visible: true},
		{Key: "s", Help: "scale", Command: "scale", Scope: "resources",
			For: []string{"deployments", "statefulsets"}, Visible: true},
		{Key: "R", Help: "rollout restart", Command: "rollout-restart",
			For: []string{"deployments", "statefulsets", "daemonsets"}, Visible: true},
		{Key: "R", Help: "rollback", Command: "helm-rollback",
			For: []string{"helmreleases"}, Visible: true},
		{Key: "C", Help: "set chart", Command: "helm-set-chart",
			For: []string{"helmreleases"}, Visible: true},
		{Key: "v", Help: "values", Command: "view-helm-values-user",
			For: []string{"helmreleases"}, Visible: true},
		{Key: "V", Help: "all values", Command: "view-helm-values-all",
			For: []string{"helmreleases"}, Visible: true},
		{Key: "s", Help: "exec", Scope: "resources", Visible: true,
			For: []string{"pods", "containers", "nodes"}, Keys: []Binding{
				{Key: "d", Help: "debug", Command: "debug"},
				{Key: "p", Help: "debug privileged", Command: "debug-privileged"},
				{Key: "s", Help: "exec", Command: "exec",
					For: []string{"pods", "containers"}, Visible: true},
			}},
		{Key: "f", Help: "port-forward", Command: "port-forward", For: []string{"pods", "containers"}},
		{Key: "F", Help: "port-forwards", Scope: "resources", Command: "split-portforwards",
			For: []string{"pods", "containers"}, Visible: true},
	}
}

// DefaultKeyTrie returns a KeyTrie with default bindings for the most common
// context (global + pods merged). Used by existing tests.
func DefaultKeyTrie() *KeyTrie {
	bs := NewBindingSet(DefaultBindings())
	return bs.TrieFor("resources", "pods")
}
