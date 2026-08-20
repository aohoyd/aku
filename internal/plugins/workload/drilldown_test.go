package workload

import (
	"fmt"
	"testing"

	"github.com/aohoyd/aku/internal/k8s"
	"github.com/aohoyd/aku/internal/plugin"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func newTestStore(gvr schema.GroupVersionResource, namespace string, objs []*unstructured.Unstructured) *k8s.Store {
	store := k8s.NewStore(nil, "", nil)
	for _, obj := range objs {
		store.CacheUpsert(gvr, namespace, obj)
	}
	return store
}

func makeOwnedObj(name, namespace, ownerUID string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
			"ownerReferences": []any{
				map[string]any{"uid": ownerUID},
			},
		},
	}}
}

func TestFindOwned(t *testing.T) {
	rsGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	owned1 := makeOwnedObj("rs-1", "default", "deploy-uid-1")
	owned2 := makeOwnedObj("rs-2", "default", "deploy-uid-1")
	unowned := makeOwnedObj("rs-other", "default", "deploy-uid-2")
	store := newTestStore(rsGVR, "default", []*unstructured.Unstructured{owned1, owned2, unowned})

	result := FindOwned(store, rsGVR, "default", "deploy-uid-1")
	if len(result) != 2 {
		t.Fatalf("expected 2 owned objects, got %d", len(result))
	}
}

func TestFindOwnedNilStore(t *testing.T) {
	rsGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	result := FindOwned(nil, rsGVR, "default", "uid-1")
	if result != nil {
		t.Fatal("expected nil for nil store")
	}
}

func TestFindOwnedEmptyUID(t *testing.T) {
	rsGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	store := k8s.NewStore(nil, "", nil)
	result := FindOwned(store, rsGVR, "default", "")
	if result != nil {
		t.Fatal("expected nil for empty ownerUID")
	}
}

func TestFindOwnedPodsWrapper(t *testing.T) {
	pod := makeOwnedObj("pod-1", "default", "rs-uid-1")
	store := newTestStore(PodsGVR, "default", []*unstructured.Unstructured{pod})

	result := FindOwnedPods(store, "default", "rs-uid-1")
	if len(result) != 1 {
		t.Fatalf("expected 1 owned pod, got %d", len(result))
	}
}

func makePodOnNode(name, namespace, nodeName string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
		},
		"spec": map[string]any{
			"nodeName": nodeName,
		},
	}}
}

func TestFindPodsByNodeName(t *testing.T) {
	pod1 := makePodOnNode("pod-1", "default", "node-1")
	pod2 := makePodOnNode("pod-2", "kube-system", "node-1")
	pod3 := makePodOnNode("pod-3", "default", "node-2")

	store := k8s.NewStore(nil, "", nil)
	store.CacheUpsert(PodsGVR, "", pod1)
	store.CacheUpsert(PodsGVR, "", pod2)
	store.CacheUpsert(PodsGVR, "", pod3)

	result := FindPodsByNodeName(store, "node-1")
	if len(result) != 2 {
		t.Fatalf("expected 2 pods on node-1, got %d", len(result))
	}
}

func TestFindPodsByNodeNameNilStore(t *testing.T) {
	result := FindPodsByNodeName(nil, "node-1")
	if result != nil {
		t.Fatal("expected nil for nil store")
	}
}

func makePodWithPVC(name, namespace, pvcName string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
		},
		"spec": map[string]any{
			"volumes": []any{
				map[string]any{
					"name": "data",
					"persistentVolumeClaim": map[string]any{
						"claimName": pvcName,
					},
				},
			},
		},
	}}
}

func TestFindPodsByVolumeClaim(t *testing.T) {
	pod1 := makePodWithPVC("pod-1", "default", "my-pvc")
	pod2 := makePodWithPVC("pod-2", "default", "other-pvc")

	store := k8s.NewStore(nil, "", nil)
	store.CacheUpsert(PodsGVR, "default", pod1)
	store.CacheUpsert(PodsGVR, "default", pod2)

	result := FindPodsByVolumeClaim(store, "default", "my-pvc")
	if len(result) != 1 {
		t.Fatalf("expected 1 pod using my-pvc, got %d", len(result))
	}
}

