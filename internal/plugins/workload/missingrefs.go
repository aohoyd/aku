package workload

import (
	"fmt"

	"github.com/aohoyd/aku/internal/k8s"
	"github.com/aohoyd/aku/internal/plugin"
	"github.com/aohoyd/aku/internal/plugins/containers"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// The reference targets a pod spec can name. PVCsGVR (drilldown.go) is the
// fifth and is declared there already.
var (
	ConfigMapsGVR      = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	SecretsGVR         = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}
	ServiceAccountsGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "serviceaccounts"}
)

// Reasons rendered in the REASON column. Each one also keys the per-pod dedupe
// and prefixes the fingerprint, so the *kind* of the missing object has to be
// distinguishable from the reason alone.
const (
	reasonMissingImagePullSecret = "MissingImagePullSecret"
	reasonMissingConfigMap       = "MissingConfigMap"
	reasonMissingConfigMapKey    = "MissingConfigMapKey"
	reasonMissingSecret          = "MissingSecret"
	reasonMissingSecretKey       = "MissingSecretKey"
	reasonMissingPVC             = "MissingPVC"
	reasonMissingServiceAccount  = "MissingServiceAccount"
)

// MissingRefs reports every object a LIVE pod names that is known not to exist:
// imagePullSecrets, ConfigMaps and Secrets (as `configMap`/`secret` volumes, as
// `projected` volume sources, as envFrom sources and as individual env keys),
// PVCs and the ServiceAccount. It backs the pods plugin's plugin.Detector, which
// is the only thing that calls it.
//
// The volume coverage is those three shapes and no more, which is a decision
// rather than the whole of `spec.volumes`:
//
//   - `ephemeral.volumeClaimTemplate` names a PVC the controller CREATES from the
//     template, named `<pod>-<volume>`. It is legitimately absent between pod
//     creation and the controller's next reconcile, and its name embeds the POD's
//     name — so reporting it would be both a routine false positive and a
//     per-replica message, which plugin.Finding forbids (the fold shows one
//     member's message on behalf of all of them);
//   - `csi.nodePublishSecretRef` and the other in-tree driver secret refs
//     (`rbd`, `iscsi`, `cephfs`, …) are driver plumbing rather than workload
//     configuration, and the drivers resolve them in namespaces this scan does
//     not know;
//   - the remaining sources (`emptyDir`, `hostPath`, `downwardAPI`, …) name
//     nothing that could dangle.
//
// It scans live pods and NEVER pod templates, and that is a design decision
// rather than an omission. The issues queue folds every finding onto the
// workload that owns the pod (see FindTopOwner), so a Deployment whose 20
// replicas each name a missing Secret already produces exactly one row
// subjected to the Deployment. Scanning the Deployment's template as well would
// produce a SECOND finding on that same subject — same category, different
// fingerprint, because the template has no container statuses and so no
// severity to agree on — and the queue would show the one problem twice.
// Templates also lie about the live state: a template updated seconds ago
// describes pods that do not exist yet.
//
// Every lookup goes through RefExists, so the coverage tri-state applies
// throughout: a target kind whose bucket has not synced (no RBAC to list
// Secrets, say) yields NO findings rather than one per reference. The key check
// extends the same tri-state to the object (see checkKeyRef). The suppressions
// below each correspond to a false positive seen in production:
//
//   - a terminal pod (Succeeded/Failed) is skipped entirely, because a finished
//     Job's ConfigMap is routinely garbage-collected after it and the pod will
//     never read it again;
//   - optional: true is honoured on every ConfigMap/Secret shape scanned here —
//     plain volume, projected source, envFrom and env key — for both the object
//     and the key;
//   - the ServiceAccount "default" is hard-skipped (the API server creates one
//     per namespace and defaults every pod to it) as is an empty one, and the
//     deprecated spec.serviceAccount alias is not read at all — the API server
//     keeps it in lockstep with spec.serviceAccountName, so reading both would
//     double-report every pod;
//   - ephemeral containers are not scanned: they are debug attachments made by
//     hand, not part of the workload the row is about.
//
// Within one pod, one missing object produces one finding per REASON, so a
// ConfigMap named by both a volume and an envFrom is a single row while a Secret
// named as both a volume and a pull secret is two — those are two different
// failures with two different fixes.
//
// Messages name the container, the volume or the env var but NEVER the pod, its
// node or any counter: plugin.Finding documents why (the fold shows one
// member's message on behalf of all of them, and the fingerprint hashes it).
//
// MissingRefs Subscribes nothing. The buckets it reads are subscribed by the
// issues scan's subscribeOnly entries; subscribing from here would make the
// coverage gate meaningless on the first call, since a freshly created bucket is
// empty and unsynced.
func MissingRefs(cl plugin.Cluster, obj *unstructured.Unstructured) []plugin.Finding {
	if obj == nil {
		return nil
	}
	store := plugin.StoreOf(cl)
	if store == nil {
		return nil
	}

	// The typed decode is the same one the pods plugin's Describe uses. It is
	// the expensive part of this function and it runs per pod per scan, which is
	// affordable for the same reason RowHealth's per-pod status decode is: no
	// API calls, bounded by the cached pod count.
	var pod corev1.Pod
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &pod); err != nil {
		return nil
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return nil
	}

	s := &refScan{
		cl:        cl,
		store:     store,
		namespace: obj.GetNamespace(),
		running:   runningContainers(&pod),
		seen:      map[string]bool{},
	}
	s.scanPod(&pod)
	return s.findings
}

