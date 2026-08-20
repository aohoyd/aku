package issues

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/aohoyd/aku/internal/plugin"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// memberRef points at one object a folded row covers. It is a reference and not
// the object itself on purpose: DrillDown re-fetches each member from the store
// so it acts on the live resource rather than on whatever the row was built from
// several informer ticks ago.
//
// kind is carried alongside the GVR because the member sort is defined on
// (namespace, name, kind) and because Describe prints it. It is resolved once,
// here, so nothing downstream has to repeat the fallback below.
type memberRef struct {
	gvr       schema.GroupVersionResource
	namespace string
	name      string
	kind      string
}

// grouped is one folded row: a subject, a category, and every member that shares
// them. It is what group returns and what the dedupe passes rewrite; newRow
// (scan.go) turns it into the synthetic row the pane displays.
//
// The representative fields (severity, reason, message) are one member's values
// displayed on behalf of all of them, which is why Finding.Message carries a
// replica-invariance contract — a message naming a specific pod would be a false
// statement about the other N-1 members.
type grouped struct {
	// id is the identity hash. It is the fold key and nothing else keys the fold.
	id string
	// name is the row's metadata.name and the entire drill-down contract.
	name string

	subject     *unstructured.Unstructured
	subjectGVR  schema.GroupVersionResource
	subjectKind string

	category plugin.Category
	// severity is the representative's, which is the maximum over the group by
	// construction: betterRepresentative orders by severity first.
	severity plugin.Health
	reason   string
	message  string

	// members holds EVERY member whose resource is not the subject, deduped and
	// sorted by (namespace, name, kind). It is deliberately uncapped: DrillDown
	// must be able to reach all of them, so truncation belongs in Describe's
	// printed list ("showing 10 of 50"), not in the stored data.
	members []memberRef
}

// count is the row's COUNT cell: the fan-out, i.e. how many OTHER resources this
// one row stands for. It is derived rather than stored so it cannot drift from
// the member list, and it is a count of resources rather than of findings — two
// findings on one pod are one affected thing.
//
// A subject-level finding contributes nothing: the subject is the row's header,
// not one of the things it fans out to. So a standalone pod, and a Deployment
// reported degraded on its own, both read 0.
func (g grouped) count() int { return len(g.members) }

// group folds collect's flat findings into one row per (subject, category,
// fingerprint) and is the stage that turns 50 crashlooping pods into a single
// row. It is a pure function over its input: no clock, no store, no registry, so
// two calls over the same slice are byte-identical.
//
// # Identity, and everything deliberately excluded from it
//
// The ID is hash(subjectKey, category, fingerprint) and NOTHING else. Every
// exclusion below is an input that changes between two polls of an unchanged
// cluster; each one that reached the hash would destroy and re-create the row on
// the next informer tick, and a pane drilled into that row would lose its anchor
// (resolveSnapSourceObject matches a drill source by row name alone).
//
//   - Finding.Reason — the single most tempting input and the worst. A crashing
//     container oscillates CrashLoopBackOff → Error → Failed as the kubelet
//     restarts it; an image pull flaps across ImagePullBackOff → ErrImagePull →
//     ImageInspectError. Category exists precisely to absorb these families, and
//     the live token is still displayed in REASON.
//   - the member's own name — pods are replaced (rescheduled, rolled, evicted)
//     while the workload stays broken, so a pod-keyed row dies every few minutes
//     on a workload that never recovered. The owner-collapsed SUBJECT is the
//     anchor; that is the whole reason collect resolves one.
//   - COUNT — the fan-out grows and shrinks as replicas fail and recover.
//   - Finding.Message — churns with back-off durations, restart counts and
//     timestamps embedded in kubelet text.
//   - Finding.Severity — not merely unstable but MUTATED after classification:
//     dedupe (dedupe.go) promotes a surviving row to the maximum severity it
//     absorbed, so hashing it would re-anchor the row whenever the mix of
//     findings underneath it shifted.
//   - restart counts and any timestamp (firstSeen/lastSeen, creationTimestamp) —
//     they move on every poll by definition.
//   - the subject's apiVersion — see subjectKey; a CRD graduating v1beta1 → v1
//     must not re-anchor its rows.
//
// The row NAME, however, does carry the category, and a category flip therefore
// DOES re-anchor the drill-down (crashloop → container_waiting is a new row).
// That is accepted rather than accidental: an issues row has no top-level
// kind/apiVersion, so resolveSnapSourceObject can only match on metadata.name,
// and a name of <kind>.<ns>.<name> alone would make two categories on one subject
// indistinguishable — the second row would resolve to the first. Losing the
// anchor on a category flip is the smaller failure than resolving a drill-down to
// the wrong incident.
//
// # Grouping
//
// The bucket key is the ID and nothing else, which has one intentional
// consequence worth stating out loud: members of DIFFERENT kinds fold together
// when they resolve to the same subject and category (a StatefulSet's pod and its
// PVC, say). The row is a statement about the subject, so that is correct, not a
// bug — DrillDown handles the mixed list by falling back to the subject.
func group(items []collected) []grouped {
	buckets := map[string]*foldBucket{}
	for _, c := range items {
		// One key builder for both sides on purpose: "is this member the
		// subject?" must be exactly the same question the ID hashes over, or a
		// subject could be counted as a member of its own row.
		sk := subjectKey(c.subjectGVR, c.subject.GetNamespace(), c.subject.GetName())
		mk := subjectKey(c.memberGVR, c.member.GetNamespace(), c.member.GetName())
		id := identityOf(sk, c.finding.Category, c.finding.Fingerprint)

		b, ok := buckets[id]
		if !ok {
			b = &foldBucket{rep: c, seen: map[string]bool{}}
			buckets[id] = b
		} else if betterRepresentative(c, b.rep) {
			b.rep = c
		}

		if mk == sk || b.seen[mk] {
			continue
		}
		b.seen[mk] = true
		b.members = append(b.members, memberRef{
			gvr:       c.memberGVR,
			namespace: c.member.GetNamespace(),
			name:      c.member.GetName(),
			kind:      memberKind(c),
		})
	}

	out := make([]grouped, 0, len(buckets))
	for id, b := range buckets {
		out = append(out, b.materialise(id))
	}
	// Map iteration is randomised, so the slice must be ordered before it leaves.
	// This is NOT the display order — SetObjects re-sorts every row set through
	// sortObjects (severity, then name) and would discard any order chosen here.
	// It exists so group is a deterministic function, which is what lets a test
	// compare two scans byte for byte.
	slices.SortFunc(out, func(a, b grouped) int {
		return cmp.Or(strings.Compare(a.name, b.name), strings.Compare(a.id, b.id))
	})
	return out
}

