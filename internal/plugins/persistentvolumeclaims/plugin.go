package persistentvolumeclaims

import (
	"context"
	"fmt"
	"strings"

	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugins/workload"
	"github.com/aohoyd/aku/internal/render"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	_ plugin.ResourcePlugin    = (*Plugin)(nil)
	_ plugin.DrillDowner       = (*Plugin)(nil)
	_ plugin.HealthReporter    = (*Plugin)(nil)
	_ plugin.HealthReasoner    = (*Plugin)(nil)
	_ plugin.HealthCategorizer = (*Plugin)(nil)
)

var gvr = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "persistentvolumeclaims"}

// Plugin implements plugin.ResourcePlugin for Kubernetes PersistentVolumeClaims.
type Plugin struct{ plugin.Base }

// New creates a new PersistentVolumeClaim plugin.
func New() plugin.ResourcePlugin {
	return &Plugin{}
}

func (p *Plugin) Name() string                     { return "persistentvolumeclaims" }
func (p *Plugin) ShortName() string                { return "pvc" }
func (p *Plugin) GVR() schema.GroupVersionResource { return gvr }
func (p *Plugin) IsClusterScoped() bool            { return false }

func (p *Plugin) Columns() []plugin.Column {
	return []plugin.Column{
		{Title: "NAME", Flex: true},
		{Title: "STATUS", Width: 10},
		{Title: "VOLUME", Width: 30},
		{Title: "CAPACITY", Width: 10},
		{Title: "ACCESS MODES", Width: 14},
		{Title: "STORAGECLASS", Width: 18},
		{Title: "AGE", Width: 8},
	}
}

func (p *Plugin) Row(obj *unstructured.Unstructured) []string {
	name := obj.GetName()

	status, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	volumeName, _, _ := unstructured.NestedString(obj.Object, "spec", "volumeName")
	capacity, _, _ := unstructured.NestedString(obj.Object, "status", "capacity", "storage")
	storageClass, _, _ := unstructured.NestedString(obj.Object, "spec", "storageClassName")
	accessModes := formatAccessModes(obj)
	age := render.FormatAge(obj)

	return []string{name, status, volumeName, capacity, accessModes, storageClass, age}
}

func (p *Plugin) Describe(ctx context.Context, obj *unstructured.Unstructured) (render.Content, error) {
	pvc, err := toPVC(obj)
	if err != nil {
		return render.Content{}, fmt.Errorf("converting to PersistentVolumeClaim: %w", err)
	}

	b := render.NewBuilder()

	// Metadata
	b.KV(render.LEVEL_0, "Name", pvc.Name)
	b.KV(render.LEVEL_0, "Namespace", pvc.Namespace)
	b.KV(render.LEVEL_0, "CreationTimestamp", render.FormatAge(obj))
	b.KVMulti(render.LEVEL_0, "Labels", pvc.Labels)
	b.KVMulti(render.LEVEL_0, "Annotations", pvc.Annotations)

	// Status
	b.KV(render.LEVEL_0, "Status", string(pvc.Status.Phase))

	// Volume
	b.KV(render.LEVEL_0, "Volume", pvc.Spec.VolumeName)

	// Capacity
	if pvc.Status.Capacity != nil {
		if storage, ok := pvc.Status.Capacity[corev1.ResourceStorage]; ok {
			b.KV(render.LEVEL_0, "Capacity", storage.String())
		}
	}

	// Access Modes
	if len(pvc.Spec.AccessModes) > 0 {
		modes := make([]string, len(pvc.Spec.AccessModes))
		for i, m := range pvc.Spec.AccessModes {
			modes[i] = string(m)
		}
		b.KV(render.LEVEL_0, "Access Modes", strings.Join(modes, ","))
	}

	// Storage Class
	if pvc.Spec.StorageClassName != nil {
		b.KV(render.LEVEL_0, "StorageClass", *pvc.Spec.StorageClassName)
	}

	// Volume Mode
	if pvc.Spec.VolumeMode != nil {
		b.KV(render.LEVEL_0, "VolumeMode", string(*pvc.Spec.VolumeMode))
	}

	return b.Build(), nil
}

