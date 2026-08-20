package deployments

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
	gvr           = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	configMapsGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	secretsGVR    = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}
)

// Plugin implements plugin.ResourcePlugin for Kubernetes Deployments.
type Plugin struct{ plugin.Base }

// New creates a new Deployment plugin.
func New() plugin.ResourcePlugin {
	return &Plugin{}
}

func (p *Plugin) Name() string                     { return "deployments" }
func (p *Plugin) ShortName() string                { return "deploy" }
func (p *Plugin) GVR() schema.GroupVersionResource { return gvr }
func (p *Plugin) IsClusterScoped() bool            { return false }

func (p *Plugin) Columns() []plugin.Column {
	return []plugin.Column{
		{Title: "NAME", Flex: true},
		{Title: "READY", Width: 10},
		{Title: "UP-TO-DATE", Width: 12},
		{Title: "AVAILABLE", Width: 10},
		{Title: "AGE", Width: 8},
	}
}

func (p *Plugin) Row(obj *unstructured.Unstructured) []string {
	name := obj.GetName()

	replicas := workload.GetInt64(obj, "spec", "replicas")
	readyReplicas := workload.GetInt64(obj, "status", "readyReplicas")
	updatedReplicas := workload.GetInt64(obj, "status", "updatedReplicas")
	availableReplicas := workload.GetInt64(obj, "status", "availableReplicas")

	ready := fmt.Sprintf("%d/%d", readyReplicas, replicas)
	upToDate := fmt.Sprintf("%d", updatedReplicas)
	available := fmt.Sprintf("%d", availableReplicas)
	age := render.FormatAge(obj)

	return []string{name, ready, upToDate, available, age}
}

// RowHealth reports the health of a Deployment row for table tinting. It
// returns Error on an explicit failure signal (Available=False or Progressing
// with reason ProgressDeadlineExceeded), otherwise it falls back to the
// shared replica-shortfall rule (ready < desired is a transitional Warning).
func (p *Plugin) RowHealth(obj *unstructured.Unstructured) plugin.Health {
	if _, failing := deploymentFailure(obj); failing {
		return plugin.Error
	}
	desired := int32(workload.GetInt64(obj, "spec", "replicas"))
	ready := int32(workload.GetInt64(obj, "status", "readyReplicas"))
	return plugin.WorkloadHealth(ready, desired)
}

// HealthReason implements plugin.HealthReasoner, naming what made the Deployment
// unhealthy: the failing condition's own reason when there is one, otherwise the
// replica shortfall that RowHealth flagged.
//
// It gates on RowHealth and then reads the very same fields RowHealth read, so
// the two cannot disagree about whether a Deployment is broken.
func (p *Plugin) HealthReason(obj *unstructured.Unstructured) string {
	if p.RowHealth(obj) == plugin.Healthy {
		return ""
	}
	if reason, failing := deploymentFailure(obj); failing {
		return reason
	}
	// Reaching here means RowHealth's only remaining verdict applied — a
	// WorkloadHealth replica shortfall — so the counts are the reason.
	return fmt.Sprintf("%d/%d ready",
		workload.GetInt64(obj, "status", "readyReplicas"),
		workload.GetInt64(obj, "spec", "replicas"))
}

// HealthCategory implements plugin.HealthCategorizer. Both of RowHealth's
// non-Healthy verdicts — an explicit Available=False / ProgressDeadlineExceeded
// condition and a bare replica shortfall — describe the same thing at this
// level: the Deployment is not running what it was asked to run. The specific
// cause belongs to the pod underneath, which carries its own category, and the
// issues dedupe pass uses exactly that to suppress this parent row in favour of
// the child's when both name the same subject.
//
// It gates on RowHealth for the same reason HealthReason does, so the three can
// never disagree about whether a Deployment is broken.
func (p *Plugin) HealthCategory(obj *unstructured.Unstructured) plugin.Category {
	if p.RowHealth(obj) == plugin.Healthy {
		return ""
	}
	return plugin.CategoryWorkloadDegraded
}

// deploymentFailure reports whether status.conditions[] carries an explicit
// failure signal — Available=False or Progressing with the
// ProgressDeadlineExceeded reason — and, when it does, the reason to display for
// it. It never panics on missing fields.
func deploymentFailure(obj *unstructured.Unstructured) (reason string, failing bool) {
	conditions, found, err := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if err != nil || !found {
		return "", false
	}
	for _, c := range conditions {
		cond, ok := c.(map[string]any)
		if !ok {
			continue
		}
		condType, _ := cond["type"].(string)
		condStatus, _ := cond["status"].(string)
		condReason, _ := cond["reason"].(string)
		if condType == "Available" && condStatus == "False" {
			if condReason == "" {
				// The condition itself is the only signal available, and an
				// Error row must never carry a blank reason.
				return "Unavailable", true
			}
			return condReason, true
		}
		if condType == "Progressing" && condReason == "ProgressDeadlineExceeded" {
			return condReason, true
		}
	}
	return "", false
}