// refScan accumulates one pod's findings.
type refScan struct {
	cl        plugin.Cluster
	store     *k8s.Store
	namespace string
	// running holds the names of the containers currently up, which is what
	// severity turns on.
	running  map[string]bool
	seen     map[string]bool
	findings []plugin.Finding
}

// scanPod walks the pod spec in a fixed order. The order is not arbitrary: when
// one missing object is named twice, the first site reached supplies the
// message, so a stable walk is what keeps the message (and therefore the
// fingerprint) identical across replicas.
//
// The walk order is only ONE of the two sources of per-replica variance, though.
// The other is the referenced object's own NAME, which is replica-invariant for
// every reference here except a StatefulSet's volumeClaimTemplate PVC — see the
// PVC branch below, which fingerprints on the volume name instead.
func (s *refScan) scanPod(pod *corev1.Pod) {
	// An imagePullSecret is Warning whatever state the pod is in, by explicit
	// decision. radar calls it Critical; the observed workloads were all running
	// happily and only cannot pull again, and a pod actually stuck pulling
	// already reports that through its own health path as image_pull_failed.
	for _, ref := range pod.Spec.ImagePullSecrets {
		s.checkObject(SecretsGVR, reasonMissingImagePullSecret, ref.Name, plugin.Warning,
			fmt.Sprintf("imagePullSecret %q not found", ref.Name))
	}

	// Volume, PVC and ServiceAccount references are pod-level: nothing narrows
	// them to one container, so severity follows whether the pod got anything
	// running at all.
	podSeverity := s.severityFor("")
	for _, vol := range pod.Spec.Volumes {
		switch {
		case vol.ConfigMap != nil:
			if optional(vol.ConfigMap.Optional) {
				continue
			}
			s.checkObject(ConfigMapsGVR, reasonMissingConfigMap, vol.ConfigMap.Name, podSeverity,
				fmt.Sprintf("configMap %q not found (volume %q)", vol.ConfigMap.Name, vol.Name))
		case vol.Secret != nil:
			if optional(vol.Secret.Optional) {
				continue
			}
			s.checkObject(SecretsGVR, reasonMissingSecret, vol.Secret.SecretName, podSeverity,
				fmt.Sprintf("secret %q not found (volume %q)", vol.Secret.SecretName, vol.Name))
		case vol.PersistentVolumeClaim != nil:
			claim := vol.PersistentVolumeClaim.ClaimName
			// The one reference whose NAME is per-replica: a StatefulSet's
			// volumeClaimTemplate produces `<template>-<sts>-<ordinal>`, so three
			// replicas name three different claims for one problem. The message
			// still names the concrete claim — it is what the user has to go and
			// look at — but the fingerprint is taken over the VOLUME name, which
			// comes from the template and is identical across replicas, so the
			// three fold into one row with COUNT 3 instead of three COUNT 1 rows.
			// (This is the same per-replica hazard that keeps
			// `ephemeral.volumeClaimTemplate` out of the scan entirely; there the
			// reference is also a routine false positive, so it is skipped rather
			// than re-fingerprinted.)
			s.checkObjectAs(PVCsGVR, reasonMissingPVC, claim, podSeverity,
				fmt.Sprintf("persistentVolumeClaim %q not found (volume %q)", claim, vol.Name),
				fmt.Sprintf("persistentVolumeClaim not found (volume %q)", vol.Name))
		case vol.Projected != nil:
			s.scanProjected(vol, podSeverity)
		}
	}

	if sa := pod.Spec.ServiceAccountName; sa != "" && sa != "default" {
		s.checkObject(ServiceAccountsGVR, reasonMissingServiceAccount, sa, podSeverity,
			fmt.Sprintf("serviceAccount %q not found", sa))
	}

	// Init containers are scanned alongside the regular ones — a missing
	// reference there stops the pod before it ever starts.
	for _, c := range pod.Spec.Containers {
		s.scanContainer(c)
	}
	for _, c := range pod.Spec.InitContainers {
		s.scanContainer(c)
	}
}