// DrillDown implements plugin.DrillDowner.
func (p *Plugin) DrillDown(cl plugin.Cluster, obj *unstructured.Unstructured) (plugin.ResourcePlugin, []*unstructured.Unstructured) {
	store := plugin.StoreOf(cl)
	if store == nil {
		return nil, nil
	}
	pp, ok := plugin.ByName("pods")
	if !ok {
		return nil, nil
	}
	store.Subscribe(workload.PodsGVR, obj.GetNamespace())
	pods := workload.FindPodsByVolumeClaim(store, obj.GetNamespace(), obj.GetName())
	return pp, pods
}

// RowHealth reports the health of a PersistentVolumeClaim row for table tinting.
// A "Lost" claim has lost its bound volume and needs intervention, so it is
// Error; "Pending" is a claim still waiting on a volume — normal for a few
// seconds, a stuck StorageClass or unschedulable topology after that — so it is
// a Warning.
//
// Every other phase, including a missing one and any phase this build has never
// heard of, is deliberately Healthy: an unrecognized value is not evidence of
// failure, and tinting what cannot be classified would train the eye to ignore
// the tint on claims that really are broken.
func (p *Plugin) RowHealth(obj *unstructured.Unstructured) plugin.Health {
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	switch phase {
	case "Lost":
		return plugin.Error
	case "Pending":
		return plugin.Warning
	default:
		return plugin.Healthy
	}
}

// HealthReason implements plugin.HealthReasoner, reporting the phase that made
// the claim unhealthy. It switches on RowHealth rather than re-reading the phase
// against its own list, so the two can never disagree about whether a claim is
// broken — a new phase added to RowHealth gets a reason for free.
func (p *Plugin) HealthReason(obj *unstructured.Unstructured) string {
	if p.RowHealth(obj) == plugin.Healthy {
		return ""
	}
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	return phase
}

// HealthCategory implements plugin.HealthCategorizer. Unlike the workload
// kinds, a PVC's two failure phases are genuinely different problems — never
// bound versus bound and then lost — so each gets its own category rather than
// one shared storage family.
//
// It classifies HealthReason's output rather than re-reading status.phase, so
// the three can never disagree: the reason IS the phase, and it is non-empty
// exactly when RowHealth is non-Healthy.
func (p *Plugin) HealthCategory(obj *unstructured.Unstructured) plugin.Category {
	return pvcCategory(p.HealthReason(obj))
}

// pvcCategory maps a PVC phase to its family. The empty phase is the healthy
// answer, since HealthReason only produces one for a claim RowHealth already
// called broken. Anything else is CategoryUnknown rather than "": that branch
// is unreachable while this switch and RowHealth agree on the phase list, and
// it exists so that adding a phase to RowHealth alone degrades to an
// unclassified row instead of silently dropping a broken claim from the queue.
func pvcCategory(phase string) plugin.Category {
	switch phase {
	case "":
		return ""
	case "Pending":
		return plugin.CategoryPVCPending
	case "Lost":
		return plugin.CategoryPVCLost
	default:
		return plugin.CategoryUnknown
	}
}

// toPVC converts an unstructured object to a typed corev1.PersistentVolumeClaim.
func toPVC(obj *unstructured.Unstructured) (*corev1.PersistentVolumeClaim, error) {
	var pvc corev1.PersistentVolumeClaim
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &pvc); err != nil {
		return nil, err
	}
	return &pvc, nil
}

// formatAccessModes extracts spec.accessModes and abbreviates them.
func formatAccessModes(obj *unstructured.Unstructured) string {
	modes, found, _ := unstructured.NestedStringSlice(obj.Object, "spec", "accessModes")
	if !found || len(modes) == 0 {
		return ""
	}
	abbreviated := make([]string, len(modes))
	for i, m := range modes {
		abbreviated[i] = abbreviateAccessMode(m)
	}
	return strings.Join(abbreviated, ",")
}

func abbreviateAccessMode(mode string) string {
	switch mode {
	case "ReadWriteOnce":
		return "RWO"
	case "ReadOnlyMany":
		return "ROX"
	case "ReadWriteMany":
		return "RWX"
	default:
		return mode
	}
}
