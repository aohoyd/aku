package services

import (
	"context"
	"fmt"
	"strings"

	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugins/workload"
	"github.com/aohoyd/aku/internal/render"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var gvr = workload.ServicesGVR

// Plugin implements plugin.ResourcePlugin and plugin.DrillDowner for Kubernetes Services.
type Plugin struct{ plugin.Base }

// New creates a new Service plugin.
func New() plugin.ResourcePlugin {
	return &Plugin{}
}

func (p *Plugin) Name() string                     { return "services" }
func (p *Plugin) ShortName() string                { return "svc" }
func (p *Plugin) GVR() schema.GroupVersionResource { return gvr }
func (p *Plugin) IsClusterScoped() bool            { return false }

func (p *Plugin) Columns() []plugin.Column {
	return []plugin.Column{
		{Title: "NAME", Flex: true},
		{Title: "TYPE", Width: 12},
		{Title: "CLUSTER-IP", Width: 16},
		{Title: "EXTERNAL-IP", Width: 16},
		{Title: "PORTS", Width: 16},
		{Title: "AGE", Width: 8},
	}
}

func (p *Plugin) Row(obj *unstructured.Unstructured) []string {
	name := obj.GetName()

	svcType, _, _ := unstructured.NestedString(obj.Object, "spec", "type")
	clusterIP, _, _ := unstructured.NestedString(obj.Object, "spec", "clusterIP")
	externalIP := extractExternalIP(obj)
	ports := extractPorts(obj)
	age := render.FormatAge(obj)

	return []string{name, svcType, clusterIP, externalIP, ports, age}
}

func (p *Plugin) Describe(ctx context.Context, obj *unstructured.Unstructured) (render.Content, error) {
	svc, err := toService(obj)
	if err != nil {
		return render.Content{}, fmt.Errorf("services: decode: %w", err)
	}

	b := render.NewBuilder()

	// Basic metadata
	b.KV(render.LEVEL_0, "Name", svc.Name)
	b.KV(render.LEVEL_0, "Namespace", svc.Namespace)

	// Labels
	b.KVMulti(render.LEVEL_0, "Labels", svc.Labels)

	// Annotations
	b.KVMulti(render.LEVEL_0, "Annotations", svc.Annotations)

	// Selector
	if len(svc.Spec.Selector) > 0 {
		b.KVMulti(render.LEVEL_0, "Selector", svc.Spec.Selector)
	} else {
		b.KV(render.LEVEL_0, "Selector", "<none>")
	}

	// Type
	svcType := string(svc.Spec.Type)
	if svcType == "" {
		svcType = "ClusterIP"
	}
	b.KV(render.LEVEL_0, "Type", svcType)

	// IP / ClusterIP
	b.KV(render.LEVEL_0, "IP", svc.Spec.ClusterIP)

	// IPs (if present)
	if len(svc.Spec.ClusterIPs) > 0 {
		b.KV(render.LEVEL_0, "IPs", strings.Join(svc.Spec.ClusterIPs, ","))
	}

	// External IPs
	if len(svc.Spec.ExternalIPs) > 0 {
		b.KV(render.LEVEL_0, "External IPs", strings.Join(svc.Spec.ExternalIPs, ","))
	}

	// LoadBalancer Ingress
	if svc.Spec.Type == corev1.ServiceTypeLoadBalancer {
		if len(svc.Status.LoadBalancer.Ingress) > 0 {
			var lbAddrs []string
			for _, ing := range svc.Status.LoadBalancer.Ingress {
				if ing.IP != "" {
					lbAddrs = append(lbAddrs, ing.IP)
				} else if ing.Hostname != "" {
					lbAddrs = append(lbAddrs, ing.Hostname)
				}
			}
			if len(lbAddrs) > 0 {
				b.KV(render.LEVEL_0, "LoadBalancer Ingress", strings.Join(lbAddrs, ", "))
			}
		}
	}

	// Ports
	for _, port := range svc.Spec.Ports {
		protocol := string(port.Protocol)
		if protocol == "" {
			protocol = "TCP"
		}

		portValue := fmt.Sprintf("%d/%s", port.Port, protocol)
		if port.Name != "" {
			portValue = fmt.Sprintf("%s %d/%s", port.Name, port.Port, protocol)
		}
		b.KV(render.LEVEL_0, "Port", portValue)

		// TargetPort
		targetPort := port.TargetPort.String()
		if targetPort != "" && targetPort != "0" {
			b.KV(render.LEVEL_0, "TargetPort", targetPort)
		}

		// NodePort (only if > 0)
		if port.NodePort > 0 {
			npValue := fmt.Sprintf("%d/%s", port.NodePort, protocol)
			if port.Name != "" {
				npValue = fmt.Sprintf("%s %d/%s", port.Name, port.NodePort, protocol)
			}
			b.KV(render.LEVEL_0, "NodePort", npValue)
		}
	}

	// Session Affinity
	sessionAffinity := string(svc.Spec.SessionAffinity)
	if sessionAffinity == "" {
		sessionAffinity = "None"
	}
	b.KV(render.LEVEL_0, "Session Affinity", sessionAffinity)

	// External Traffic Policy
	if svc.Spec.ExternalTrafficPolicy != "" {
		b.KV(render.LEVEL_0, "External Traffic Policy", string(svc.Spec.ExternalTrafficPolicy))
	}

	// Internal Traffic Policy
	if svc.Spec.InternalTrafficPolicy != nil && *svc.Spec.InternalTrafficPolicy != "" {
		b.KV(render.LEVEL_0, "Internal Traffic Policy", string(*svc.Spec.InternalTrafficPolicy))
	}

	return b.Build(), nil
}

// DrillDown implements plugin.DrillDowner: svc → endpointslice. It returns the
// EndpointSlice objects backing this Service (kubernetes.io/service-name label
// match), delegating to the single resolver workload.FindEndpointSlicesForService.
func (p *Plugin) DrillDown(cl plugin.Cluster, obj *unstructured.Unstructured) (plugin.ResourcePlugin, []*unstructured.Unstructured) {
	return workload.FindEndpointSlicesForService(cl, obj)
}

var _ plugin.Detector = (*Plugin)(nil)

// Reasons rendered in the REASON column, under HealthReason's rules: a short
// token, not a sentence. The 0/N form is the one radar shows and is the only
// place a live count appears — it is safe there precisely because REASON is
// display-only and never an identity input (see finding).
const (
	reasonNoEndpoints  = "No endpoints"
	reasonScaledToZero = "Backing workload scaled to 0"
)

// Detect implements plugin.Detector: it reports a Service that selects no ready
// pods. This is invisible to RowHealth by construction — nothing in a Service's
// own object says whether anything is behind it — which is why services has a
// Detector and deliberately no health pair.
//
// Two exemptions come first and are absolute:
//
//   - ExternalName is a DNS CNAME. It has no endpoints in the first place, so
//     "no endpoints" is its normal state rather than a fault.
//   - A selectorless Service has its EndpointSlices written by hand (or by an
//     operator) against an address outside the cluster. aku cannot see those
//     writers, so "no pods match" says nothing at all about whether it works.
//
// A HEADLESS Service (clusterIP: None) is NOT exempt, and the omission is
// deliberate rather than forgotten: it still carries a selector, still gets
// EndpointSlices, and a StatefulSet's headless Service selecting nothing is
// exactly the outage this detector is for.
//
// The pod set is read through plugin.CachedObjects, never Store.List directly.
// Unlike the missing-reference detector — which asks about one NAMED object per
// reference and therefore uses the O(1) Store.Get — a selector match is a
// question about the whole namespace, so a list is what the question needs and
// must not be "optimised" into a Get. What CachedObjects removes instead is the
// REPETITION: inside one issues scan every Service shares one read and one
// namespace partition of the pods bucket (and of the two workload buckets
// scaledToZero consults), rather than paying O(services × pods) per informer
// tick. Outside a scan it is a plain bucket read, so nothing else changes.
//
// The coverage tri-state applies as everywhere else: an unsynced pods bucket is
// unverifiable, not empty. Without that gate a user who cannot list pods would
// see every Service in the cluster reported as down. A SYNCED but empty bucket
// is the opposite — a real answer, and a real finding.
//
// Detect Subscribes nothing; the issues scan owns subscription (see
// workload.RefExists for why a read path must not start informers).
func (p *Plugin) Detect(cl plugin.Cluster, obj *unstructured.Unstructured) []plugin.Finding {
	if obj == nil {
		return nil
	}
	// No store check here: plugin.CachedObjects answers "not covered" for a nil
	// cluster and a storeless one alike, which is the same silence a nil store
	// has always produced.

	if svcType, _, _ := unstructured.NestedString(obj.Object, "spec", "type"); svcType == string(corev1.ServiceTypeExternalName) {
		return nil
	}
	// Read before anything else uses it: labels.SelectorFromSet over an empty set
	// is labels.Everything(), which matches every pod in the namespace, so the
	// selectorless exemption is also what keeps the match below meaningful.
	selector, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "selector")
	if len(selector) == 0 {
		return nil
	}

	namespace := obj.GetNamespace()
	pods, covered := plugin.CachedObjects(cl, workload.PodsGVR, namespace)
	if !covered {
		return nil
	}

	// live counts the pods that could serve traffic; succeeded counts the ones
	// Kubernetes itself leaves out of EndpointSlices. Failed pods are counted as
	// live on purpose — a Service backed only by Failed pods is a real outage,
	// while one backed only by completed Job pods is a chart sharing labels.
	// EQUALITY-only matching, which is the Service API's own rule: spec.selector
	// is a plain map[string]string, not the metav1.LabelSelector that Deployments
	// and ReplicaSets carry, so there are no matchExpressions to honour. Every
	// OTHER kind's selector must go through metav1.LabelSelectorAsSelector
	// instead, which is why there is no shared "find pods by selector" helper in
	// workload beside the label-matched EndpointSlice resolvers.
	match := labels.SelectorFromSet(labels.Set(selector))
	var live, ready, succeeded int
	for _, pod := range pods {
		if !match.Matches(labels.Set(pod.GetLabels())) {
			continue
		}
		if phase, _, _ := unstructured.NestedString(pod.Object, "status", "phase"); phase == string(corev1.PodSucceeded) {
			succeeded++
			continue
		}
		live++
		if podReady(pod) {
			ready++
		}
	}

	switch {
	case ready > 0:
		// There ARE endpoints. Nothing else can make this a fault, so this
		// precedes even the scale-to-zero softening below.
		return nil
	case live == 0 && succeeded > 0:
		// Only completed pods matched. Kubernetes excludes them from the
		// EndpointSlice, so the Service is genuinely empty — but the overwhelmingly
		// likelier reading is a selector that overlaps a finished Job rather than an
		// outage, and this is the asymmetry with the zero-pods case below: no pods
		// at all is reported, no LIVE pods but some completed ones is not.
		return nil
	}

	// The benign explanation, checked before the two outage forms: someone turned
	// this workload off on purpose.
	if scaled := scaledToZero(cl, namespace, match); scaled != "" {
		return finding(obj, plugin.Warning, reasonScaledToZero,
			fmt.Sprintf("%s is scaled to 0", scaled))
	}

	// Messages name the selector and never a pod or a count: plugin.Finding
	// documents why — the fold shows one member's message on behalf of the whole
	// group. labels.Set.String sorts, so the text is stable.
	selectorText := labels.Set(selector).String()
	if live == 0 {
		return finding(obj, plugin.Warning, reasonNoEndpoints,
			fmt.Sprintf("no pods match selector %s", selectorText))
	}
	return finding(obj, plugin.Error, fmt.Sprintf("0/%d selected pods ready", live),
		fmt.Sprintf("no ready pods match selector %s", selectorText))
}

