package workload

import (
	"github.com/aohoyd/aku/internal/k8s"
	"github.com/aohoyd/aku/internal/plugin"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var PodsGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
var NodesGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "nodes"}

// The apps/v1 workloads, single-sourced here for the same reason ServicesGVR is
// (services.go): they are read by cross-object code that does not own them — the
// issues scan table and the services plugin's scale-to-zero check — and a second
// literal is a second thing to get wrong. DaemonSets carry no spec.replicas, so
// the scale-to-zero check skips them; the issues scan table does not.
var (
	DeploymentsGVR  = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	StatefulSetsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
	DaemonSetsGVR   = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "daemonsets"}
	ReplicaSetsGVR  = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
)

// The remaining `kubectl get all` kinds, single-sourced here for the `all`
// aggregate view (internal/plugins/all), which reads buckets it does not own.
var (
	CronJobsGVR                 = schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "cronjobs"}
	HorizontalPodAutoscalersGVR = schema.GroupVersionResource{Group: "autoscaling", Version: "v2", Resource: "horizontalpodautoscalers"}
)

func FindOwned(store *k8s.Store, gvr schema.GroupVersionResource, namespace string, ownerUID string) []*unstructured.Unstructured {
	if store == nil || ownerUID == "" {
		return nil
	}
	all := store.List(gvr, namespace)
	var matched []*unstructured.Unstructured
	for _, obj := range all {
		refs, found, _ := unstructured.NestedSlice(obj.Object, "metadata", "ownerReferences")
		if !found {
			continue
		}
		for _, ref := range refs {
			refMap, ok := ref.(map[string]any)
			if !ok {
				continue
			}
			uid, _ := refMap["uid"].(string)
			if uid == ownerUID {
				matched = append(matched, obj)
				break
			}
		}
	}
	return matched
}

func FindOwnedPods(store *k8s.Store, namespace string, ownerUID string) []*unstructured.Unstructured {
	return FindOwned(store, PodsGVR, namespace, ownerUID)
}

// FindParentByOwnerRef resolves an object's owning Kubernetes parent from its
// metadata.ownerReferences. It is the shared backend for per-plugin DrillUp
// implementations (ownerReferences are universal). The controller owner is
// preferred; if none is marked controller the first ownerReference is used.
//
// Returns (nil, nil) when: there are no ownerReferences, the owner's
// apiVersion/kind does not resolve to a GVR on this cluster, or no plugin is
// registered for that GVR. When the owner resolves to a plugin but the matching
// object is not yet in the store (informer not synced), the non-nil plugin is
// still returned with a nil object so the caller can push an empty view that
// fills asynchronously.
func FindParentByOwnerRef(cl plugin.Cluster, obj *unstructured.Unstructured) (plugin.ResourcePlugin, *unstructured.Unstructured) {
	owner, ok := ControllerRef(obj)
	if !ok {
		return nil, nil
	}
	ownerUID := owner.UID

	disc := plugin.DiscoveryOf(cl)
	if disc == nil {
		return nil, nil
	}
	gvr, ok := disc.ResolveGVR(owner.APIVersion, owner.Kind)
	if !ok {
		return nil, nil
	}

	parentPlugin, ok := plugin.ByGVR(gvr)
	if !ok || parentPlugin == nil {
		return nil, nil
	}

	namespace := obj.GetNamespace()
	if parentPlugin.IsClusterScoped() {
		namespace = ""
	}

	store := plugin.StoreOf(cl)
	if store == nil {
		return parentPlugin, nil
	}
	store.Subscribe(gvr, namespace)
	for _, candidate := range store.List(gvr, namespace) {
		if string(candidate.GetUID()) == ownerUID {
			return parentPlugin, candidate
		}
	}
	return parentPlugin, nil
}

// maxOwnerDepth bounds the ownerReference walk. Real chains are two hops
// (pod → replicaset → deployment); the cap only exists so a controller that
// writes a long or malformed chain cannot turn a per-tick scan into a long walk.
const maxOwnerDepth = 16