func TestFindPodsByVolumeClaimNilStore(t *testing.T) {
	result := FindPodsByVolumeClaim(nil, "default", "my-pvc")
	if result != nil {
		t.Fatal("expected nil for nil store")
	}
}

func makePVC(name, namespace string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
		},
	}}
}

func TestFindPVCByClaimRef(t *testing.T) {
	pvc := makePVC("my-pvc", "default")

	store := k8s.NewStore(nil, "", nil)
	store.CacheUpsert(PVCsGVR, "default", pvc)

	result := FindPVCByClaimRef(store, "default", "my-pvc")
	if len(result) != 1 {
		t.Fatalf("expected 1 PVC, got %d", len(result))
	}
}

func TestFindPVCByClaimRefNotFound(t *testing.T) {
	store := k8s.NewStore(nil, "", nil)
	result := FindPVCByClaimRef(store, "default", "nonexistent")
	if len(result) != 0 {
		t.Fatalf("expected 0 PVCs, got %d", len(result))
	}
}

// ---------------------------------------------------------------------------
// FindTopOwner — the multi-hop ownerReference walk
// ---------------------------------------------------------------------------

var (
	jobGVR      = JobsGVR
	cronJobGVR  = schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "cronjobs"}
	stsGVR      = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
	dsGVR       = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "daemonsets"}
	rolloutGVR  = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "rollouts"}
	widgetGVR   = schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"}
	clusterGVR  = schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "fleets"}
	topOwnerAPI = []k8s.APIResource{
		apiResource("apps/v1", "Deployment", "deployments", true),
		apiResource("apps/v1", "ReplicaSet", "replicasets", true),
		apiResource("apps/v1", "StatefulSet", "statefulsets", true),
		apiResource("apps/v1", "DaemonSet", "daemonsets", true),
		apiResource("batch/v1", "Job", "jobs", true),
		apiResource("batch/v1", "CronJob", "cronjobs", true),
		apiResource("argoproj.io/v1alpha1", "Rollout", "rollouts", true),
		apiResource("example.com/v1", "Widget", "widgets", true),
		apiResource("example.com/v1", "Fleet", "fleets", false),
	}
)

// apiResource builds a discovery entry from an apiVersion, kind and plural name.
func apiResource(apiVersion, kind, resource string, namespaced bool) k8s.APIResource {
	gv, _ := schema.ParseGroupVersion(apiVersion)
	return k8s.APIResource{
		Name:       resource,
		APIVersion: apiVersion,
		Group:      gv.Group,
		Version:    gv.Version,
		Kind:       kind,
		Namespaced: namespaced,
		GVR:        gv.WithResource(resource),
	}
}

// ownedObj builds an object carrying both a uid and (optionally) ownerReferences
// — the shape every hop of the walk needs, which neither namedObj (no refs) nor
// objWithOwnerRefs (no uid) supplies on its own.
func ownedObj(apiVersion, kind, name, namespace, uid string, refs ...map[string]any) *unstructured.Unstructured {
	md := map[string]any{"name": name, "namespace": namespace, "uid": uid}
	if len(refs) > 0 {
		anyRefs := make([]any, len(refs))
		for i, r := range refs {
			anyRefs[i] = r
		}
		md["ownerReferences"] = anyRefs
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata":   md,
	}}
}

// topOwnerCluster builds a nil-client cluster whose discovery covers every kind
// used by the FindTopOwner tests, seeded with the given (gvr, namespace, object)
// triples.
type seed struct {
	gvr schema.GroupVersionResource
	ns  string
	obj *unstructured.Unstructured
}

func topOwnerCluster(seeds ...seed) *testCluster {
	store := k8s.NewStore(nil, "", nil)
	for _, s := range seeds {
		store.CacheUpsert(s.gvr, s.ns, s.obj)
	}
	return &testCluster{store: store, discovery: discoveryFor(topOwnerAPI...)}
}

