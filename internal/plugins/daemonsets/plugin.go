package daemonsets

import (
	"context"
	"fmt"

	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugins/workload"
	"github.com/aohoyd/aku/internal/render"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	_ plugin.ResourcePlugin    = (*Plugin)(nil)
	_ plugin.Uncoverable       = (*Plugin)(nil)
	_ plugin.DrillDowner       = (*Plugin)(nil)
	_ plugin.DrillUp           = (*Plugin)(nil)
	_ plugin.HealthReporter    = (*Plugin)(nil)
	_ plugin.HealthReasoner    = (*Plugin)(nil)
	_ plugin.HealthCategorizer = (*Plugin)(nil)
)

var (
	gvr           = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "daemonsets"}
	configMapsGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	secretsGVR    = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}
)

// Plugin implements plugin.ResourcePlugin for Kubernetes DaemonSets.
type Plugin struct{ plugin.Base }

// New creates a new DaemonSet plugin.
func New() plugin.ResourcePlugin {
	return &Plugin{}
}

func (p *Plugin) Name() string                     { return "daemonsets" }
func (p *Plugin) ShortName() string                { return "ds" }
func (p *Plugin) GVR() schema.GroupVersionResource { return gvr }
func (p *Plugin) IsClusterScoped() bool            { return false }

func (p *Plugin) Columns() []plugin.Column {
	return []plugin.Column{
		{Title: "NAME", Flex: true},
		{Title: "DESIRED", Width: 8},
		{Title: "CURRENT", Width: 8},
		{Title: "READY", Width: 8},
		{Title: "UP-TO-DATE", Width: 12},
		{Title: "AVAILABLE", Width: 10},
		{Title: "AGE", Width: 8},
	}
}

func (p *Plugin) Row(obj *unstructured.Unstructured) []string {
	name := obj.GetName()

	desired := workload.GetInt64(obj, "status", "desiredNumberScheduled")
	current := workload.GetInt64(obj, "status", "currentNumberScheduled")
	ready := workload.GetInt64(obj, "status", "numberReady")
	upToDate := workload.GetInt64(obj, "status", "updatedNumberScheduled")
	available := workload.GetInt64(obj, "status", "numberAvailable")
	age := render.FormatAge(obj)

	return []string{
		name,
		fmt.Sprintf("%d", desired),
		fmt.Sprintf("%d", current),
		fmt.Sprintf("%d", ready),
		fmt.Sprintf("%d", upToDate),
		fmt.Sprintf("%d", available),
		age,
	}
}

// RowHealth tints the row yellow when fewer pods are ready than desired and
// never red: a DaemonSet has no clean error signal, so a failing pod turns red
// on its own pod row instead.
func (p *Plugin) RowHealth(obj *unstructured.Unstructured) plugin.Health {
	ready := int32(workload.GetInt64(obj, "status", "numberReady"))
	desired := int32(workload.GetInt64(obj, "status", "desiredNumberScheduled"))
	return plugin.WorkloadHealth(ready, desired)
}

// HealthReason implements plugin.HealthReasoner. Since RowHealth's only verdict
// is a ready shortfall, the counts are the whole reason — there is never an Error
// to describe here. Deliberately not shared with the near-identical StatefulSet
// version: a DaemonSet's desired count lives in status.desiredNumberScheduled,
// not spec.replicas, so the only common part would be the format string.
//
// It gates on RowHealth and then re-reads the very same fields RowHealth read, so
// the two cannot disagree about whether a DaemonSet is broken.
func (p *Plugin) HealthReason(obj *unstructured.Unstructured) string {
	if p.RowHealth(obj) == plugin.Healthy {
		return ""
	}
	return fmt.Sprintf("%d/%d ready",
		workload.GetInt64(obj, "status", "numberReady"),
		workload.GetInt64(obj, "status", "desiredNumberScheduled"))
}