// scanProjected checks the ConfigMap and Secret sources of one projected volume.
//
// Projected volumes are scanned rather than skipped because they are an ordinary
// way to mount a ConfigMap or a Secret — common in Helm charts, which combine
// several sources under one mount — and a dangling source fails the pod exactly
// as a plain `configMap:`/`secret:` volume does. Each source carries its OWN
// `optional`, honoured per source: the siblings of an optional source are not
// optional with it.
//
// The remaining source types are deliberately unscanned: `serviceAccountToken`,
// `downwardAPI` and `clusterTrustBundle` name nothing in this package's reference
// set (the token is minted rather than referenced). The volume's own name is used
// in the message, never the source index, so the text stays stable as sources are
// added and removed.
func (s *refScan) scanProjected(vol corev1.Volume, severity plugin.Health) {
	for _, src := range vol.Projected.Sources {
		switch {
		case src.ConfigMap != nil:
			if optional(src.ConfigMap.Optional) {
				continue
			}
			s.checkObject(ConfigMapsGVR, reasonMissingConfigMap, src.ConfigMap.Name, severity,
				fmt.Sprintf("configMap %q not found (projected volume %q)", src.ConfigMap.Name, vol.Name))
		case src.Secret != nil:
			if optional(src.Secret.Optional) {
				continue
			}
			s.checkObject(SecretsGVR, reasonMissingSecret, src.Secret.Name, severity,
				fmt.Sprintf("secret %q not found (projected volume %q)", src.Secret.Name, vol.Name))
		}
	}
}

// scanContainer checks one container's envFrom sources and env valueFrom keys.
func (s *refScan) scanContainer(c corev1.Container) {
	severity := s.severityFor(c.Name)

	for _, ef := range c.EnvFrom {
		switch {
		case ef.ConfigMapRef != nil:
			if optional(ef.ConfigMapRef.Optional) {
				continue
			}
			s.checkObject(ConfigMapsGVR, reasonMissingConfigMap, ef.ConfigMapRef.Name, severity,
				fmt.Sprintf("configMap %q not found (envFrom in container %q)", ef.ConfigMapRef.Name, c.Name))
		case ef.SecretRef != nil:
			if optional(ef.SecretRef.Optional) {
				continue
			}
			s.checkObject(SecretsGVR, reasonMissingSecret, ef.SecretRef.Name, severity,
				fmt.Sprintf("secret %q not found (envFrom in container %q)", ef.SecretRef.Name, c.Name))
		}
	}

	for _, env := range c.Env {
		if env.ValueFrom == nil {
			continue
		}
		where := fmt.Sprintf("env %q in container %q", env.Name, c.Name)
		switch {
		case env.ValueFrom.ConfigMapKeyRef != nil:
			ref := env.ValueFrom.ConfigMapKeyRef
			if optional(ref.Optional) {
				continue
			}
			s.checkKeyRef(ConfigMapsGVR, containers.ConfigMapTextData, "configMap",
				reasonMissingConfigMap, reasonMissingConfigMapKey, ref.Name, ref.Key, where, severity)
		case env.ValueFrom.SecretKeyRef != nil:
			ref := env.ValueFrom.SecretKeyRef
			if optional(ref.Optional) {
				continue
			}
			s.checkKeyRef(SecretsGVR, containers.SecretTextData, "secret",
				reasonMissingSecret, reasonMissingSecretKey, ref.Name, ref.Key, where, severity)
		}
	}
}

// checkObject emits a finding when the named object is known to be absent.
// Unverifiable (the bucket is not observable) and present both stay silent.
func (s *refScan) checkObject(gvr schema.GroupVersionResource, reason, name string, severity plugin.Health, message string) {
	s.checkObjectAs(gvr, reason, name, severity, message, message)
}