// fingerprintFamily is the stable token the fingerprint is built from. It names
// the DETECTOR, never the cause: plugin.FingerprintOf's first argument must not
// be the displayed reason here, which carries a live pod count.
const fingerprintFamily = "ServiceNoEndpoints"

// finding wraps one no-endpoints cause. Every cause shares the category AND the
// fingerprint, so all three fold onto one row per Service.
//
// The fingerprint identifies the SERVICE and not the cause, and both halves of
// that matter:
//
//   - Identical across the three causes, because a fingerprint discriminating
//     them would be embedded in the grouped row's name and would destroy and
//     re-create the row (and any drill-down anchored on it) at every transition
//     — and two transitions happen INSIDE one incident: `live == 0` ↔
//     `live > 0, ready == 0` as the last pod is evicted or rescheduled, and
//     NoEndpoints → ScaledToZero at warm-up, since scaledToZero's coverage is
//     ungated and the deployments bucket syncs after the first scan. Detect
//     returns at most one finding, so the causes are mutually exclusive on a
//     Service and never need keeping apart in identity.
//   - Distinct per Service, because the row's subject is NOT necessarily the
//     Service. collect owner-collapses every scanned kind, so two Services owned
//     by one CR — the `-rw`/`-ro`/`-r` trio CNPG creates, an operator's per-role
//     Services — share a subject and a category, and with an empty fingerprint
//     they folded into ONE row whose message named one Service's selector on
//     behalf of the others (and whose severity hid a Warning behind an Error).
//     Namespace and name are the Service's own identity, so they are stable for
//     as long as the Service exists, which is exactly as long as its row should
//     be.
//
// The causes stay distinguishable where it costs nothing: each keeps its own
// REASON, which is displayed and never hashed.
func finding(svc *unstructured.Unstructured, severity plugin.Health, reason, message string) []plugin.Finding {
	return []plugin.Finding{{
		Severity:    severity,
		Category:    plugin.CategoryServiceNoEndpoints,
		Reason:      reason,
		Message:     message,
		Fingerprint: plugin.FingerprintOf(fingerprintFamily, svc.GetNamespace()+"/"+svc.GetName()),
	}}
}