// assertTopOwner checks the (plugin, object) pair FindTopOwner returned.
func assertTopOwner(t *testing.T, gotP plugin.ResourcePlugin, gotObj *unstructured.Unstructured, wantP plugin.ResourcePlugin, wantName string) {
	t.Helper()
	if gotP != wantP {
		t.Fatalf("plugin mismatch: got %v, want %v", gotP, wantP)
	}
	if wantName == "" {
		if gotObj != nil {
			t.Fatalf("expected nil object, got %q", gotObj.GetName())
		}
		return
	}
	if gotObj == nil {
		t.Fatalf("expected object %q, got nil", wantName)
	}
	if gotObj.GetName() != wantName {
		t.Fatalf("object mismatch: got %q, want %q", gotObj.GetName(), wantName)
	}
}

// TestFindTopOwnerPodToDeployment is the headline case: the fold must attribute
// a pod-level finding to the Deployment, not to the intermediate ReplicaSet.
func TestFindTopOwnerPodToDeployment(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)
	rsPlugin := &stubPlugin{name: "replicasets", gvr: rsGVR}
	deployPlugin := &stubPlugin{name: "deployments", gvr: deployGVR}
	plugin.Register(rsPlugin)
	plugin.Register(deployPlugin)

	deploy := ownedObj("apps/v1", "Deployment", "web", "default", "deploy-uid")
	rs := ownedObj("apps/v1", "ReplicaSet", "web-7d9c8", "default", "rs-uid",
		ownerRef("apps/v1", "Deployment", "web", "deploy-uid", true))
	pod := ownedObj("v1", "Pod", "web-7d9c8-aaaaa", "default", "pod-uid",
		ownerRef("apps/v1", "ReplicaSet", "web-7d9c8", "rs-uid", true))

	cl := topOwnerCluster(
		seed{rsGVR, "default", rs},
		seed{deployGVR, "default", deploy},
	)

	p, obj := FindTopOwner(cl, pod)
	assertTopOwner(t, p, obj, deployPlugin, "web")
}

// TestFindTopOwnerPodToCronJob walks the second two-hop chain in the wild.
func TestFindTopOwnerPodToCronJob(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)
	jobPlugin := &stubPlugin{name: "jobs", gvr: jobGVR}
	cronPlugin := &stubPlugin{name: "cronjobs", gvr: cronJobGVR}
	plugin.Register(jobPlugin)
	plugin.Register(cronPlugin)

	cron := ownedObj("batch/v1", "CronJob", "backup", "ops", "cron-uid")
	job := ownedObj("batch/v1", "Job", "backup-29001", "ops", "job-uid",
		ownerRef("batch/v1", "CronJob", "backup", "cron-uid", true))
	pod := ownedObj("v1", "Pod", "backup-29001-xk2", "ops", "pod-uid",
		ownerRef("batch/v1", "Job", "backup-29001", "job-uid", true))

	cl := topOwnerCluster(
		seed{jobGVR, "ops", job},
		seed{cronJobGVR, "ops", cron},
	)

	p, obj := FindTopOwner(cl, pod)
	assertTopOwner(t, p, obj, cronPlugin, "backup")
}

// TestFindTopOwnerDirectOwner covers the one-hop workloads: a StatefulSet or
// DaemonSet owns its pods directly, so the walk must stop there.
func TestFindTopOwnerDirectOwner(t *testing.T) {
	tests := []struct {
		name       string
		gvr        schema.GroupVersionResource
		apiVersion string
		kind       string
		ownerName  string
	}{
		{"statefulset", stsGVR, "apps/v1", "StatefulSet", "clickhouse-shard0"},
		{"daemonset", dsGVR, "apps/v1", "DaemonSet", "node-exporter"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin.Reset()
			t.Cleanup(plugin.Reset)
			ownerPlugin := &stubPlugin{name: tt.gvr.Resource, gvr: tt.gvr}
			plugin.Register(ownerPlugin)

			owner := ownedObj(tt.apiVersion, tt.kind, tt.ownerName, "ptcs", "owner-uid")
			pod := ownedObj("v1", "Pod", tt.ownerName+"-0", "ptcs", "pod-uid",
				ownerRef(tt.apiVersion, tt.kind, tt.ownerName, "owner-uid", true))

			cl := topOwnerCluster(seed{tt.gvr, "ptcs", owner})

			p, obj := FindTopOwner(cl, pod)
			assertTopOwner(t, p, obj, ownerPlugin, tt.ownerName)
		})
	}
}

