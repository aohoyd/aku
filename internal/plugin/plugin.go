package plugin

import (
	"context"

	"github.com/aohoyd/aku/internal/k8s"
	"github.com/aohoyd/aku/internal/render"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Cluster is the per-call context a plugin needs to serve describe and
// drill-down requests against a specific cluster's data. The app layer supplies
// it from the focused pane's cluster at call time, so a single plugin instance
// (registered once) can serve any cluster.
//
// The interface is intentionally narrow and depends only on *k8s.Store and
// *k8s.Discovery, which this package already imports. This avoids importing the
// internal/cluster package here (which would create an import cycle, since
// cluster imports k8s and app imports both). *cluster.Cluster satisfies this
// interface structurally because it exposes Store() and Discovery() methods.
type Cluster interface {
	Store() *k8s.Store
	Discovery() *k8s.Discovery
}

// StoreOf returns cl.Store(), tolerating a nil Cluster (e.g. a call site that
// has no cluster wired yet) so callers can guard with a single nil check.
func StoreOf(cl Cluster) *k8s.Store {
	if cl == nil {
		return nil
	}
	return cl.Store()
}

// DiscoveryOf returns cl.Discovery(), tolerating a nil Cluster the same way as
// StoreOf.
func DiscoveryOf(cl Cluster) *k8s.Discovery {
	if cl == nil {
		return nil
	}
	return cl.Discovery()
}

// MarshalYAML serialises an Unstructured object to YAML, stripping noisy
// fields like metadata.managedFields to match kubectl's default behaviour.
func MarshalYAML(obj *unstructured.Unstructured) (render.Content, error) {
	clean := obj.DeepCopy()
	if md, ok := clean.Object["metadata"].(map[string]any); ok {
		delete(md, "managedFields")
	}
	return render.YAML(clean.Object)
}

// Base is an embeddable struct supplying the trivial YAML method shared by
// nearly every resource plugin. Embed it to satisfy the ResourcePlugin YAML
// requirement without restating the one-line body; override the method for
// custom serialisation (e.g. containers, helmreleases).
type Base struct{}

// YAML serialises obj via MarshalYAML (the default for most plugins).
func (Base) YAML(obj *unstructured.Unstructured) (render.Content, error) {
	return MarshalYAML(obj)
}

// ResourcePlugin is the contract every resource type must satisfy.
type ResourcePlugin interface {
	Name() string
	ShortName() string
	GVR() schema.GroupVersionResource
	IsClusterScoped() bool

	Columns() []Column
	Row(obj *unstructured.Unstructured) []string

	YAML(obj *unstructured.Unstructured) (render.Content, error)
	Describe(ctx context.Context, obj *unstructured.Unstructured) (render.Content, error)
}

// Sortable is an optional interface plugins may implement to provide sort keys
// for their columns. If a plugin does not implement Sortable, ResourceList
// falls back to built-in defaults for NAME and AGE columns.
//
// The column parameter is always the upper-cased Column.Title (e.g. "STATUS").
// Return "" from SortValue to fall back to built-in handling for that column.
type Sortable interface {
	SortValue(obj *unstructured.Unstructured, column string) string
}

// SortPreference specifies a plugin's preferred default sort.
type SortPreference struct {
	Column    string
	Ascending bool
}

// DefaultSorter is an optional interface plugins may implement to override
// the default sort column. If not implemented, NAME ascending is used.
type DefaultSorter interface {
	DefaultSort() SortPreference
}

// Uncoverable is an optional interface plugins may implement to provide a
// describe view with resolved/uncovered environment variable values.
// The app layer probes for this interface via type assertion.
//
// The Cluster argument supplies the store/discovery for the cluster the request
// targets (the focused pane's cluster), so the plugin reads live objects from
// the correct cluster rather than a store baked in at construction time.
type Uncoverable interface {
	DescribeUncovered(ctx context.Context, cl Cluster, obj *unstructured.Unstructured) (render.Content, error)
}

// DrillDowner is an optional interface for plugins that show child resources on Enter.
//
// The Cluster argument supplies the store/discovery for the cluster the request
// targets (the focused pane's cluster).
type DrillDowner interface {
	DrillDown(cl Cluster, obj *unstructured.Unstructured) (ResourcePlugin, []*unstructured.Unstructured)
}

// DrillUp is an optional interface for plugins that navigate to a resource's
// logical parent on Backspace. It is the inverse of DrillDowner: where DrillDown
// returns child resources, DrillUp returns the single parent.
//
// The resolution strategy is implementation-specific: ownerReference-based for
// workload controllers (e.g. delegating to workload.FindParentByOwnerRef), or
// another relationship such as a label-based lookup for non-owned parents
// (e.g. endpointslices → service via workload.FindServiceForEndpointSlice, a
// kubernetes.io/service-name label match, not an ownerReference).
//
// The Cluster argument supplies the store/discovery for the cluster the request
// targets (the focused pane's cluster). Returns (nil, nil) when there is no
// navigable parent (no resolvable relationship, an unresolvable parent kind, or
// no registered plugin for the parent). The returned object may be nil even when
// the plugin is non-nil — the parent's store bucket may not be synced yet — in
// which case the caller pushes an empty view that fills asynchronously.
type DrillUp interface {
	DrillUp(cl Cluster, obj *unstructured.Unstructured) (ResourcePlugin, *unstructured.Unstructured)
}

// NodeLinker is an optional interface for plugins whose objects are scheduled
// onto a Node and can navigate to that hosting Node. It mirrors DrillUp but
// follows spec.nodeName rather than metadata.ownerReferences: where DrillUp
// returns the owning parent, GoToNode returns the Node the object runs on.
//
// The Cluster argument supplies the store/discovery for the cluster the request
// targets (the focused pane's cluster). Implementations typically delegate to
// workload.FindNodeForPod. Returns (nil, nil) when there is no navigable node
// (empty spec.nodeName, or no registered nodes plugin). The returned object may
// be nil even when the plugin is non-nil — the nodes store bucket may not be
// synced yet — in which case the caller pushes an empty view that fills
// asynchronously.
type NodeLinker interface {
	GoToNode(cl Cluster, obj *unstructured.Unstructured) (ResourcePlugin, *unstructured.Unstructured)
}

// EventSubject is an optional interface for plugins whose rows are proxies for a
// different object. The describe path's event lookup targets the returned subject
// instead of the row, since a proxy row's own name and GVR match no events.
//
// Events are appended by the app, not by any plugin's Describe (they need a store,
// which Describe has no argument for), and the app resolves the kind to match on
// from the pane plugin's own GVR. For a proxy row — an issues-queue finding, say,
// whose GVR is synthetic and whose name is a composite — that resolves to nothing
// and the events block is silently skipped. Reporting the real (gvr, name) here
// redirects the lookup at the resource the row is about.
//
// ok is false for any row whose subject cannot be determined (a malformed or
// missing back-reference), in which case the app falls back to the row itself.
type EventSubject interface {
	EventSubject(obj *unstructured.Unstructured) (gvr schema.GroupVersionResource, name string, ok bool)
}

// Sourcer is an OPTIONAL interface for synthetic plugins whose rows stand for a
// real object of another kind — the `all` table, whose row is a Pod or a
// Deployment wearing a `_ktui/v1/all` wrapper. Source returns the owning plugin
// and the live object a row proxies, so MUTATING commands (delete, edit) act on
// that object: without it the app would issue the request against the synthetic
// GVR, which names no API resource, and the only honest fallback is to refuse.
//
// Targets in one pane may be heterogeneous (a pod and a deployment selected
// together), so callers must resolve per row, never once per pane. ok is false
// for a row whose source cannot be determined (a malformed or missing
// back-reference); callers must then skip the row rather than guess.
type Sourcer interface {
	Source(obj *unstructured.Unstructured) (ResourcePlugin, *unstructured.Unstructured, bool)
}

// Detector is an OPTIONAL interface for plugins whose problems need
// cross-object lookups — does the Secret this pod names actually exist? does
// this Service select any ready pod? — or that can report more than one problem
// about a single object. It is discovered by type assertion like every other
// optional interface here, never registered.
//
// Detect APPENDS to RowHealth; it does not replace it. A plugin implementing the
// health interfaces AND Detector contributes its synthesised health finding
// *and* everything Detect returns: a crashlooping pod that also names a missing
// Secret is two findings, and the issues pipeline's dedupe pass — not the plugin
// — decides whether one subsumes the other. Reading the contract the other way
// round (Detector replaces RowHealth) deletes every crashloop / ImagePullBackOff
// / OOMKilled row the moment a plugin gains Detect, so adding a detector would
// produce strictly FEWER rows than before.
//
// The corollary is that a detector MUST NOT re-emit a category its own RowHealth
// already reports. Both sources are appended verbatim, so a detector that
// re-derives crashloop yields two findings for one problem; they carry the same
// subject and category but different fingerprints, which is exactly the shape
// the fold is required to keep apart, and the queue shows the incident twice.
// Detect is for what RowHealth structurally cannot see.
//
// The Cluster argument supplies the store/discovery for the cluster the request
// targets (the focused pane's cluster), so one registered instance serves every
// pane. It may be nil and its Store() may be nil — a degraded connection — in
// which case implementations return nil rather than panicking. Note that a
// missing object read out of an unsynced or never-subscribed bucket is NOT
// evidence of absence; a detector that treats it as such fabricates a finding
// for every reference in the cluster the moment RBAC denies the list.
//
// Returning nil or an empty slice means "nothing detected". Every returned
// Finding must satisfy Finding.Valid. Detect runs over every cached object of
// its kind on every scan, so it must be cheap and must issue no API calls: read
// the informer cache through cl.Store() only.
type Detector interface {
	Detect(cl Cluster, obj *unstructured.Unstructured) []Finding
}

// HealthCategorizer is an OPTIONAL third companion to HealthReporter and
// HealthReasoner, completing the triple: RowHealth says how bad a row is,
// HealthReason says why in the cluster's own words, and HealthCategory says
// which stable problem family that reason belongs to. The issues queue
// synthesises one Finding from all three whenever RowHealth is non-Healthy. Like
// the other two it is discovered by type assertion, so a plugin may implement
// HealthReporter alone and simply contribute no classification.
//
// It exists so that classification stays with the kind — the standing invariant
// that a kind's health logic is never re-implemented inside
// internal/plugins/issues. The rejected alternative was a (kind, reason) →
// Category map in the issues package, which would have to be kept in sync by
// hand against six plugins' status derivations, and which the pods plugin
// defeats outright: computePodStatus returns arbitrary kubelet reasons plus
// generated forms such as "Init:Signal:9" and "ExitCode:137", so the mapping is
// only decidable at the point the reason is derived.
//
// Implementations must hold the same biconditional HealthReason holds:
// HealthCategory returns "" exactly when RowHealth returns Healthy. Derive it
// from the same code path that derives the reason — ideally the same switch — so
// the two cannot disagree. Because those vocabularies are open-ended, a
// non-Healthy object whose reason maps to no defined Category must return
// CategoryUnknown, never "": "" means healthy, and conflating the two silently
// drops a genuinely broken object from the queue.
type HealthCategorizer interface {
	HealthCategory(obj *unstructured.Unstructured) Category
}

// GoToer is an optional interface for plugins that navigate to a different resource view on Enter.
type GoToer interface {
	GoTo(obj *unstructured.Unstructured) (resourceName string, namespace string, ok bool)
}

// Commander lets a plugin map Enter on a row to an app command string.
//
// Enter precedence: Commander is checked FIRST. If it returns ok=true, the
// returned cmd string is dispatched through executeCommand and no further
// handling occurs. If ok=false, Enter falls through to GoToer (navigate to a
// different resource view), and if that does not apply either, to the default
// drill-down / enter-detail behavior.
type Commander interface {
	Command(obj *unstructured.Unstructured) (cmd string, ok bool)
}

// PaneCountSetter is an optional interface a self-populating plugin may
// implement to receive the current per-context pane counts. The app layer
// pushes the counts in (App.distinctPaneContexts) via SetPaneCounts before/while
// the view is shown, so the plugin can render a per-context pane count without
// holding a back-reference to the app. A nil map is treated as all-zero.
type PaneCountSetter interface {
	SetPaneCounts(map[string]int)
}

// SelfPopulating is an optional interface for plugins that manage their own
// object list instead of using the k8s.Store informer system.
// Used by synthetic views like api-resources that don't watch real K8s resources.
type SelfPopulating interface {
	Objects() []*unstructured.Unstructured
}

// ClusterPopulating is SelfPopulating for plugins whose rows are DERIVED from a
// specific cluster and namespace rather than from process-local state. Synthetic
// views that aggregate live cluster data (e.g. the issues triage queue, which
// scans several GVRs out of the pane's store) implement this instead of
// SelfPopulating, because Objects() has no way to know which pane is asking.
//
// The Cluster is supplied per call, exactly like DrillDowner and Uncoverable, so
// one registered instance serves every pane. Implementations MUST therefore be
// stateless: the alternative — a SetCluster(cl, ns) push setter in the style of
// PaneCountSetter — would store per-pane state on the single shared instance, and
// two panes on different clusters (or different namespaces) would race with
// last-write-wins.
//
// The Cluster may be nil, and its Store() may be nil (a degraded connection).
// Implementations decide how to degrade — typically returning nil rows — because
// only the plugin knows whether it has anything meaningful to show without a
// cluster.
//
// nil and a non-nil empty slice are different answers: nil means "could not
// produce rows" and must leave an already-populated pane untouched for the next
// tick to retry, while an empty non-nil slice means "produced rows, there are
// none" and clears the pane. Return nil only for the degraded cases above; a
// successful pass that finds nothing must return non-nil.
//
// Callers never test that nil themselves — Populate converts it into
// PopulateUnavailable, which is what every read site branches on.
type ClusterPopulating interface {
	ObjectsFor(cl Cluster, namespace string) []*unstructured.Unstructured
}

// PopulateStatus is Populate's answer to "who supplies this pane's rows, and did
// they arrive?". It exists so the nil-vs-empty contract on ClusterPopulating lives
// in one helper instead of being re-derived (or, as happened once, silently
// dropped) at each call site.
type PopulateStatus int

const (
	// PopulateNotSupported: the plugin supplies no rows of its own, so the caller
	// must read the k8s.Store informer cache instead. The returned slice is nil.
	PopulateNotSupported PopulateStatus = iota

	// PopulateRows: the plugin produced its rows. Possibly zero of them, which is a
	// real answer — a caller that writes rows into a pane should push the slice as
	// it is, clearing whatever the pane was showing.
	PopulateRows

	// PopulateUnavailable: the plugin supplies its own rows but could not produce
	// any right now — a ClusterPopulating plugin returned nil because it has no
	// cluster, no store, or a connection mid-re-dial. The returned slice is nil and
	// a caller that writes rows into a pane MUST skip SetObjects, leaving the pane's
	// current rows in place for the next tick to refresh. Blanking instead would
	// turn "no data yet" into "nothing is broken", which for the issues triage queue
	// is the one lie it must not tell. Callers that only READ the rows (e.g.
	// resolveSnapSourceObject scanning for a name) can treat this exactly like an
	// empty result.
	PopulateUnavailable
)

// Supplies reports whether the plugin supplies its own rows at all, i.e. whether
// the caller must NOT fall back to the informer store. True for both PopulateRows
// and PopulateUnavailable.
func (s PopulateStatus) Supplies() bool { return s != PopulateNotSupported }

// Populate is the single entry point every "who supplies this pane's rows?" call
// site should use. It prefers ClusterPopulating (rows scoped to the calling
// pane's cluster + namespace) and falls back to SelfPopulating (rows independent
// of any cluster), reporting PopulateNotSupported when the plugin populates
// neither way — which means the caller must read the k8s.Store informer cache
// instead.
//
// cl and ns are forwarded untouched, including a nil cl; see ClusterPopulating
// for why the helper must not normalise them.
//
// The two interfaces differ in what a nil slice means, and that difference is
// exactly what the status encodes. A ClusterPopulating nil is "could not produce
// rows" (PopulateUnavailable). A SelfPopulating nil has always simply meant "no
// rows" — several implementors return nil when their backing list is empty — so it
// is reported as PopulateRows and those plugins are unaffected by the distinction.
func Populate(p ResourcePlugin, cl Cluster, ns string) ([]*unstructured.Unstructured, PopulateStatus) {
	if cp, ok := p.(ClusterPopulating); ok {
		objs := cp.ObjectsFor(cl, ns)
		if objs == nil {
			return nil, PopulateUnavailable
		}
		return objs, PopulateRows
	}
	if sp, ok := p.(SelfPopulating); ok {
		return sp.Objects(), PopulateRows
	}
	return nil, PopulateNotSupported
}

// Refreshable is an optional interface for SelfPopulating plugins that need
// to re-fetch data when the namespace changes.
type Refreshable interface {
	Refresh(namespace string)
}

// Column defines a table column.
type Column struct {
	Title string
	Width int
	Flex  bool
}
