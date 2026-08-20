package plugin

import (
	"testing"

	"github.com/aohoyd/aku/internal/k8s"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// fakeCluster is a minimal Cluster used only to prove that Populate forwards
// the very value it was handed (pointer identity), never a substitute or a
// nil-normalised stand-in.
type fakeCluster struct {
	store *k8s.Store
}

func (c *fakeCluster) Store() *k8s.Store         { return c.store }
func (c *fakeCluster) Discovery() *k8s.Discovery { return nil }

// clusterPopulatingPlugin implements ClusterPopulating (and nothing else
// optional), recording the arguments it was called with so tests can assert
// they arrive unmodified.
type clusterPopulatingPlugin struct {
	mockPlugin
	objs  []*unstructured.Unstructured
	calls int
	gotCl Cluster
	gotNS string
}

func (p *clusterPopulatingPlugin) ObjectsFor(cl Cluster, namespace string) []*unstructured.Unstructured {
	p.calls++
	p.gotCl = cl
	p.gotNS = namespace
	return p.objs
}

// selfPopulatingPlugin implements SelfPopulating only.
type selfPopulatingPlugin struct {
	mockPlugin
	objs  []*unstructured.Unstructured
	calls int
}

func (p *selfPopulatingPlugin) Objects() []*unstructured.Unstructured {
	p.calls++
	return p.objs
}

// bothPopulatingPlugin implements BOTH interfaces, which is the precedence case:
// ClusterPopulating must win, because it is the only one of the two that can
// scope its rows to the calling pane's cluster and namespace.
type bothPopulatingPlugin struct {
	clusterPopulatingPlugin
	selfObjs  []*unstructured.Unstructured
	selfCalls int
}

func (p *bothPopulatingPlugin) Objects() []*unstructured.Unstructured {
	p.selfCalls++
	return p.selfObjs
}

func testObj(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": name},
	}}
}

func objNames(objs []*unstructured.Unstructured) []string {
	if objs == nil {
		return nil
	}
	names := make([]string, 0, len(objs))
	for _, o := range objs {
		names = append(names, o.GetName())
	}
	return names
}

