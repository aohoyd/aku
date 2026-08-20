package statefulsets

import (
	"context"
	"fmt"
	"strings"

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
	gvr           = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
	configMapsGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	secretsGVR    = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}
)

// Plugin implements plugin.ResourcePlugin for Kubernetes StatefulSets.
// It is stateless: describe/drill-down resolve their store at call time from the
// plugin.Cluster passed in (plugin.StoreOf), so the same instance serves any
// cluster.
type Plugin struct{ plugin.Base }

// New creates a new StatefulSet plugin. The client/store args are ignored — they
// are resolved per call via plugin.Cluster — and are retained only to match the
// registry factory signature.
func New() plugin.ResourcePlugin {
	return &Plugin{}
}

func (p *Plugin) Name() string                     { return "statefulsets" }
func (p *Plugin) ShortName() string                { return "sts" }
func (p *Plugin) GVR() schema.GroupVersionResource { return gvr }
func (p *Plugin) IsClusterScoped() bool            { return false }

func (p *Plugin) Columns() []plugin.Column {
	return []plugin.Column{
		{Title: "NAME", Flex: true},
		{Title: "READY", Width: 10},
		{Title: "AGE", Width: 8},
	}
}

func (p *Plugin) Row(obj *unstructured.Unstructured) []string {
	name := obj.GetName()

	replicas := workload.GetInt64(obj, "spec", "replicas")
	readyReplicas := workload.GetInt64(obj, "status", "readyReplicas")

	ready := fmt.Sprintf("%d/%d", readyReplicas, replicas)
	age := render.FormatAge(obj)

	return []string{name, ready, age}
}

// RowHealth tints the row yellow when fewer replicas are ready than desired and
// never red: a StatefulSet has no clean error signal, so a failing pod turns red
// on its own pod row instead.
func (p *Plugin) RowHealth(obj *unstructured.Unstructured) plugin.Health {
	ready := int32(workload.GetInt64(obj, "status", "readyReplicas"))
	desired := int32(workload.GetInt64(obj, "spec", "replicas"))
	return plugin.WorkloadHealth(ready, desired)
}

// HealthReason implements plugin.HealthReasoner. Since RowHealth's only verdict
// is a replica shortfall, the counts are the whole reason — there is never an
// Error to describe here.
//
// It gates on RowHealth and then re-reads the very same fields RowHealth read, so
// the two cannot disagree about whether a StatefulSet is broken.
func (p *Plugin) HealthReason(obj *unstructured.Unstructured) string {
	if p.RowHealth(obj) == plugin.Healthy {
		return ""
	}
	return fmt.Sprintf("%d/%d ready",
		workload.GetInt64(obj, "status", "readyReplicas"),
		workload.GetInt64(obj, "spec", "replicas"))
}

// HealthCategory implements plugin.HealthCategorizer. RowHealth's only verdict
// is a replica shortfall, so the only family a StatefulSet can belong to is the
// degraded-workload one; the pod that is actually failing carries the specific
// cause on its own row, and the issues dedupe pass uses that to suppress this
// parent row in favour of the child's.
//
// It gates on RowHealth for the same reason HealthReason does, so the three can
// never disagree about whether a StatefulSet is broken.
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
	sts, err := toStatefulSet(obj)
	if err != nil {
		return render.Content{}, fmt.Errorf("converting to StatefulSet: %w", err)
	}

	b := render.NewBuilder()

	workload.DescribeMetadata(b, obj, sts.Name, sts.Namespace, sts.Labels, sts.Annotations)

	if sts.Spec.Selector != nil {
		workload.DescribeSelector(b, sts.Spec.Selector.MatchLabels)
	}

	// Replicas
	var desired int32 = 1
	if sts.Spec.Replicas != nil {
		desired = *sts.Spec.Replicas
	}
	b.KV(render.LEVEL_0, "Replicas", fmt.Sprintf("%d desired | %d total", desired, sts.Status.Replicas))

	// Update Strategy
	strategyType := string(sts.Spec.UpdateStrategy.Type)
	if strategyType != "" {
		b.KV(render.LEVEL_0, "Update Strategy", strategyType)
	}
	if sts.Spec.UpdateStrategy.Type == appsv1.RollingUpdateStatefulSetStrategyType &&
		sts.Spec.UpdateStrategy.RollingUpdate != nil &&
		sts.Spec.UpdateStrategy.RollingUpdate.Partition != nil {
		b.KV(render.LEVEL_1, "Partition", fmt.Sprintf("%d", *sts.Spec.UpdateStrategy.RollingUpdate.Partition))
	}

	// Pod Template
	workload.DescribePodTemplate(b, sts.Spec.Template, configMaps, secrets)

	// Volume Claim Templates
	if len(sts.Spec.VolumeClaimTemplates) > 0 {
		b.Section(render.LEVEL_0, "Volume Claim Templates")
		for _, pvc := range sts.Spec.VolumeClaimTemplates {
			b.Section(render.LEVEL_1, pvc.Name)
			if len(pvc.Spec.AccessModes) > 0 {
				modes := make([]string, len(pvc.Spec.AccessModes))
				for i, m := range pvc.Spec.AccessModes {
					modes[i] = string(m)
				}
				b.KV(render.LEVEL_2, "Access Modes", strings.Join(modes, ", "))
			}
			if pvc.Spec.Resources.Requests != nil {
				if storage, ok := pvc.Spec.Resources.Requests["storage"]; ok {
					b.KV(render.LEVEL_2, "Storage", storage.String())
				}
			}
		}
	}

	// Conditions
	workload.DescribeConditions(b, sts)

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

// DrillUp implements plugin.DrillUp. A StatefulSet is usually a top-level
// controller, but it may be owned by an operator CR; the shared ownerReference
// helper resolves any owner and returns (nil, nil) when there is none.
func (p *Plugin) DrillUp(cl plugin.Cluster, obj *unstructured.Unstructured) (plugin.ResourcePlugin, *unstructured.Unstructured) {
	return workload.FindParentByOwnerRef(cl, obj)
}

// toStatefulSet converts an unstructured object to a typed appsv1.StatefulSet.
func toStatefulSet(obj *unstructured.Unstructured) (*appsv1.StatefulSet, error) {
	var s appsv1.StatefulSet
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &s); err != nil {
		return nil, err
	}
	return &s, nil
}