// foldBucket accumulates one group while the fold runs. It keeps the representative
// as a whole collected rather than as copied-out fields so the comparator can see
// every tiebreak it needs.
type foldBucket struct {
	rep     collected
	members []memberRef
	// seen dedupes members by the same key the subject comparison uses: two
	// findings on one resource make it one member, not two.
	seen map[string]bool
}

func (b *foldBucket) materialise(id string) grouped {
	slices.SortFunc(b.members, func(x, y memberRef) int {
		return cmp.Or(
			strings.Compare(x.namespace, y.namespace),
			strings.Compare(x.name, y.name),
			strings.Compare(x.kind, y.kind),
			// Not part of the documented order, but two kinds can share a name
			// across API groups and the sort must still be total.
			strings.Compare(x.gvr.Group, y.gvr.Group),
			strings.Compare(x.gvr.Resource, y.gvr.Resource),
		)
	})
	rep := b.rep
	return grouped{
		id:          id,
		name:        rowName(rep.subjectKind, rep.subject.GetNamespace(), rep.subject.GetName(), rep.finding.Category, rep.finding.Fingerprint),
		subject:     rep.subject,
		subjectGVR:  rep.subjectGVR,
		subjectKind: rep.subjectKind,
		category:    rep.finding.Category,
		severity:    rep.finding.Severity,
		reason:      rep.finding.Reason,
		message:     rep.finding.Message,
		members:     b.members,
	}
}

// subjectKey identifies the object a finding is attributed to, globally and
// uniquely: group|resource|namespace|name.
//
// It is also used to identify MEMBERS, because the fold's "this member is the
// subject" test has to be the identical comparison — a second, subtly different
// one is how a subject ends up counted in its own fan-out.
//
// The resource is the machine-stable spelling of the Kind (unique within its
// group, and never renamed the way a display Kind could be), and the VERSION is
// deliberately absent: a CRD graduating v1beta1 → v1, or discovery preferring a
// different served version between polls, must not re-anchor every row about it.
//
// No "scope" segment. A grouping-scope term was in an earlier draft, ported from
// radar, and dropped in review: this key is already globally unique, so a scope
// would add a segment to the hash, the row name and every test table for no
// behaviour at all.
func subjectKey(gvr schema.GroupVersionResource, namespace, name string) string {
	return gvr.Group + "|" + gvr.Resource + "|" + namespace + "|" + name
}