// FindTopOwner walks metadata.ownerReferences upward and returns the topmost
// owner that a plugin is registered for, together with that plugin. It is a
// SIBLING of FindParentByOwnerRef, not a replacement: that helper backs
// parent-ward NAVIGATION (Backspace / DrillUp), where exactly one hop is what
// the user asked for, and CLAUDE.md's nav-stack invariant pins its behaviour.
// This one backs the issues fold, where the question is a different one — "which
// workload owns this problem?" — and the answer is the workload, not whatever
// happens to sit one hop up. Without the multi-hop walk a crashlooping pod is
// attributed to its ReplicaSet, and one bad imagePullSecret on a 20-replica
// Deployment becomes 20 rows instead of one.
//
// Returns (nil, nil) when nothing above the object resolves; the caller then
// treats the object as its own subject. When an intermediate hop resolves but a
// higher one does not, the DEEPEST resolvable owner with a plugin is returned
// rather than nothing, so a partially-warm cache degrades to the ReplicaSet
// instead of collapsing the fold back onto the pod.
//
// Two behaviours differ deliberately from FindParentByOwnerRef:
//
//   - Intermediate hops need only the OBJECT, so a hop whose GVR has no
//     registered plugin is still followed. FindParentByOwnerRef gives up there
//     (plugin.ByGVR has no generic fallback), which is why iterating it would
//     stop the walk at, say, an unregistered ReplicaSet. Only the FINAL subject
//     needs a plugin, because the row reads its GVR from it.
//   - It never returns a non-nil plugin with a nil object. A navigation caller
//     wants an empty view that fills in asynchronously; a fold caller needs a
//     concrete subject to key an identity on.
//
// Owners are matched by name within the child's namespace ("" for a
// cluster-scoped owner plugin) and then cross-checked against the
// ownerReference's uid, so a recreated object reusing a name is not mistaken for
// the owner. Termination is guaranteed twice over: a visited set keyed on uid
// breaks ownerReference cycles, and maxOwnerDepth caps the rest.
//
// SUBSCRIPTION CONSEQUENCE, and it is easy to miss: the walk Subscribes each
// hop's GVR in the child's namespace. The issues view's effective watch set is
// therefore WIDER than its scan table — it also covers replicasets, jobs,
// cronjobs and any owner CRD reached from a scanned object, one bucket per
// namespace walked. Under the coarse unsubscribeGuarded those informers persist
// for the rest of the session. Subscribing is not optional: an owner that is
// never watched is never cached, so every fold would degrade one hop short.
func FindTopOwner(cl plugin.Cluster, obj *unstructured.Unstructured) (plugin.ResourcePlugin, *unstructured.Unstructured) {
	if obj == nil {
		return nil, nil
	}
	store := plugin.StoreOf(cl)
	disc := plugin.DiscoveryOf(cl)
	if store == nil || disc == nil {
		return nil, nil
	}

	// The deepest hop so far that has a registered plugin — the answer if the
	// walk stops early.
	var topPlugin plugin.ResourcePlugin
	var topObj *unstructured.Unstructured

	visited := map[string]bool{}
	if uid := string(obj.GetUID()); uid != "" {
		visited[uid] = true
	}

	current := obj
	for range maxOwnerDepth {
		// Reuse the single ownerReference picker (controller: true preferred,
		// else first) rather than re-reading the field's semantics here.
		owner, ok := ControllerRef(current)
		if !ok {
			break
		}
		name, uid := owner.Name, owner.UID

		gvr, ok := disc.ResolveGVR(owner.APIVersion, owner.Kind)
		if !ok {
			break
		}
		// Cycle guard. Prefer the uid (stable across renames); objects written
		// without one fall back to their identity within the cluster.
		key := uid
		if key == "" {
			key = gvr.String() + "/" + current.GetNamespace() + "/" + name
		}
		if visited[key] {
			break
		}
		visited[key] = true

		// A missing plugin only means "cannot be the final subject"; the hop
		// itself is still resolved and followed.
		ownerPlugin, _ := plugin.ByGVR(gvr)
		ownerObj := lookupOwnerObject(store, ownerPlugin, gvr, current.GetNamespace(), name)
		if ownerObj == nil {
			break
		}
		if uid != "" {
			if got := string(ownerObj.GetUID()); got != "" && got != uid {
				break // same name, different object — not our owner
			}
		}
		if ownerPlugin != nil {
			topPlugin, topObj = ownerPlugin, ownerObj
		}
		current = ownerObj
	}

	if topPlugin == nil {
		return nil, nil
	}
	return topPlugin, topObj
}

// lookupOwnerObject fetches one hop's owner by name, subscribing the bucket it
// reads so the object is there on a later tick even when this call misses.
// Lookup is Store.Get (an O(1) map hit that also falls back to the
// all-namespaces bucket), never Store.List: the walk runs once per member on
// every informer tick, and a per-hop List would materialise the whole bucket
// each time.
//
// An owner with no registered plugin is assumed namespaced, since the discovery
// index keeps only apiVersion/kind → GVR and not the namespaced flag. The
// consequence is bounded: a cluster-scoped owner CRD that has no plugin simply
// ends the walk, degrading to the deepest resolvable owner instead of
// misattributing the finding.
func lookupOwnerObject(store *k8s.Store, ownerPlugin plugin.ResourcePlugin, gvr schema.GroupVersionResource, childNamespace, name string) *unstructured.Unstructured {
	namespace := childNamespace
	if ownerPlugin != nil && ownerPlugin.IsClusterScoped() {
		namespace = ""
	}
	store.Subscribe(gvr, namespace)
	return store.Get(gvr, namespace, name)
}