func (p *Plugin) Describe(ctx context.Context, obj *unstructured.Unstructured) (render.Content, error) {
	return p.describe(obj, nil, nil)
}

// DescribeUncovered implements plugin.Uncoverable. It resolves env references
// in template containers by passing live ConfigMaps and Secrets from the
// focused cluster's store.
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
	deploy, err := toDeployment(obj)
	if err != nil {
		return render.Content{}, fmt.Errorf("converting to Deployment: %w", err)
	}

	b := render.NewBuilder()

	b.KV(render.LEVEL_0, "Name", deploy.Name)
	b.KV(render.LEVEL_0, "Namespace", deploy.Namespace)
	b.KV(render.LEVEL_0, "CreationTimestamp", render.FormatAge(obj))

	// Selector from spec.selector.matchLabels
	if deploy.Spec.Selector != nil && len(deploy.Spec.Selector.MatchLabels) > 0 {
		b.KV(render.LEVEL_0, "Selector", workload.FormatSelector(deploy.Spec.Selector.MatchLabels))
	}

	// Labels
	b.KVMulti(render.LEVEL_0, "Labels", deploy.Labels)

	// Annotations
	b.KVMulti(render.LEVEL_0, "Annotations", deploy.Annotations)

	// Replicas
	var desired int32 = 1
	if deploy.Spec.Replicas != nil {
		desired = *deploy.Spec.Replicas
	}
	total := deploy.Status.Replicas
	updated := deploy.Status.UpdatedReplicas
	available := deploy.Status.AvailableReplicas
	unavailable := deploy.Status.UnavailableReplicas
	replicaStr := fmt.Sprintf("%d desired | %d updated | %d total | %d available | %d unavailable",
		desired, updated, total, available, unavailable)
	b.KV(render.LEVEL_0, "Replicas", replicaStr)

	// Strategy
	strategyType := string(deploy.Spec.Strategy.Type)
	if strategyType != "" {
		b.KV(render.LEVEL_0, "StrategyType", strategyType)
	}
	if deploy.Spec.Strategy.Type == appsv1.RollingUpdateDeploymentStrategyType && deploy.Spec.Strategy.RollingUpdate != nil {
		ru := deploy.Spec.Strategy.RollingUpdate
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

	// Pod Template section
	b.Section(render.LEVEL_0, "Pod Template")

	// Template labels
	if len(deploy.Spec.Template.Labels) > 0 {
		b.KVMulti(render.LEVEL_1, "Labels", deploy.Spec.Template.Labels)
	}

	// Template annotations
	if len(deploy.Spec.Template.Annotations) > 0 {
		b.KVMulti(render.LEVEL_1, "Annotations", deploy.Spec.Template.Annotations)
	}

	// Service Account
	if deploy.Spec.Template.Spec.ServiceAccountName != "" {
		b.KV(render.LEVEL_1, "Service Account", deploy.Spec.Template.Spec.ServiceAccountName)
	}

	// Containers
	workload.DescribeTemplateContainers(b, "Containers", deploy.Spec.Template.Spec.Containers, configMaps, secrets)
	workload.DescribeTemplateContainers(b, "Init Containers", deploy.Spec.Template.Spec.InitContainers, configMaps, secrets)

	// Conditions
	workload.DescribeConditions(b, deploy)

	return b.Build(), nil
}

var replicasetsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}

// DrillDown implements plugin.DrillDowner.
func (p *Plugin) DrillDown(cl plugin.Cluster, obj *unstructured.Unstructured) (plugin.ResourcePlugin, []*unstructured.Unstructured) {
	store := plugin.StoreOf(cl)
	if store == nil {
		return nil, nil
	}
	rsPlugin, ok := plugin.ByName("replicasets")
	if !ok {
		return nil, nil
	}
	store.Subscribe(replicasetsGVR, obj.GetNamespace())
	children := workload.FindOwned(store, replicasetsGVR, obj.GetNamespace(), string(obj.GetUID()))
	return rsPlugin, children
}

// DrillUp implements plugin.DrillUp. A Deployment is usually a top-level
// controller, but it may be owned by an operator CR; the shared ownerReference
// helper resolves any owner and returns (nil, nil) when there is none.
func (p *Plugin) DrillUp(cl plugin.Cluster, obj *unstructured.Unstructured) (plugin.ResourcePlugin, *unstructured.Unstructured) {
	return workload.FindParentByOwnerRef(cl, obj)
}

// toDeployment converts an unstructured object to a typed appsv1.Deployment.
func toDeployment(obj *unstructured.Unstructured) (*appsv1.Deployment, error) {
	var d appsv1.Deployment
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &d); err != nil {
		return nil, err
	}
	return &d, nil
}