// TestFindTopOwnerStandalonePod pins the no-owner case: a bare pod has no
// subject above itself, so the caller must fall back to the object.
func TestFindTopOwnerStandalonePod(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)
	plugin.Register(&stubPlugin{name: "deployments", gvr: deployGVR})

	pod := ownedObj("v1", "Pod", "lonely", "default", "pod-uid")
	cl := topOwnerCluster()

	if p, obj := FindTopOwner(cl, pod); p != nil || obj != nil {
		t.Fatalf("expected (nil, nil) for a standalone pod, got (%v, %v)", p, obj)
	}
}

// TestFindTopOwnerRollout verifies the CRD owner case: an Argo Rollout owns the
// ReplicaSet, and the subject is the Rollout. The ReplicaSet's name carries a
// pod-template hash the Rollout's does not — the walk must resolve the real
// controller through the ownerReference and never by stripping that suffix.
func TestFindTopOwnerRollout(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)
	rsPlugin := &stubPlugin{name: "replicasets", gvr: rsGVR}
	rolloutPlugin := &stubPlugin{name: "rollouts", gvr: rolloutGVR}
	plugin.Register(rsPlugin)
	plugin.Register(rolloutPlugin)

	rollout := ownedObj("argoproj.io/v1alpha1", "Rollout", "guestbook", "default", "rollout-uid")
	rs := ownedObj("apps/v1", "ReplicaSet", "guestbook-6cf7c8f4d5", "default", "rs-uid",
		ownerRef("argoproj.io/v1alpha1", "Rollout", "guestbook", "rollout-uid", true))
	pod := ownedObj("v1", "Pod", "guestbook-6cf7c8f4d5-q9w2r", "default", "pod-uid",
		ownerRef("apps/v1", "ReplicaSet", "guestbook-6cf7c8f4d5", "rs-uid", true))

	cl := topOwnerCluster(
		seed{rsGVR, "default", rs},
		seed{rolloutGVR, "default", rollout},
	)

	p, obj := FindTopOwner(cl, pod)
	assertTopOwner(t, p, obj, rolloutPlugin, "guestbook")
}

// TestFindTopOwnerIntermediateWithoutPlugin is the case FindTopOwner exists for:
// the intermediate hop's GVR has no registered plugin (plugin.ByGVR has no
// generic fallback), which makes FindParentByOwnerRef give up entirely. The walk
// only needs the intermediate OBJECT, so it must continue to the Deployment.
func TestFindTopOwnerIntermediateWithoutPlugin(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)
	deployPlugin := &stubPlugin{name: "deployments", gvr: deployGVR}
	plugin.Register(deployPlugin) // note: no replicasets plugin

	deploy := ownedObj("apps/v1", "Deployment", "web", "default", "deploy-uid")
	rs := ownedObj("apps/v1", "ReplicaSet", "web-7d9c8", "default", "rs-uid",
		ownerRef("apps/v1", "Deployment", "web", "deploy-uid", true))
	pod := ownedObj("v1", "Pod", "web-7d9c8-aaaaa", "default", "pod-uid",
		ownerRef("apps/v1", "ReplicaSet", "web-7d9c8", "rs-uid", true))

	cl := topOwnerCluster(
		seed{rsGVR, "default", rs},
		seed{deployGVR, "default", deploy},
	)

	// The single-hop navigation helper cannot answer this at all.
	if p, obj := FindParentByOwnerRef(cl, pod); p != nil || obj != nil {
		t.Fatalf("precondition: FindParentByOwnerRef should return (nil, nil) for a plugin-less owner, got (%v, %v)", p, obj)
	}

	p, obj := FindTopOwner(cl, pod)
	assertTopOwner(t, p, obj, deployPlugin, "web")
}