func TestPopulate(t *testing.T) {
	cl := &fakeCluster{}

	clusterOnly := &clusterPopulatingPlugin{objs: []*unstructured.Unstructured{testObj("from-cluster")}}
	selfOnly := &selfPopulatingPlugin{objs: []*unstructured.Unstructured{testObj("from-self")}}
	both := &bothPopulatingPlugin{
		clusterPopulatingPlugin: clusterPopulatingPlugin{objs: []*unstructured.Unstructured{testObj("from-cluster")}},
		selfObjs:                []*unstructured.Unstructured{testObj("from-self")},
	}
	nilClusterPlugin := &clusterPopulatingPlugin{objs: []*unstructured.Unstructured{testObj("degraded")}}
	// Returns nil rows: the ClusterPopulating "could not produce rows" answer.
	degraded := &clusterPopulatingPlugin{objs: nil}
	// Returns nil rows too, but as a SelfPopulating plugin, where nil has always
	// just meant "no rows".
	emptySelf := &selfPopulatingPlugin{objs: nil}
	neither := &mockPlugin{name: "plain"}

	tests := []struct {
		name       string
		plugin     ResourcePlugin
		cl         Cluster
		ns         string
		wantNames  []string
		wantStatus PopulateStatus
		check      func(t *testing.T)
	}{
		{
			name:       "cluster populating only",
			plugin:     clusterOnly,
			cl:         cl,
			ns:         "default",
			wantNames:  []string{"from-cluster"},
			wantStatus: PopulateRows,
			check: func(t *testing.T) {
				if clusterOnly.calls != 1 {
					t.Errorf("ObjectsFor calls = %d, want 1", clusterOnly.calls)
				}
				if clusterOnly.gotCl != Cluster(cl) {
					t.Errorf("ObjectsFor cluster = %v, want the cluster passed to Populate", clusterOnly.gotCl)
				}
				if clusterOnly.gotNS != "default" {
					t.Errorf("ObjectsFor namespace = %q, want %q", clusterOnly.gotNS, "default")
				}
			},
		},
		{
			name:       "self populating only",
			plugin:     selfOnly,
			cl:         cl,
			ns:         "default",
			wantNames:  []string{"from-self"},
			wantStatus: PopulateRows,
			check: func(t *testing.T) {
				if selfOnly.calls != 1 {
					t.Errorf("Objects calls = %d, want 1", selfOnly.calls)
				}
			},
		},
		{
			name:       "both interfaces: cluster populating wins",
			plugin:     both,
			cl:         cl,
			ns:         "kube-system",
			wantNames:  []string{"from-cluster"},
			wantStatus: PopulateRows,
			check: func(t *testing.T) {
				if both.calls != 1 {
					t.Errorf("ObjectsFor calls = %d, want 1", both.calls)
				}
				if both.selfCalls != 0 {
					t.Errorf("Objects calls = %d, want 0 (ClusterPopulating must win)", both.selfCalls)
				}
				if both.gotNS != "kube-system" {
					t.Errorf("ObjectsFor namespace = %q, want %q", both.gotNS, "kube-system")
				}
			},
		},
		{
			// The helper must not second-guess a nil cluster: only the plugin
			// knows how to degrade (empty rows, cached rows, a placeholder).
			name:       "nil cluster is forwarded as-is",
			plugin:     nilClusterPlugin,
			cl:         nil,
			ns:         "",
			wantNames:  []string{"degraded"},
			wantStatus: PopulateRows,
			check: func(t *testing.T) {
				if nilClusterPlugin.calls != 1 {
					t.Errorf("ObjectsFor calls = %d, want 1 (nil cluster must still reach the plugin)", nilClusterPlugin.calls)
				}
				if nilClusterPlugin.gotCl != nil {
					t.Errorf("ObjectsFor cluster = %v, want nil", nilClusterPlugin.gotCl)
				}
			},
		},
		{
			// nil rows from a ClusterPopulating plugin are "could not produce rows",
			// NOT "no rows": row-writing callers must skip SetObjects on this so a
			// degraded scan cannot blank a populated pane.
			name:       "cluster populating returning nil is unavailable",
			plugin:     degraded,
			cl:         cl,
			ns:         "default",
			wantNames:  nil,
			wantStatus: PopulateUnavailable,
			check: func(t *testing.T) {
				if degraded.calls != 1 {
					t.Errorf("ObjectsFor calls = %d, want 1", degraded.calls)
				}
			},
		},
		{
			// SelfPopulating has no such distinction and must keep the old meaning:
			// nil is simply an empty list, and the pane is cleared as before.
			name:       "self populating returning nil still means zero rows",
			plugin:     emptySelf,
			cl:         cl,
			ns:         "default",
			wantNames:  nil,
			wantStatus: PopulateRows,
			check: func(t *testing.T) {
				if emptySelf.calls != 1 {
					t.Errorf("Objects calls = %d, want 1", emptySelf.calls)
				}
			},
		},
		{
			name:       "cluster populating returning empty produces rows",
			plugin:     &clusterPopulatingPlugin{objs: []*unstructured.Unstructured{}},
			cl:         cl,
			ns:         "default",
			wantNames:  nil,
			wantStatus: PopulateRows,
		},
		{
			name:       "neither interface",
			plugin:     neither,
			cl:         cl,
			ns:         "default",
			wantNames:  nil,
			wantStatus: PopulateNotSupported,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs, st := Populate(tt.plugin, tt.cl, tt.ns)
			if st != tt.wantStatus {
				t.Fatalf("Populate status = %v, want %v", st, tt.wantStatus)
			}
			if got := st.Supplies(); got != (tt.wantStatus != PopulateNotSupported) {
				t.Errorf("Supplies() = %v for status %v", got, st)
			}
			got := objNames(objs)
			if len(got) != len(tt.wantNames) {
				t.Fatalf("Populate objects = %v, want %v", got, tt.wantNames)
			}
			for i := range got {
				if got[i] != tt.wantNames[i] {
					t.Fatalf("Populate objects = %v, want %v", got, tt.wantNames)
				}
			}
			if st != PopulateRows && objs != nil {
				t.Errorf("Populate objects = %v, want nil for status %v", objs, st)
			}
			if tt.check != nil {
				tt.check(t)
			}
		})
	}
}