// OwnerRef is the subset of a metadata.ownerReference every owner-ward caller
// needs. Its uid may be empty: hand-written manifests and fixtures routinely
// omit it, so callers keying on it must have a composite fallback.
type OwnerRef struct {
	APIVersion string
	Kind       string
	Name       string
	UID        string
}

// ControllerRef returns the ownerReference the owner walk would follow for obj —
// controller: true preferred, else the first entry — and false when there is
// none. It is the exported face of pickOwnerRef, so a caller that needs to know
// an object's owner WITHOUT resolving it (the issues fold memoises on this, to
// collapse a workload's replicas onto one walk) reuses the one picker instead of
// re-reading metadata.ownerReferences inline, per CLAUDE.md's nav-stack
// invariant.
func ControllerRef(obj *unstructured.Unstructured) (OwnerRef, bool) {
	if obj == nil {
		return OwnerRef{}, false
	}
	refs, found, _ := unstructured.NestedSlice(obj.Object, "metadata", "ownerReferences")
	if !found || len(refs) == 0 {
		return OwnerRef{}, false
	}
	owner := pickOwnerRef(refs)
	if owner == nil {
		return OwnerRef{}, false
	}
	ref := OwnerRef{}
	ref.APIVersion, _ = owner["apiVersion"].(string)
	ref.Kind, _ = owner["kind"].(string)
	ref.Name, _ = owner["name"].(string)
	ref.UID, _ = owner["uid"].(string)
	return ref, true
}

// pickOwnerRef chooses the ownerReference to follow: the one marked
// controller: true, else the first entry. Returns nil if no entry is a map.
func pickOwnerRef(refs []any) map[string]any {
	var first map[string]any
	for _, ref := range refs {
		refMap, ok := ref.(map[string]any)
		if !ok {
			continue
		}
		if first == nil {
			first = refMap
		}
		if controller, _ := refMap["controller"].(bool); controller {
			return refMap
		}
	}
	return first
}

var PVCsGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "persistentvolumeclaims"}
var JobsGVR = schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}

func FindPodsByNodeName(store *k8s.Store, nodeName string) []*unstructured.Unstructured {
	if store == nil || nodeName == "" {
		return nil
	}
	all := store.List(PodsGVR, "")
	var matched []*unstructured.Unstructured
	for _, obj := range all {
		specNodeName, _, _ := unstructured.NestedString(obj.Object, "spec", "nodeName")
		if specNodeName == nodeName {
			matched = append(matched, obj)
		}
	}
	return matched
}

// FindNodeForPod resolves the Node a pod is scheduled onto from its
// spec.nodeName. It is the shared backend for per-plugin GoToNode
// implementations (the inverse of FindPodsByNodeName). Nodes are cluster-scoped,
// so the lookup uses the "" (all-namespaces) bucket.
//
// Returns (nil, nil) when: the object is nil, spec.nodeName is empty, or no
// plugin is registered under the name "nodes". When the nodes plugin is
// registered but the matching Node is not yet in the store (informer not
// synced), the non-nil plugin is still returned with a nil object so the caller
// can push an empty view that fills asynchronously.
func FindNodeForPod(cl plugin.Cluster, obj *unstructured.Unstructured) (plugin.ResourcePlugin, *unstructured.Unstructured) {
	if obj == nil {
		return nil, nil
	}
	nodeName, _, _ := unstructured.NestedString(obj.Object, "spec", "nodeName")
	if nodeName == "" {
		return nil, nil
	}
	nodesPlugin, ok := plugin.ByName("nodes")
	if !ok || nodesPlugin == nil {
		return nil, nil
	}
	store := plugin.StoreOf(cl)
	if store == nil {
		return nodesPlugin, nil
	}
	store.Subscribe(NodesGVR, "")
	for _, n := range store.List(NodesGVR, "") {
		if n.GetName() == nodeName {
			return nodesPlugin, n
		}
	}
	return nodesPlugin, nil
}

func FindPodsByVolumeClaim(store *k8s.Store, namespace, claimName string) []*unstructured.Unstructured {
	if store == nil || claimName == "" {
		return nil
	}
	all := store.List(PodsGVR, namespace)
	var matched []*unstructured.Unstructured
	for _, obj := range all {
		volumes, found, _ := unstructured.NestedSlice(obj.Object, "spec", "volumes")
		if !found {
			continue
		}
		for _, vol := range volumes {
			volMap, ok := vol.(map[string]any)
			if !ok {
				continue
			}
			cn, _, _ := unstructured.NestedString(volMap, "persistentVolumeClaim", "claimName")
			if cn == claimName {
				matched = append(matched, obj)
				break
			}
		}
	}
	return matched
}

func FindPVCByClaimRef(store *k8s.Store, namespace, claimName string) []*unstructured.Unstructured {
	if store == nil || claimName == "" {
		return nil
	}
	all := store.List(PVCsGVR, namespace)
	for _, pvc := range all {
		if pvc.GetName() == claimName {
			return []*unstructured.Unstructured{pvc}
		}
	}
	return nil
}
