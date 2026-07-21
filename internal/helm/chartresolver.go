package helm

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/aohoyd/aku/internal/editor"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/registry"
)

// ChartResolver resolves a chart reference to a fully-loaded chart with dependencies.
// Returns (nil, nil) if no chart reference is configured (fallback to stored chart).
type ChartResolver interface {
	Resolve(namespace, releaseName, version string) (*chart.Chart, error)
}

type configChartResolver struct {
	charts map[string]map[string]string
}

// NewConfigChartResolver creates a ChartResolver backed by the config's charts map.
// The map is read live — mutations via Config.SetChartRef are immediately visible.
func NewConfigChartResolver(charts map[string]map[string]string) ChartResolver {
	return &configChartResolver{charts: charts}
}

func (r *configChartResolver) Resolve(namespace, releaseName, version string) (*chart.Chart, error) {
	if r.charts == nil {
		return nil, nil
	}
	nsCharts, ok := r.charts[namespace]
	if !ok {
		return nil, nil
	}
	ref, ok := nsCharts[releaseName]
	if !ok || ref == "" {
		return nil, nil
	}

	if strings.HasPrefix(ref, "oci://") {
		return r.loadOCI(ref, version)
	}
	if strings.HasPrefix(ref, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolve home dir: %w", err)
		}
		ref = filepath.Join(home, ref[2:])
	}
	return loader.Load(ref)
}

// stripOCITag removes the tag suffix (e.g. ":1.0.0") from an OCI reference,
// preserving any port number in the registry host.
func stripOCITag(ref string) string {
	base := strings.TrimPrefix(ref, "oci://")
	lastSlash := strings.LastIndex(base, "/")
	lastColon := strings.LastIndex(base, ":")
	// A colon is a tag separator only if it appears after the last slash
	// (or if there is no slash at all, e.g. "registry.example.com:latest").
	if lastColon >= 0 && lastColon > lastSlash {
		base = base[:lastColon]
	}
	return "oci://" + base
}

// ociHTTPClient bounds the OCI registry round-trip performed by loadOCI. Chart
// pulls run on the tea.Exec values-edit path where the whole TUI is frozen, so
// an unreachable or slow registry must not hang the app forever.
// registry.Client.Pull has no context-aware variant in helm v4, so — mirroring
// timeoutConfig for the apiserver calls — the bound lives on the HTTP client:
// the ORAS authorizer uses this exact client for every remote request, so its
// Timeout caps each pull at the same editor.ApplyTimeout budget.
func ociHTTPClient() *http.Client {
	return &http.Client{Timeout: editor.ApplyTimeout}
}

func (r *configChartResolver) loadOCI(ref, version string) (*chart.Chart, error) {
	client, err := registry.NewClient(registry.ClientOptHTTPClient(ociHTTPClient()))
	if err != nil {
		return nil, fmt.Errorf("registry client: %w", err)
	}
	// Append version as tag, stripping any existing tag first
	pullRef := ref
	if version != "" {
		pullRef = stripOCITag(ref) + ":" + version
	}
	result, err := client.Pull(pullRef, registry.PullOptWithChart(true))
	if err != nil {
		return nil, fmt.Errorf("registry pull %s: %w", pullRef, err)
	}
	if result.Chart == nil {
		return nil, fmt.Errorf("registry pull returned no chart data for %s", pullRef)
	}
	return loader.LoadArchive(bytes.NewBuffer(result.Chart.Data))
}