// TestFindTopOwnerPluginlessTopDegrades checks the mirror image: when the
// topmost owner has no plugin, the deepest hop that DOES have one is the
// subject, because the subject's plugin is what supplies the row's GVR.
func TestFindTopOwnerPluginlessTopDegrades(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)
	rsPlugin := &stubPlugin{name: "replicasets", gvr: rsGVR}
	plugin.Register(rsPlugin) // note: no rollouts plugin

	rollout := ownedObj("argoproj.io/v1alpha1", "Rollout", "guestbook", "default", "rollout-uid")
	rs := ownedObj("apps/v1", "ReplicaSet", "guestbook-6cf7c8f4d5", "default", "rs-uid",
		ownerRef("argoproj.io/v1alpha1", "Rollout", "guestbook", "rollout-uid", true))
	pod := ownedObj("v1", "Pod", "guestbook-6cf7c8f4d5-q9w2r", "default", "pod-uid",
		ownerRef("apps/v1", "ReplicaSet", "guestbook-6cf7c8f4d5", "rs-uid", true))

	cl := topOwnerCluster(
		seed{rsGVR, "default", rs},
		seed{rolloutGVR, "default", rollout},
	)

	p, obj := FindTopOwner(cl, pod)
	assertTopOwner(t, p, obj, rsPlugin, "guestbook-6cf7c8f4d5")
}

// TestFindTopOwnerCycleTerminates feeds the walk a two-object ownerReference
// cycle (impossible in a healthy cluster, trivially producible by a broken
// controller). The visited set keyed on UID must break it; the test hanging
// instead of failing is the regression.
func TestFindTopOwnerCycleTerminates(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)
	widgetPlugin := &stubPlugin{name: "widgets", gvr: widgetGVR}
	plugin.Register(widgetPlugin)

	a := ownedObj("example.com/v1", "Widget", "a", "default", "uid-a",
		ownerRef("example.com/v1", "Widget", "b", "uid-b", true))
	b := ownedObj("example.com/v1", "Widget", "b", "default", "uid-b",
		ownerRef("example.com/v1", "Widget", "a", "uid-a", true))

	cl := topOwnerCluster(
		seed{widgetGVR, "default", a},
		seed{widgetGVR, "default", b},
	)

	p, obj := FindTopOwner(cl, a)
	assertTopOwner(t, p, obj, widgetPlugin, "b")
}

// TestFindTopOwnerDepthCap builds an ownership chain longer than the cap and
// asserts the walk stops at hop 16 rather than following it to the end.
func TestFindTopOwnerDepthCap(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)
	widgetPlugin := &stubPlugin{name: "widgets", gvr: widgetGVR}
	plugin.Register(widgetPlugin)

	const chain = maxOwnerDepth + 4
	seeds := make([]seed, 0, chain+1)
	var start *unstructured.Unstructured
	for i := 0; i <= chain; i++ {
		name := fmt.Sprintf("w%d", i)
		var refs []map[string]any
		if i < chain {
			refs = append(refs, ownerRef("example.com/v1", "Widget",
				fmt.Sprintf("w%d", i+1), fmt.Sprintf("uid-%d", i+1), true))
		}
		obj := ownedObj("example.com/v1", "Widget", name, "default", fmt.Sprintf("uid-%d", i), refs...)
		if i == 0 {
			start = obj
		}
		seeds = append(seeds, seed{widgetGVR, "default", obj})
	}

	cl := topOwnerCluster(seeds...)

	p, obj := FindTopOwner(cl, start)
	assertTopOwner(t, p, obj, widgetPlugin, fmt.Sprintf("w%d", maxOwnerDepth))
}

// TestFindTopOwnerUnresolvedOwnerDegrades pins the partial-cache behaviour: the
// ReplicaSet is cached but its Deployment is not yet, so the subject is the
// ReplicaSet. Returning nothing here would collapse the fold back onto the pod
// and fan a single incident out into one row per replica.
func TestFindTopOwnerUnresolvedOwnerDegrades(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)
	rsPlugin := &stubPlugin{name: "replicasets", gvr: rsGVR}
	deployPlugin := &stubPlugin{name: "deployments", gvr: deployGVR}
	plugin.Register(rsPlugin)
	plugin.Register(deployPlugin)

	rs := ownedObj("apps/v1", "ReplicaSet", "web-7d9c8", "default", "rs-uid",
		ownerRef("apps/v1", "Deployment", "web", "deploy-uid", true))
	pod := ownedObj("v1", "Pod", "web-7d9c8-aaaaa", "default", "pod-uid",
		ownerRef("apps/v1", "ReplicaSet", "web-7d9c8", "rs-uid", true))

	// Only the ReplicaSet is cached — the deployments bucket is still empty.
	cl := topOwnerCluster(seed{rsGVR, "default", rs})

	p, obj := FindTopOwner(cl, pod)
	assertTopOwner(t, p, obj, rsPlugin, "web-7d9c8")
}