// HealthCategory implements plugin.HealthCategorizer. RowHealth's only verdict
// is a ready shortfall, so the only family a DaemonSet can belong to is the
// degraded-workload one; the pod that is actually failing carries the specific
// cause on its own row, and the issues dedupe pass uses that to suppress this
// parent row in favour of the child's — which is precisely the duplicate the
// crashlooping-DaemonSet case shipped before.
//
// It gates on RowHealth for the same reason HealthReason does, so the three can
// never disagree about whether a DaemonSet is broken.
func (p *Plugin) HealthCategory(obj *unstructured.Unstructured) plugin.Category {
	if p.RowHealth(obj) == plugin.Healthy {
		return ""
	}
	return plugin.CategoryWorkloadDegraded
}

func (p *Plugin) Describe(ctx context.Context, obj *unstructured.Unstructured) (render.Content, error) {
	return p.describe(obj, nil, nil)
}

// DescribeUncovered implements plugin.Uncoverable. It resolves env references
// in template containers by passing live ConfigMaps and Secrets from the store.
func (p *Plugin) DescribeUncovered(ctx context.Context, cl plugin.Cluster, obj *unstructured.Unstructured) (render.Content, error) {
	store := plugin.StoreOf(cl)
	if store == nil {
		return p.describe(obj, nil, nil)
	}
	ns := obj.GetNamespace()
	store.Subscribe(configMapsGVR, ns)
	store.Subscribe(secretsGVR, ns)
	return p.describe(obj, store.List(configMapsGVR, ns), store.List(secretsGVR, ns))
}

func (p *Plugin) describe(obj *unstructured.Unstructured, configMaps, secrets []*unstructured.Unstructured) (render.Content, error) {
	ds, err := toDaemonSet(obj)
	if err != nil {
		return render.Content{}, fmt.Errorf("converting to DaemonSet: %w", err)
	}

	b := render.NewBuilder()

	workload.DescribeMetadata(b, obj, ds.Name, ds.Namespace, ds.Labels, ds.Annotations)

	if ds.Spec.Selector != nil {
		workload.DescribeSelector(b, ds.Spec.Selector.MatchLabels)
	}

	// Node Selector
	if len(ds.Spec.Template.Spec.NodeSelector) > 0 {
		b.KVMulti(render.LEVEL_0, "Node-Selector", ds.Spec.Template.Spec.NodeSelector)
	}

	// Update Strategy
	strategyType := string(ds.Spec.UpdateStrategy.Type)
	if strategyType != "" {
		b.KV(render.LEVEL_0, "UpdateStrategy", strategyType)
	}
	if ds.Spec.UpdateStrategy.Type == appsv1.RollingUpdateDaemonSetStrategyType && ds.Spec.UpdateStrategy.RollingUpdate != nil {
		ru := ds.Spec.UpdateStrategy.RollingUpdate
		maxUnavail := ""
		maxSurge := ""
		if ru.MaxUnavailable != nil {
			maxUnavail = ru.MaxUnavailable.String()
		}
		if ru.MaxSurge != nil {
			maxSurge = ru.MaxSurge.String()
		}
		b.KV(render.LEVEL_0, "RollingUpdateStrategy", fmt.Sprintf("max unavailable %s, max surge %s", maxUnavail, maxSurge))
	}

	// Pod Template
	workload.DescribePodTemplate(b, ds.Spec.Template, configMaps, secrets)

	// Conditions
	workload.DescribeConditions(b, ds)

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
	pods := workload.FindOwnedPods(store, obj.GetNamespace(), string(obj.GetUID()))
	return pp, pods
}

// DrillUp implements plugin.DrillUp. A DaemonSet is usually a top-level
// controller, but it may be owned by an operator CR; the shared ownerReference
// helper resolves any owner and returns (nil, nil) when there is none.
func (p *Plugin) DrillUp(cl plugin.Cluster, obj *unstructured.Unstructured) (plugin.ResourcePlugin, *unstructured.Unstructured) {
	return workload.FindParentByOwnerRef(cl, obj)
}

// toDaemonSet converts an unstructured object to a typed appsv1.DaemonSet.
func toDaemonSet(obj *unstructured.Unstructured) (*appsv1.DaemonSet, error) {
	var ds appsv1.DaemonSet
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &ds); err != nil {
		return nil, err
	}
	return &ds, nil
}