// checkObjectAs is checkObject with the fingerprint text decoupled from the
// displayed message, for the one reference whose displayed name is per-replica
// (see the PVC branch of scanPod). Everything else passes the message itself,
// which is replica-invariant by the rule on plugin.Finding.Message.
func (s *refScan) checkObjectAs(gvr schema.GroupVersionResource, reason, name string, severity plugin.Health, message, fingerprintText string) {
	verifiable, exists := RefExists(s.cl, gvr, s.namespace, name)
	if !verifiable || exists {
		return
	}
	s.emit(reason, name, "", severity, message, fingerprintText)
}

// checkKeyRef verifies both halves of a key reference: that the object exists,
// and — since a present object with an absent key fails exactly as hard — that
// it carries the key.
//
// The key check reads the object through the ConfigMap/Secret data primitives
// (CLAUDE.md's extraction invariant), never by re-reading .data/.binaryData
// here. Which primitive matters: ConfigMapTextData deliberately excludes
// .binaryData, because the kubelet sources env from .data alone and a
// configMapKeyRef naming a binaryData key really does fail.
//
// The primitives' second return value extends RefExists' coverage tri-state one
// level down, from the bucket to the object: an unreadable .data decodes to an
// empty map, which is byte-for-byte the same answer as a ConfigMap with no keys,
// so trusting it would report EVERY key referenced into a malformed object as
// missing. Unverifiable stays silent here exactly as it does for an unwatched
// bucket.
func (s *refScan) checkKeyRef(
	gvr schema.GroupVersionResource,
	data func(*unstructured.Unstructured) (map[string]string, bool),
	kindWord, objReason, keyReason, name, key, where string,
	severity plugin.Health,
) {
	verifiable, exists := RefExists(s.cl, gvr, s.namespace, name)
	if !verifiable {
		return
	}
	// A nil obj alongside exists==true means the object was deleted between the
	// two cache reads, which is the same answer either way.
	obj := s.store.Get(gvr, s.namespace, name)
	if !exists || obj == nil {
		message := fmt.Sprintf("%s %q not found (%s)", kindWord, name, where)
		s.emit(objReason, name, "", severity, message, message)
		return
	}
	entries, readable := data(obj)
	if !readable {
		return
	}
	if _, ok := entries[key]; ok {
		return
	}
	message := fmt.Sprintf("%s %q has no key %q (%s)", kindWord, name, key, where)
	s.emit(keyReason, name, key, severity, message, message)
}

// emit records a finding, at most one per (reason, object, key) within a pod.
// The reason carries the referenced kind, so the dedupe is per kind:name — while
// a Secret named as both a volume and a pull secret still yields two findings,
// which is intended: two failures, two fixes.
//
// fingerprintText is what the fingerprint hashes, and it is the message for every
// caller but the PVC one: see plugin.Finding.Fingerprint for why it must be
// byte-identical across replicas of one cause, and the PVC branch of scanPod for
// the one reference whose message cannot be.
func (s *refScan) emit(reason, name, key string, severity plugin.Health, message, fingerprintText string) {
	dedupeKey := reason + "\x00" + name + "\x00" + key
	if s.seen[dedupeKey] {
		return
	}
	s.seen[dedupeKey] = true
	s.findings = append(s.findings, plugin.Finding{
		Severity:    severity,
		Category:    plugin.CategoryMissingConfigRef,
		Reason:      reason,
		Message:     message,
		Fingerprint: plugin.FingerprintOf(reason, fingerprintText),
	})
}

// severityFor grades a reference by whether the container naming it is already
// up. A running container started before the object was deleted and is degraded
// rather than broken — it simply cannot restart — while one that is waiting or
// never started is broken now. An empty container name asks the pod-level
// question: is anything running here at all?
func (s *refScan) severityFor(container string) plugin.Health {
	if container == "" {
		if len(s.running) > 0 {
			return plugin.Warning
		}
		return plugin.Error
	}
	if s.running[container] {
		return plugin.Warning
	}
	return plugin.Error
}

// runningContainers names every container of the pod currently in the Running
// state, init containers included.
func runningContainers(pod *corev1.Pod) map[string]bool {
	running := map[string]bool{}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Running != nil {
			running[cs.Name] = true
		}
	}
	for _, cs := range pod.Status.InitContainerStatuses {
		if cs.State.Running != nil {
			running[cs.Name] = true
		}
	}
	return running
}

// optional reports whether a ConfigMap/Secret reference is marked optional. The
// field is a *bool, and nil means false.
func optional(flag *bool) bool {
	return flag != nil && *flag
}