// TestFindTopOwnerFirstHopUnresolved: nothing above the pod is cached yet, so
// there is no owner to attribute to and the caller keeps the pod as subject.
func TestFindTopOwnerFirstHopUnresolved(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)
	plugin.Register(&stubPlugin{name: "replicasets", gvr: rsGVR})

	pod := ownedObj("v1", "Pod", "web-7d9c8-aaaaa", "default", "pod-uid",
		ownerRef("apps/v1", "ReplicaSet", "web-7d9c8", "rs-uid", true))

	cl := topOwnerCluster()

	if p, obj := FindTopOwner(cl, pod); p != nil || obj != nil {
		t.Fatalf("expected (nil, nil) when no owner is cached, got (%v, %v)", p, obj)
	}
}

// TestFindTopOwnerStaleNameMatch guards against attributing a finding to a
// recreated object: the cached ReplicaSet carries the right name but a
// different uid, so it is not the owner the pod points at.
func TestFindTopOwnerStaleNameMatch(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)
	plugin.Register(&stubPlugin{name: "replicasets", gvr: rsGVR})

	rs := ownedObj("apps/v1", "ReplicaSet", "web-7d9c8", "default", "rs-uid-NEW")
	pod := ownedObj("v1", "Pod", "web-7d9c8-aaaaa", "default", "pod-uid",
		ownerRef("apps/v1", "ReplicaSet", "web-7d9c8", "rs-uid-OLD", true))

	cl := topOwnerCluster(seed{rsGVR, "default", rs})

	if p, obj := FindTopOwner(cl, pod); p != nil || obj != nil {
		t.Fatalf("expected (nil, nil) for a uid mismatch, got (%v, %v)", p, obj)
	}
}

// TestFindTopOwnerMalformedOwnerRefs: an ownerReferences list holding no usable
// map entry is treated as no owner at all.
func TestFindTopOwnerMalformedOwnerRefs(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)
	plugin.Register(&stubPlugin{name: "replicasets", gvr: rsGVR})

	pod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":            "web-7d9c8-aaaaa",
			"namespace":       "default",
			"uid":             "pod-uid",
			"ownerReferences": []any{"not-a-map"},
		},
	}}

	cl := topOwnerCluster()

	if p, obj := FindTopOwner(cl, pod); p != nil || obj != nil {
		t.Fatalf("expected (nil, nil) for malformed ownerReferences, got (%v, %v)", p, obj)
	}
}

// TestFindTopOwnerOwnerRefWithoutUID: a uid-less ownerReference still resolves
// by name (the uid cross-check is skipped when there is nothing to check), and
// the walk continues past it.
func TestFindTopOwnerOwnerRefWithoutUID(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)
	rsPlugin := &stubPlugin{name: "replicasets", gvr: rsGVR}
	deployPlugin := &stubPlugin{name: "deployments", gvr: deployGVR}
	plugin.Register(rsPlugin)
	plugin.Register(deployPlugin)

	deploy := ownedObj("apps/v1", "Deployment", "web", "default", "deploy-uid")
	rs := ownedObj("apps/v1", "ReplicaSet", "web-7d9c8", "default", "",
		ownerRef("apps/v1", "Deployment", "web", "deploy-uid", true))
	pod := ownedObj("v1", "Pod", "web-7d9c8-aaaaa", "default", "pod-uid",
		ownerRef("apps/v1", "ReplicaSet", "web-7d9c8", "", true))

	cl := topOwnerCluster(
		seed{rsGVR, "default", rs},
		seed{deployGVR, "default", deploy},
	)

	p, obj := FindTopOwner(cl, pod)
	assertTopOwner(t, p, obj, deployPlugin, "web")
}

