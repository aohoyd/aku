package helm

import (
	"testing"
	"time"

	"github.com/aohoyd/aku/internal/editor"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/kube"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
)

// TestNewConfigFlagsSetsNamespace guards the namespace-propagation fix: mutating
// Helm actions resolve the target namespace for manifest resources from
// ConfigFlags.Namespace, so it must carry the release namespace (not just be
// passed to cfg.Init). A nil flag would default to the kubeconfig's current
// namespace and break uninstall/rollback/upgrade for releases elsewhere.
func TestNewConfigFlagsSetsNamespace(t *testing.T) {
	cfg := &rest.Config{Host: "https://example.test"}

	flags := newConfigFlags(cfg, "kube-system")

	if flags.Namespace == nil {
		t.Fatal("expected Namespace to be set, got nil")
	}
	if *flags.Namespace != "kube-system" {
		t.Fatalf("expected namespace kube-system, got %s", *flags.Namespace)
	}
	if flags.WrapConfigFn == nil {
		t.Fatal("expected WrapConfigFn to be set")
	}
	if got := flags.WrapConfigFn(nil); got != cfg {
		t.Fatalf("expected WrapConfigFn to return the supplied rest.Config")
	}
}

// TestNewUpgradeAction guards the wait-strategy choice for the values-edit
// loop: the upgrade must not wait for readiness (HookOnlyStrategy, helm CLI's
// no-`--wait` default) because it runs under editor.ApplyTimeout on the
// tea.Exec path, where a readiness watch would outlive the budget and a
// cancelled wait could mark a healthy release failed.
func TestNewUpgradeAction(t *testing.T) {
	up := newUpgradeAction(new(action.Configuration), "kube-system")

	if up.WaitStrategy != kube.HookOnlyStrategy {
		t.Fatalf("expected WaitStrategy %q, got %q", kube.HookOnlyStrategy, up.WaitStrategy)
	}
	if up.Namespace != "kube-system" {
		t.Fatalf("expected namespace kube-system, got %q", up.Namespace)
	}
	if up.ReuseValues {
		t.Fatal("expected ReuseValues to be false")
	}
}

// TestTimeoutConfig guards that the request-level timeout used for GetValues
// lands on a copy: mutating the shared config would kill the long-running
// StatusWatcherStrategy watches of Rollback/Uninstall/ListReleases.
func TestTimeoutConfig(t *testing.T) {
	orig := &rest.Config{Host: "https://example.test"}

	got := timeoutConfig(orig, editor.ApplyTimeout)

	if got == orig {
		t.Fatal("expected a copy, got the original pointer")
	}
	if got.Timeout != editor.ApplyTimeout {
		t.Fatalf("expected Timeout %v, got %v", editor.ApplyTimeout, got.Timeout)
	}
	if got.Host != orig.Host {
		t.Fatalf("expected Host preserved, got %q", got.Host)
	}
	if orig.Timeout != 0 {
		t.Fatalf("original config mutated: Timeout=%v", orig.Timeout)
	}
}

// TestUpgradeRestConfigTimeout guards that the values-edit upgrade builds its
// action config from a request-bounded rest config, just like GetValues: on the
// tea.Exec-suspended path an unresponsive API server (cfg.Init discovery, the
// pre-upgrade action.Get, storage reads) must not hang the frozen TUI. The
// timeout must land on a copy so the shared config backing Rollback/Uninstall/
// ListReleases keeps its unbounded StatusWatcherStrategy watches.
func TestUpgradeRestConfigTimeout(t *testing.T) {
	orig := &rest.Config{Host: "https://example.test"}
	c := &liveClient{restConfig: orig}

	got := c.upgradeRestConfig()

	if got == orig {
		t.Fatal("expected a copy, got the original pointer")
	}
	if got.Timeout != editor.ApplyTimeout {
		t.Fatalf("expected Timeout %v, got %v", editor.ApplyTimeout, got.Timeout)
	}
	if got.Host != orig.Host {
		t.Fatalf("expected Host preserved, got %q", got.Host)
	}
	if orig.Timeout != 0 {
		t.Fatalf("shared restConfig mutated: Timeout=%v", orig.Timeout)
	}
}

func TestReleaseToUnstructured(t *testing.T) {
	r := ReleaseInfo{
		Name:       "my-release",
		Namespace:  "default",
		Revision:   3,
		Chart:      "nginx-1.2.3",
		AppVersion: "1.25.0",
		Status:     "deployed",
		Updated:    time.Date(2026, 3, 6, 12, 0, 0, 0, time.UTC),
		Manifest:   "apiVersion: v1\nkind: Service\nmetadata:\n  name: nginx",
	}

	obj := ReleaseToUnstructured(r)

	if obj.GetName() != "my-release" {
		t.Fatalf("expected name my-release, got %s", obj.GetName())
	}
	if obj.GetNamespace() != "default" {
		t.Fatalf("expected namespace default, got %s", obj.GetNamespace())
	}

	rev, _, _ := unstructured.NestedString(obj.Object, "revision")
	if rev != "3" {
		t.Fatalf("expected revision '3', got %s", rev)
	}

	chart, _, _ := unstructured.NestedString(obj.Object, "chart")
	if chart != "nginx-1.2.3" {
		t.Fatalf("expected chart nginx-1.2.3, got %s", chart)
	}

	status, _, _ := unstructured.NestedString(obj.Object, "status")
	if status != "deployed" {
		t.Fatalf("expected status deployed, got %s", status)
	}

	manifest, _, _ := unstructured.NestedString(obj.Object, "_manifest")
	if manifest == "" {
		t.Fatal("expected _manifest to be set")
	}
}