// podReady reports whether the pod's Ready condition is True.
//
// Strictly that, and nothing weaker: a pod with no conditions at all is not
// ready, because that is precisely the state of a pod that has not yet been
// probed — and the kubelet, not aku, decides when it goes into an EndpointSlice.
//
// The conditions are read NoCopy — this runs per selector-matching pod, per
// Service, per informer tick, and NestedSlice would deep-copy every condition of
// every one of them to read two strings. Nothing here writes to the result.
func podReady(pod *unstructured.Unstructured) bool {
	raw, found, _ := unstructured.NestedFieldNoCopy(pod.Object, "status", "conditions")
	if !found {
		return false
	}
	conditions, ok := raw.([]any)
	if !ok {
		return false
	}
	for _, entry := range conditions {
		cond, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		condType, _ := cond["type"].(string)
		status, _ := cond["status"].(string)
		if condType == string(corev1.PodReady) && status == string(corev1.ConditionTrue) {
			return true
		}
	}
	return false
}

// scaledToZero names the Deployment or StatefulSet that explains a Service's
// missing endpoints benignly, or "" when none does.
//
// It matches the Service selector against the workload's pod TEMPLATE labels
// rather than against pods, and that is the whole point: a workload scaled to
// zero has no pods to find. The gate is spec.replicas == 0 and only that — never
// a "this workload could be scaled to zero" capability, which would silence real
// outages on every workload in the cluster. An absent spec.replicas defaults to
// 1 server-side and is therefore not scaled to zero.
//
// Coverage is deliberately NOT gated here. An unsynced workloads bucket yields
// no match, which merely loses the softening: the Service still reports, just as
// "No endpoints" rather than "Backing workload scaled to 0". Both are Warnings,
// so the worst case is a less precise sentence.
//
// It used to be more than that. While each cause carried its own fingerprint the
// ungated read also moved the row's IDENTITY — the deployments bucket syncs
// after the first scan, so the same Service reported NoEndpoints and then
// ScaledToZero, destroying and re-creating its row at warm-up. That is why the
// three causes now share one per-SERVICE fingerprint (see finding); with that
// fixed, the sentence really is the whole cost.
//
// Candidates are ordered so the answer cannot depend on map iteration: the
// store's buckets come back unordered, and the row's message is built from this
// name.
func scaledToZero(cl plugin.Cluster, namespace string, match labels.Selector) string {
	kinds := []struct {
		kind string
		gvr  schema.GroupVersionResource
	}{
		{"Deployment", workload.DeploymentsGVR},
		{"StatefulSet", workload.StatefulSetsGVR},
	}

	best := ""
	for _, k := range kinds {
		objs, _ := plugin.CachedObjects(cl, k.gvr, namespace)
		for _, obj := range objs {
			replicas, found, err := unstructured.NestedInt64(obj.Object, "spec", "replicas")
			if err != nil || !found || replicas != 0 {
				continue
			}
			template, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "template", "metadata", "labels")
			if !match.Matches(labels.Set(template)) {
				continue
			}
			if name := fmt.Sprintf("%s %q", k.kind, obj.GetName()); best == "" || name < best {
				best = name
			}
		}
	}
	return best
}