// identityOf is the fold key: a short digest of the three — and only three —
// stable identity inputs. See group's doc comment for the full exclusion list and
// why each excluded input flaps.
//
// The digest is truncated to 64 bits. It is an in-process grouping key with a
// lifetime of one scan, not a security boundary, and a collision would merge two
// rows on one screen; 64 bits is far past the point where that is a real risk for
// the few hundred findings a cluster produces.
//
// Fields are separated by NUL, which no Kubernetes name, category or fingerprint
// can contain, so no combination of inputs can be re-read as a different one.
func identityOf(subjectKey string, category plugin.Category, fingerprint string) string {
	sum := sha256.Sum256([]byte(subjectKey + "\x00" + string(category) + "\x00" + fingerprint))
	return hex.EncodeToString(sum[:8])
}

// rowName builds the row's metadata.name:
// <lowercased-kind>.<ns>.<name>.<category>[.<fp8>], with the namespace segment
// dropped for a cluster-scoped subject and the category segment dropped when
// there is none. The kind is lowercased so the name reads as one token rather
// than as a sentence with a capital in the middle.
//
// This name IS the drill-down contract. An issues row carries no top-level
// kind/apiVersion, so resolveSnapSourceObject (internal/app/app.go) re-resolves a
// drilled pane's source by matching this string against the plugin's freshly
// scanned rows — meaning it must be derived purely from stable identity (never a
// counter, an index or a timestamp) and must be unique across the rows of one
// scan.
//
// It carries the category for uniqueness, and that has a cost: a subject whose
// category flips re-anchors the row and a pane drilled into it loses its source.
// The alternative is worse — two categories on one subject would produce the same
// name and the second would silently resolve to the first.
//
// The fingerprint is HASHED rather than embedded: it is an opaque detector string
// (conventionally `<Reason>|<hash(message)>`) that may contain separators or
// spaces, while the name is a single display-facing token.
//
// Residual, accepted: the name uses the Kind while the ID uses the API group and
// resource, so two same-named subjects of the same Kind in different API groups
// (a CRD kind "Deployment", say) would share a row name while holding distinct
// IDs. Nothing in the current scan table or owner walk can produce that pair, and
// widening the name to carry the group would make every row name unreadable.
func rowName(kind, namespace, name string, category plugin.Category, fingerprint string) string {
	var b strings.Builder
	b.WriteString(strings.ToLower(kind))
	if namespace != "" {
		b.WriteString("." + namespace)
	}
	b.WriteString("." + name)
	if category != "" {
		b.WriteString("." + string(category))
	}
	if fingerprint != "" {
		sum := sha256.Sum256([]byte(fingerprint))
		b.WriteString("." + hex.EncodeToString(sum[:4]))
	}
	return b.String()
}

// betterRepresentative reports whether a should speak for the group instead of b.
//
// It is a TOTAL order, and that is a hard requirement rather than tidiness: the
// representative supplies the row's severity, REASON and MESSAGE, so a comparator
// with ties lets those cells flicker between polls as the input order shuffles
// (collect walks store buckets, whose iteration order is not guaranteed). In a
// TUI that redraws in place, a cell changing under a stationary cursor reads as
// the cluster changing.
//
// Severity descends first — the worst finding in the group is the one worth
// showing, and it makes the row's severity the maximum over its members by
// construction. Everything after it is a lexicographic tiebreak over the member's
// identity and then the finding's text, chosen only because it is stable and
// fully ordered; nothing about it is meaningful.
func betterRepresentative(a, b collected) bool {
	if a.finding.Severity != b.finding.Severity {
		return a.finding.Severity > b.finding.Severity
	}
	return cmp.Or(
		strings.Compare(a.memberGVR.Group, b.memberGVR.Group),
		strings.Compare(memberKind(a), memberKind(b)),
		strings.Compare(a.member.GetNamespace(), b.member.GetNamespace()),
		strings.Compare(a.member.GetName(), b.member.GetName()),
		strings.Compare(a.finding.Reason, b.finding.Reason),
		strings.Compare(a.finding.Message, b.finding.Message),
	) < 0
}

// memberKind names a member's Kind, falling back to its GVR's resource. The
// fallback is not defensive padding: Store hands out objects exactly as the
// informer cached them and a cached object is not guaranteed to carry a kind, and
// a blank one would both make the member sort non-total and print as "/default/api".
func memberKind(c collected) string {
	if k := c.member.GetKind(); k != "" {
		return k
	}
	return c.memberGVR.Resource
}
