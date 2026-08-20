package containers

import (
	"encoding/base64"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// IndexByName builds a name-keyed lookup from a slice of unstructured objects.
func IndexByName(objs []*unstructured.Unstructured) map[string]*unstructured.Unstructured {
	m := make(map[string]*unstructured.Unstructured, len(objs))
	for _, o := range objs {
		m[o.GetName()] = o
	}
	return m
}

// ConfigMapData returns the data map from an unstructured ConfigMap. Plain
// `.data` values are returned as-is; `.binaryData` values are base64-decoded
// (with raw fallback on decode error). When a key appears in both, `.data`
// wins. Returns nil when neither field has any entries.
func ConfigMapData(obj *unstructured.Unstructured) map[string]string {
	data, _ := mergeData(obj, false)
	return data
}

// ConfigMapTextData returns ONLY the `.data` map of an unstructured ConfigMap,
// verbatim and without `.binaryData` merged in, plus a bool reporting whether
// `.data` was READABLE at all. Returns (nil, true) when `.data` simply has no
// entries.
//
// It exists for one question ConfigMapData cannot answer: whether a
// configMapKeyRef resolves. The kubelet sources environment variables from
// `.data` alone, so a configMapKeyRef naming a `.binaryData` key genuinely
// fails at runtime — and ConfigMapData, which merges both fields for the
// describe views, would report that key as present and hide a real breakage.
// Everything that renders a ConfigMap's contents wants the merged view and must
// keep using ConfigMapData; only key-existence checks for env references want
// this one, which is also the only reason it carries the readability bit and
// ConfigMapData does not.
//
// That bit is the whole difference between the two. A `.data` that is not a
// string map decodes to an EMPTY map, which is indistinguishable from a ConfigMap
// with no keys — so a key-existence check would report every referenced key as
// missing on a malformed object, which is exactly the fabricated-finding
// direction workload.RefExists' coverage tri-state exists to avoid. `false` means
// "cannot answer"; the caller must stay silent rather than report.
func ConfigMapTextData(obj *unstructured.Unstructured) (map[string]string, bool) {
	data, _, err := unstructured.NestedStringMap(obj.Object, "data")
	if err != nil {
		return nil, false
	}
	if len(data) == 0 {
		return nil, true
	}
	return data, true
}

// SecretData returns the data map from an unstructured Secret. Both `.data` and
// `.binaryData` values are base64-decoded (with raw fallback on decode error).
// When a key appears in both, `.data` wins. Returns nil when neither field has
// any entries.
func SecretData(obj *unstructured.Unstructured) map[string]string {
	data, _ := mergeData(obj, true)
	return data
}

// SecretTextData is SecretData plus the readability bit ConfigMapTextData
// carries, and for the same reason: a key-existence check must be able to tell an
// unreadable `.data`/`.binaryData` from an absent key, or a malformed Secret
// fabricates a MissingSecretKey finding per reference into it.
//
// Unlike the ConfigMap pair the DATA is identical to SecretData's — a Secret has
// no `.binaryData` in the API, so there is nothing for the env path to exclude —
// and only the second return value is new.
func SecretTextData(obj *unstructured.Unstructured) (map[string]string, bool) {
	return mergeData(obj, true)
}

// mergeData reads `.data` and `.binaryData` from an unstructured ConfigMap or
// Secret into a single map. `.binaryData` values are always base64-decoded;
// `.data` values are decoded only when decodeData is true (Secrets). Decode
// errors fall back to the raw value. `.data` keys take precedence over
// `.binaryData` keys. Returns nil when there are no entries.
//
// The bool reports whether BOTH fields decoded as string maps. Callers that only
// render the contents ignore it — half a malformed object is still worth showing
// — while key-existence checks must treat false as "cannot answer".
func mergeData(obj *unstructured.Unstructured, decodeData bool) (map[string]string, bool) {
	data, _, dataErr := unstructured.NestedStringMap(obj.Object, "data")
	binary, _, binaryErr := unstructured.NestedStringMap(obj.Object, "binaryData")
	readable := dataErr == nil && binaryErr == nil
	if len(data) == 0 && len(binary) == 0 {
		return nil, readable
	}
	out := make(map[string]string, len(data)+len(binary))
	for k, v := range binary {
		out[k] = decodeBase64(v)
	}
	for k, v := range data {
		if decodeData {
			v = decodeBase64(v)
		}
		out[k] = v
	}
	return out, readable
}

// decodeBase64 returns the base64-decoded value, or the raw value on error.
func decodeBase64(v string) string {
	if decoded, err := base64.StdEncoding.DecodeString(v); err == nil {
		return string(decoded)
	}
	return v
}

// resolveEnv resolves a single EnvVar's valueFrom to its actual value.
// Returns "" when the value cannot be resolved.
// pod may be nil (e.g. deployment templates) — FieldRef won't resolve.
// cms/secrets may be nil — ConfigMapKeyRef/SecretKeyRef won't resolve.
func resolveEnv(
	e corev1.EnvVar,
	pod *corev1.Pod,
	c *corev1.Container,
	cms, secrets map[string]*unstructured.Unstructured,
) string {
	if e.ValueFrom == nil {
		return ""
	}
	switch {
	case e.ValueFrom.FieldRef != nil:
		if pod == nil {
			return ""
		}
		return resolveFieldRef(pod, e.ValueFrom.FieldRef.FieldPath)
	case e.ValueFrom.ResourceFieldRef != nil:
		if c == nil {
			return ""
		}
		return resolveResourceFieldRef(c, e.ValueFrom.ResourceFieldRef)
	case e.ValueFrom.ConfigMapKeyRef != nil:
		ref := e.ValueFrom.ConfigMapKeyRef
		if obj, ok := cms[ref.Name]; ok {
			if data := ConfigMapData(obj); data != nil {
				return data[ref.Key]
			}
		}
	case e.ValueFrom.SecretKeyRef != nil:
		ref := e.ValueFrom.SecretKeyRef
		if obj, ok := secrets[ref.Name]; ok {
			if data := SecretData(obj); data != nil {
				return data[ref.Key]
			}
		}
	}
	return ""
}

// resolveEnvFrom resolves an EnvFromSource to its expanded key-value pairs.
// Returns nil when the source is not found.
func resolveEnvFrom(
	ef corev1.EnvFromSource,
	cms, secrets map[string]*unstructured.Unstructured,
) map[string]string {
	var data map[string]string
	switch {
	case ef.ConfigMapRef != nil:
		if obj, ok := cms[ef.ConfigMapRef.Name]; ok {
			data = ConfigMapData(obj)
		}
	case ef.SecretRef != nil:
		if obj, ok := secrets[ef.SecretRef.Name]; ok {
			data = SecretData(obj)
		}
	}
	if data == nil {
		return nil
	}
	result := make(map[string]string, len(data))
	for k, v := range data {
		result[ef.Prefix+k] = v
	}
	return result
}

func resolveFieldRef(pod *corev1.Pod, fieldPath string) string {
	switch fieldPath {
	case "metadata.name":
		return pod.Name
	case "metadata.namespace":
		return pod.Namespace
	case "metadata.uid":
		return string(pod.UID)
	case "spec.nodeName":
		return pod.Spec.NodeName
	case "spec.serviceAccountName":
		return pod.Spec.ServiceAccountName
	case "status.podIP":
		return pod.Status.PodIP
	case "status.hostIP":
		return pod.Status.HostIP
	}
	if after, ok := strings.CutPrefix(fieldPath, "metadata.labels['"); ok {
		key := strings.TrimSuffix(after, "']")
		return pod.Labels[key]
	}
	if after, ok := strings.CutPrefix(fieldPath, "metadata.annotations['"); ok {
		key := strings.TrimSuffix(after, "']")
		return pod.Annotations[key]
	}
	return ""
}

func resolveResourceFieldRef(c *corev1.Container, ref *corev1.ResourceFieldSelector) string {
	switch ref.Resource {
	case "limits.cpu":
		if q, ok := c.Resources.Limits[corev1.ResourceCPU]; ok {
			return formatQuantity(q, ref.Divisor)
		}
	case "limits.memory":
		if q, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
			return formatQuantity(q, ref.Divisor)
		}
	case "requests.cpu":
		if q, ok := c.Resources.Requests[corev1.ResourceCPU]; ok {
			return formatQuantity(q, ref.Divisor)
		}
	case "requests.memory":
		if q, ok := c.Resources.Requests[corev1.ResourceMemory]; ok {
			return formatQuantity(q, ref.Divisor)
		}
	}
	return ""
}

func formatQuantity(q resource.Quantity, divisor resource.Quantity) string {
	if divisor.IsZero() || divisor.Cmp(resource.MustParse("1")) == 0 {
		return q.String()
	}
	d := divisor.MilliValue()
	if d == 0 {
		return q.String()
	}
	return fmt.Sprintf("%d", q.MilliValue()/d)
}