// toService converts an unstructured object to a typed corev1.Service.
func toService(obj *unstructured.Unstructured) (*corev1.Service, error) {
	var svc corev1.Service
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &svc); err != nil {
		return nil, err
	}
	return &svc, nil
}

func extractExternalIP(obj *unstructured.Unstructured) string {
	ingress, found, _ := unstructured.NestedSlice(obj.Object, "status", "loadBalancer", "ingress")
	if !found || len(ingress) == 0 {
		return "<none>"
	}

	var ips []string
	for _, entry := range ingress {
		entryMap, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if ip, ok := entryMap["ip"].(string); ok && ip != "" {
			ips = append(ips, ip)
		} else if hostname, ok := entryMap["hostname"].(string); ok && hostname != "" {
			ips = append(ips, hostname)
		}
	}

	if len(ips) == 0 {
		return "<none>"
	}
	return strings.Join(ips, ",")
}

func extractPorts(obj *unstructured.Unstructured) string {
	ports, found, _ := unstructured.NestedSlice(obj.Object, "spec", "ports")
	if !found || len(ports) == 0 {
		return "<none>"
	}

	var parts []string
	for _, p := range ports {
		pMap, ok := p.(map[string]any)
		if !ok {
			continue
		}
		port, _, _ := unstructured.NestedInt64(pMap, "port")
		protocol, _, _ := unstructured.NestedString(pMap, "protocol")
		if protocol == "" {
			protocol = "TCP"
		}
		parts = append(parts, fmt.Sprintf("%d/%s", port, protocol))
	}

	return strings.Join(parts, ",")
}