// TestFindTopOwnerNilInputs covers every degenerate cluster shape the issues
// scan can hand this helper.
func TestFindTopOwnerNilInputs(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)
	plugin.Register(&stubPlugin{name: "deployments", gvr: deployGVR})

	pod := ownedObj("v1", "Pod", "web-7d9c8-aaaaa", "default", "pod-uid",
		ownerRef("apps/v1", "Deployment", "web", "deploy-uid", true))

	tests := []struct {
		name string
		cl   plugin.Cluster
		obj  *unstructured.Unstructured
	}{
		{"nil cluster", nil, pod},
		{"nil store", &testCluster{store: nil, discovery: discoveryFor(topOwnerAPI...)}, pod},
		{"nil discovery", &testCluster{store: k8s.NewStore(nil, "", nil), discovery: nil}, pod},
		{"nil object", topOwnerCluster(), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if p, obj := FindTopOwner(tt.cl, tt.obj); p != nil || obj != nil {
				t.Fatalf("expected (nil, nil), got (%v, %v)", p, obj)
			}
		})
	}
}

// TestFindTopOwnerSubscribesEachHop pins the documented side effect: every hop's
// GVR is subscribed, so the issues view's effective watch set is wider than its
// scan table. A nil-client store cannot show this (Subscribe returns at the
// nil-client guard without registering an informer), so this one case runs
// against a fake dynamic client.
func TestFindTopOwnerSubscribesEachHop(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)
	rsPlugin := &stubPlugin{name: "replicasets", gvr: rsGVR}
	deployPlugin := &stubPlugin{name: "deployments", gvr: deployGVR}
	plugin.Register(rsPlugin)
	plugin.Register(deployPlugin)

	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			rsGVR:     "ReplicaSetList",
			deployGVR: "DeploymentList",
		},
	)
	store := k8s.NewStore(dyn, "", nil)
	t.Cleanup(store.UnsubscribeAll)

	deploy := ownedObj("apps/v1", "Deployment", "web", "default", "deploy-uid")
	rs := ownedObj("apps/v1", "ReplicaSet", "web-7d9c8", "default", "rs-uid",
		ownerRef("apps/v1", "Deployment", "web", "deploy-uid", true))
	store.CacheUpsert(rsGVR, "default", rs)
	store.CacheUpsert(deployGVR, "default", deploy)

	pod := ownedObj("v1", "Pod", "web-7d9c8-aaaaa", "default", "pod-uid",
		ownerRef("apps/v1", "ReplicaSet", "web-7d9c8", "rs-uid", true))

	cl := &testCluster{store: store, discovery: discoveryFor(topOwnerAPI...)}
	if p, obj := FindTopOwner(cl, pod); p != deployPlugin || obj == nil {
		t.Fatalf("expected the deployment subject, got (%v, %v)", p, obj)
	}

	for _, gvr := range []schema.GroupVersionResource{rsGVR, deployGVR} {
		if !store.IsSubscribed(gvr, "default") {
			t.Errorf("expected %s@default to be subscribed by the walk", gvr.Resource)
		}
	}
}

// TestFindTopOwnerClusterScopedOwner verifies a cluster-scoped owner is looked
// up in the "" bucket, not in the child's namespace.
func TestFindTopOwnerClusterScopedOwner(t *testing.T) {
	plugin.Reset()
	t.Cleanup(plugin.Reset)
	fleetPlugin := &stubPlugin{name: "fleets", gvr: clusterGVR, clusterScoped: true}
	plugin.Register(fleetPlugin)

	fleet := ownedObj("example.com/v1", "Fleet", "prod", "", "fleet-uid")
	child := ownedObj("example.com/v1", "Widget", "w", "default", "widget-uid",
		ownerRef("example.com/v1", "Fleet", "prod", "fleet-uid", true))

	cl := topOwnerCluster(seed{clusterGVR, "", fleet})

	p, obj := FindTopOwner(cl, child)
	assertTopOwner(t, p, obj, fleetPlugin, "prod")
}
