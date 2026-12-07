# CLAUDE.md

Project-specific conventions and invariants for aku.

## Conventions

### Secret/ConfigMap data extraction invariant

`containers.IndexByName`, `containers.ConfigMapData`, `containers.ConfigMapTextData`,
`containers.SecretData` and `containers.SecretTextData`
(`internal/plugins/containers/resolvers.go`) are the single source of truth for
turning `*unstructured.Unstructured` ConfigMaps/Secrets into a `map[string]string`:
`IndexByName` keys objects by `metadata.name`; `ConfigMapData` returns `.data`
as-is and base64-decodes `.binaryData`; `SecretData` base64-decodes both `.data`
and `.binaryData` (raw fallback on decode error). For both, `.data` keys win over
`.binaryData` keys, and a nil map is returned when neither field has entries.
The `env`/`envFrom` resolvers, `DescribeContainer` (describe.go), and the pods
volume/imagePullSecret reveal all index via `IndexByName` and read through these —
never re-decode `.data`/`.binaryData` inline; reuse these primitives. The
imagePullSecret non-docker fallback intentionally calls `SecretData` but emits
keys only (values suppressed).

`ConfigMapTextData` is the one deliberate asymmetry among them:
it returns `.data` ONLY and does **not** merge `.binaryData`. It exists for the
one question `ConfigMapData` cannot answer — whether a `configMapKeyRef`
resolves. The kubelet sources env vars from `.data` alone, so a
`configMapKeyRef` naming a `.binaryData` key genuinely fails at runtime, and the
merging accessor would report that key present and hide exactly that bug. So:
everything that *renders* a ConfigMap's contents wants the merged view and keeps
using `ConfigMapData`; only key-existence checks for env references (today
`workload.MissingRefs`) want the `.data`-only one. Adding this accessor beside
the others, rather than reading `.data` inline in `workload`, is what keeps
this invariant intact.

**The two key-existence primitives — and only those two — return a READABILITY
bool**, `ConfigMapTextData(obj) (map, ok)` and `SecretTextData(obj) (map, ok)`.
`ok` is false when `.data` (or, for `SecretTextData`, `.binaryData`) does not
decode as a string map, and a key check MUST treat it as unverifiable and stay
silent. Without the bit an unreadable `.data` decodes to an EMPTY map, which is
byte-for-byte the answer an object with no keys gives — so a malformed ConfigMap
would fabricate a `MissingConfigMapKey` finding for every key referenced into it,
the exact false-positive direction `workload.RefExists`' coverage tri-state exists
to prevent one level up (at the bucket rather than the object). The rendering
accessors `ConfigMapData`/`SecretData` deliberately keep their single return
value and swallow the same error: half a malformed object is still worth
displaying, and there is no finding to fabricate. `SecretTextData` returns exactly
`SecretData`'s map — a Secret has no `.binaryData` in the API, so there is nothing
for the env path to exclude and only the second return value is new.

### Pane focus invariant

`Layout.reconcileFocus()` is the single source of truth for pane + detail-panel
focus/selection state. Focus transitions (`FocusNext`/`FocusPrev`,
`FocusSplitAt`, `MoveFocusedSplit`, `AddSplit`, `AddTerminalSplit`,
`CloseCurrentSplit`, `FocusDetails`, `FocusResources`) must only mutate
`focusIdx`/`focusTarget` then call `reconcileFocus()` — never hand-roll
Blur/Focus loops. (`CloseCurrentSplit` skips `reconcileFocus()` on its quit
path — when it returns `true` for the last split — because the app exits rather
than re-renders.)

Cursor-row *styling* in table.go `renderRow` is driven by `RowStyleFunc` + the
live `selectionActive` flag and never consults the table's internal `focus` flag;
that flag only gates keyboard movement in the table's `Update()`. `selectionActive`
is a field on `table.Model` (set via `SetSelectionActive`), read live by
`renderRow`, and passed as the `active` arg to `RowStyleFunc(index, isCursor,
active)`. There is no `styles.Selected` accent/dim swap anymore (and
`TableSelectedDimStyle` is gone): the cursor row gets a cursor style only when
`selectionActive` is true — identically for healthy and unhealthy rows, differing
only in style (accent fill vs red/yellow fill); when `selectionActive` is false the
cursor row renders like any other (plain, or just the health fg-tint).

`ResourceList.applyFocus(border, selection)` is the ONLY setter of the two focus
bits: `focused` drives border + keyboard input (→ `table.Focus()/Blur()`), and
`selectionActive` drives cursor visibility (→ `table.SetSelectionActive`). The three
methods `Focus`/`Blur`/`BlurBorder` are thin wrappers over it.

**A blurred `TerminalPane` refuses input, and the guard has to live in the pane.**
`App.update`'s `tea.KeyPressMsg`/`tea.PasteMsg` arms dispatch on
`layout.FocusedPane()` — `focusIdx` ALONE — so a terminal split whose detail
panel took input focus is still the pane they find. `TerminalPane.HandleKey` and
`HandlePaste` therefore open with a `!t.focused` guard (returning
`handled=false` / `nil` so the key falls through to the trie), beside the
existing `exited` one. Without it a click on the detail/YAML/logs pane
(`handleMouseClick` → `FocusDetails()`, which does not care what kind of pane is
focused) blurs the terminal — border dimmed, cursor gone, since `CursorPos`
*does* check `focused` — while every keystroke keeps reaching the container's
stdin. `t.focused` is the right predicate rather than an app-side
`layout.FocusedResources()`: `reconcileFocus` already folds in `rightVisible`,
which `focusTarget` alone does not (it can read `Details` with no panel shown).

The terminal's two focus-move paths must stay in lockstep, on BOTH ends.
Key-side: nav mode accepts `shift+left/right/up/down` as aliases for
`h/l/k/j`, since holding shift through the prefix is how the global focus keys
are actually typed — and nav mode never consults `isCaptured` (that check lives
in the `modeTyping` branch), so an unlisted key hits the switch's `default` arm
and is silently eaten rather than falling through to the trie. App-side:
`routeTerminalKey` maps `PaneCmdFocus{Left,Right,Up,Down}` through
`paneFocusCommand` to the app's own `focus-{left,right,up,down}` commands — the
same ones the captured shift+arrow bindings run — so `ctrl+a h/j/k/l` is
orientation-aware and can reach the detail panel. It must not go back to calling `FocusPrev`/`FocusNext`
directly. Those command arms gate their `FocusDetails()` branch on
`FocusedPane() != nil`, not `FocusedSplit() != nil` (which is nil for a terminal
pane), so a terminal split can hand input to the panel by keyboard exactly as it
can by mouse.

### Manifest pseudo-context invariant

The `manifests` context (manifest-visualization mode) is a **pinned, nil-client
static cluster** installed via `Manager.RegisterPinned` and identified by
`Manager.IsPinned(ctx)`. Pinned clusters are NOT ordinary connected clusters:
they appear in `Entries()`, are exempt from `SyncRefs` teardown (a pinned cluster
with zero open panes is never deleted and its cache is never cleared), and are
returned verbatim on re-select — never re-dialed through `connect →
RegisterConnected` (which would build a fresh empty store). Code that tears down,
re-dials, or repopulates clusters by walking refs must skip pinned ones; `Ctrl+r`
on a manifest cluster *rebuilds and re-registers* it (informer-based
`UnsubscribeAll`/re-subscribe won't repopulate a static store).

Because `k8s.Store.List(gvr, ns)` reads only the `(gvr, ns)` bucket, every
namespaced manifest object is `CacheUpsert`'d twice — into its own-namespace
bucket AND the `""` (All Namespaces) bucket — so per-namespace and "All
Namespaces" views both populate.

Manifest provenance rides as the `manifest.SourceAnnotation`
(`aku.dev/manifest-source`) metadata annotation: the `# Source:` path for parsed
objects, the literal `"synthesized"` for fabricated ones. It surfaces in the YAML
view for every kind for free — do not add per-plugin describe plumbing for it.

### Nav-stack direction invariant

The per-pane nav stack grows in **multiple** directions, encoded on each frame as
`NavSnapshot.Direction NavDirection` (an enum, not a bool): `NavChild` (the zero
value — Enter/`enter-detail`, via the `DrillDowner.DrillDown` method, child-ward),
`NavParent` (Backspace/`nav-parent`, via `DrillUp`, parent-ward), and `NavNode`
(`gN`/`oN`, via `GoToNode`, the pod→hosting-node jump). Escape is the single linear
unwind that pops any kind. `refreshDrillDownSplit` MUST switch on `snap.Direction`
BEFORE the `snap.Plugin.(plugin.DrillDowner)` type-assert: **any non-`NavChild`
direction branches before the `DrillDowner` assert**, because a `NavParent`/`NavNode`
frame's `snap.Plugin` is itself a `DrillDowner` (e.g. pods → containers), so falling
through would re-run that drill-down and clobber the view. On the `NavParent` branch
it delegates to `refreshParentWardSplit` (`internal/app/app.go`), which re-fetches the
source child (via `resolveSnapSourceObject`) and re-runs `DrillUp` to rebuild the
parent. Parent resolution goes through the per-plugin `DrillUp` interface. For
ownerRef-based parents this delegates to the single `workload.FindParentByOwnerRef`
(ownerReferences-based, `controller: true` preferred, else first) — never re-read
`metadata.ownerReferences` inline elsewhere; add a `DrillUp` method instead. Not
every parent is ownerRef-based, though: non-owned parents (e.g. endpointslices → service,
which carry no ownerReference) instead resolve through a label-match resolver
(`workload.FindServiceForEndpointSlice`) per the Service↔EndpointSlice drilldown invariant
below — still behind a `DrillUp` method, just not via `FindParentByOwnerRef`.

On the `NavNode` branch it delegates to `refreshNodeWardSplit` (`internal/app/app.go`),
which re-fetches the source pod (via `resolveSnapSourceObject`) and re-runs the source
plugin's `GoToNode` to rebuild the single-node view. Crucially — and symmetrically with
`refreshParentWardSplit`'s `DrillUp` route — it asserts `snap.Plugin.(plugin.NodeLinker)`
and calls that, NOT `workload.FindNodeForPod` directly: a `NavNode` frame's `snap.Plugin`
is the SOURCE plugin (pods), which IS a `NodeLinker`, so this is the inverse-symmetric of
the parent-ward `DrillUp` route. Pod→node resolution thus goes through the per-plugin
`plugin.NodeLinker` interface (`GoToNode`, implemented by pods), which delegates to the
single `workload.FindNodeForPod` (reads `spec.nodeName`, resolves the `nodes` plugin,
reads the cluster-scoped `""` bucket) — the inverse of `workload.FindPodsByNodeName`, and
the single source for pod→node resolution; never re-read `spec.nodeName` inline elsewhere.

`refreshParentWardSplit` and `refreshNodeWardSplit` both deliberately return WITHOUT
calling `SetObjects` when the source object can't be found, or when `DrillUp` yields a
nil parent / `GoToNode` yields a nil (or not-yet-cached) node (e.g. the target
store bucket isn't synced yet) — they leave the view unchanged so the next
`ResourceUpdatedMsg` can retry. This is the opposite of the child-ward path, which
`SetObjects` even on an empty child set.

`ResourceList.navFloor` is Escape's pop floor. The clear-overlay pop guard in
`commands.go` is `Depth() > NavFloor()`, NOT `InDrillDown()`. Split-opened drills
(`split-children`/`split-parent`/`split-nav-node`) `SetNavFloor(1)` so they live-refresh
(`InDrillDown()`, which stays `Depth() > 0`, still triggers `refreshDrillDownSplits`)
yet Escape can't unwind past their home drill into a root the split never showed.
In-pane drills keep `navFloor = 0`.

### Service↔EndpointSlice drilldown invariant

The `svc → endpointslice → pods` chain and its `endpointslice → svc` parent-ward
`DrillUp` are **label-matched** via `kubernetes.io/service-name`, NOT name-matched
and NOT ownerRef-based: an EndpointSlice carries the `kubernetes.io/service-name`
label pointing at its Service, and a Service may have N sharded slices — so these
drilldowns do NOT go through `workload.FindParentByOwnerRef`.
`workload.FindEndpointSlicesForService` (svc→slices, label match in the svc
namespace, returns N), `workload.FindPodsByEndpointSlice` (slice→pods, scanning the
FLAT `endpoints[]` for `targetRef` with `kind == "Pod"`, INCLUDING all regardless
of `conditions.ready`, deduped by `targetRef.uid` when present else the resolved
pod's namespace/name composite — NOT the pod's `GetUID()`, which would collapse
distinct blank-uid pods), and `workload.FindServiceForEndpointSlice` (slice→svc
`DrillUp`, label match in the slice namespace) are the ONLY resolvers — never
re-scan `endpoints[].targetRef` or re-match by the `kubernetes.io/service-name`
label inline elsewhere; add a method/delegate instead. The
`services`/`endpointslices` plugins reference `workload.ServicesGVR` /
`workload.EndpointSlicesGVR` as the single-source GVRs (mirroring `nodes` →
`workload.NodesGVR`) — never redefine the literals. The manifest fabricator
(`internal/manifest/synth.go` `fabricateEndpointSlice`) stamps the
`kubernetes.io/service-name` label, a flat `endpoints[]` with `targetRef`
(`kind:Pod` and `name` always present; `namespace` and `uid` included when
non-empty and omitted otherwise), `conditions.ready: true`, and top-level
`ports[]` — so manifest-mode `endpointslice → pods` resolves through the same
`FindPodsByEndpointSlice` path as a live cluster. The `endpoints` plugin is now a
plain listable/describable resource with no drilldown.

### Issues triage-queue invariant

This section is long because every claim under it is load-bearing. It is split
into `####` sub-sections so a change to one concern can be checked against the
paragraph that governs it without reading the rest:

- Populate: the read and write paths
- Identity, the row name and category families
- The row payload: `_source` and `_members`
- Two-layer detection: kinds detect, the pipeline folds
- Scan cost
- Coverage and sync
- The owner walk and its memo
- Subscription: what the scan watches
- Dedupe: the two passes
- Refresh and teardown lifecycle
- Deliberate divergences and the describe path
- Scope

#### Populate: the read and write paths

`plugin.Populate(p, cl, ns)` is the single entry point for reading a plugin's
self-supplied rows: it tries `ClusterPopulating.ObjectsFor(cl, ns)` first, falls
back to `SelfPopulating.Objects()`, and reports `PopulateNotSupported` only for a
plugin that implements neither. Every app populate site goes through it, with no
exception — in `internal/app/app.go`: startup `-r` panes,
`refreshSelfPopulatingSplits`, `refreshClusterPopulatingSplits` and
`resolveSnapSourceObject`; in `internal/app/commands.go`: the two Escape pop-nav
refreshes, the contexts drill, `subscribeAndPopulate` and the port-forward delete.
Never hand-roll a `SelfPopulating` type assert at a new call site: that site would
silently skip every `ClusterPopulating` plugin, and the failure is invisible rather
than loud.

**`Populate`'s status is a THREE-way answer, and row-writing sites must branch on
all three.** `PopulateNotSupported` (read the informer store instead — use
`st.Supplies()` for that question), `PopulateRows` (rows produced, possibly zero:
call `SetObjects`, which clears the pane when the slice is empty), and
`PopulateUnavailable` (a `ClusterPopulating` plugin returned nil: it could not scan,
so SKIP `SetObjects` and leave the pane's rows for the next tick). That third state
is the nil-vs-empty contract on `ClusterPopulating`, hoisted into the helper so it
cannot be lost at a call site — which is exactly what happened when only
`refreshClusterPopulatingSplits` tested the nil by hand: the Escape pop-nav site
sits OUTSIDE its `store != nil` guard and blanked a populated queue to "nothing is
broken" on a storeless cluster. `SelfPopulating` is deliberately unaffected: a nil
`Objects()` has always meant "no rows" and is reported as `PopulateRows`, so
aku-messages / portforwards / api-resources / contexts / helmreleases behave exactly
as before.
The startup `-r` site is the cautionary example: unconverted, `aku -r issues`
subscribed a bogus informer for the synthetic `_ktui` GVR, never called
`ObjectsFor`, and so never subscribed any of the real GVRs — no `ResourceUpdatedMsg`
ever arrived and the pane stayed permanently empty with no error at all (worse in
manifest mode, where a pinned static store fires no update messages to recover
on). Implementations of both interfaces MUST be stateless: one registered
instance serves every pane on every cluster, so per-pane state on the plugin
would be overwritten by whichever pane refreshed last and two panes on different
clusters would race. That is precisely why a push-based `SetCluster(cl, ns)`
setter (the `PaneCountSetter` pattern) was rejected in favour of per-call
arguments.

**`refreshClusterPopulatingSplits` is the WRITE path, and a second
`ClusterPopulating` plugin MUST wire it up.** `Populate` above is only how rows are
*read*; what makes such a pane live is the `a = a.refreshClusterPopulatingSplits(msg.Context)`
call in the `k8s.ResourceUpdatedMsg` arm of `App.Update` (`internal/app/app.go`).
It is needed because these rows derive from OTHER kinds' informer caches, so the
pane's own GVR never appears on an update message and the layout's GVR-matched
`UpdateSplitObjects` can never repaint it — without the call an issues pane would
show its first (near-empty) scan forever. Three properties are load-bearing:
`split.Context() != ctxName` is **strict equality** (mirroring
`UpdateSplitObjects`, so a tick from one cluster never re-scans a pane pinned to
another, and a pane with an empty context matches nothing); panes in a drill-down
are **skipped**, because `refreshDrillDownSplits` owns their content on this same
message and the two must not fight over one pane; and a **nil** scan result skips
`SetObjects` entirely so a degraded tick cannot blank a pane that is showing rows —
`nil` is "no data yet", a non-nil empty slice is "nothing is broken". That last one
is not tested by hand here: the type assert is only the filter for which panes this
refresh owns, the rows come from `plugin.Populate`, and the branch is
`st != plugin.PopulateRows`.
Re-scanning on ANY updated GVR is deliberate (see the CPU note below); a
`ScannedGVRs()` interface to narrow it was considered and rejected.
The `all` plugin (`internal/plugins/all`, the `kubectl get all` table) is the
second `ClusterPopulating` plugin and rides on this same path with no extra
wiring: it is stateless, returns nil only when there is no store, skips a kind
with no registered plugin BEFORE `Subscribe`, and proxies `Describe`/`YAML`/
`EventSubject`/`DrillDown` to the owning kind through `_gvr` + `_source` exactly
as issues does. Its row name is `<lowercased-kind>.<ns>.<name>` for the same
name-alone drill-resolution reason as the issues row name. It additionally
implements `plugin.Sourcer` (`Source(obj) (plugin, object, ok)`), which is how
the app's `delete` and `edit` arms reach the REAL object: `deleteTargetFor`
(`internal/app/commands.go`) resolves the `(gvr, scope, object)` PER ROW — a
selection on the table may mix kinds — before the delete closure is built, drops
rows with no source rather than issuing them against the `_ktui` GVR, and the
edit arm checks `Sourcer` BEFORE its `_ktui` inert guard. Issues deliberately
does not implement `Sourcer` (deleting a folded row's subject from a triage
queue is not an obvious intent), so `ctrl+d`/`e` stay inert there.

#### Identity, the row name and category families

**An issue row's identity is `hash(subjectKey, category[, fingerprint])`, over
the SUBJECT — not over the object the problem was detected on.** `subjectKey`
(`internal/plugins/issues/group.go`) is `group|resource|namespace|name` of the
**owner-collapsed** subject: the API group and the plural resource, deliberately
NOT the version, so a CRD graduating `v1beta1 → v1` does not re-anchor its rows.
`identityOf` hashes that with the category and, when the detector supplied one,
the fingerprint — the cause discriminator that keeps a workload missing both a
ConfigMap and a Secret at two rows instead of silently dropping one. Everything
that flaps is excluded from the hash on purpose, and every exclusion has a
concrete failure mode behind it: `Reason` (one crashing container oscillates
`CrashLoopBackOff → Error → Failed` between polls), the member pod's own name (a
rollout replaces every pod name under a stable owner), `Count` (replicas come and
go), `Message`, `Severity` (a Warning promoted to Error mid-incident is the same
incident), and every timestamp. Hash anything on that list and the row is
destroyed and re-created every few seconds, taking any pane drilled into it with
it. `subjectKey` also keys MEMBERS, deliberately: "is this member the subject?"
must be the identical comparison the ID hashes over, and it doubles as the member
dedupe key — a second, subtly different comparison is how a subject ends up
counted in its own fan-out.

**The row NAME is the ENTIRE drill-down contract, and it carries the category.**
Names are `<lowercased-kind>.<ns>.<name>.<category>[.<fp8>]` (`rowName` — one
builder for the whole package; scan.go's second copy was deleted, because two
row-name constructions in one package is exactly the drift that breaks drill-down
silently), or `<lowercased-kind>.<name>.…` for a cluster-scoped subject; `fp8` is
the first four bytes of the fingerprint's sha256, hashed rather than embedded
because a fingerprint is an opaque detector string that may hold separators. They MUST be
derived from the subject's identity — never counted, indexed or time-derived.
`resolveSnapSourceObject` (`internal/app/app.go`) re-resolves a drill frame's
source by matching name+kind+apiVersion among the plugin's freshly returned rows,
but an issues row carries **no** top-level `kind`/`apiVersion` (only `metadata`
plus the `_`-prefixed display fields and `_source`), so `snap.ParentKind` /
`snap.ParentAPIVersion` arrive empty and both of those clauses short-circuit to
true. The name is therefore matched **alone**, with no corroborating signal: an
unstable or duplicate row name silently breaks Enter on the next informer tick
and nothing else will catch it. For the same reason `_kind` never comes from
`obj.GetKind()` FIRST: a store-cached object is not guaranteed to carry a
non-empty kind, and an empty one would corrupt the row name rather than merely
blank a cell. Where it does come from depends on which subject the fold chose —
for a SELF subject, the static `scanEntry` table entry (`subjectResolver.resolve`,
collect.go); for an owner-collapsed subject, `subjectKind` (collect.go), which
prefers the cluster's discovery index (`disc.KindForGVR`, guaranteed to know the
GVR because `FindTopOwner` only follows hops it resolved THROUGH discovery) and
falls back to `obj.GetKind()` only when there is no index at all. That fallback is
not the bug the rule is about: an owner whose kind resolves to `""` either way is
discarded and the member becomes the subject, so a blank never reaches a row name.
And because the name carries the
category, **a category flip RE-ANCHORS the drill-down** — accepted, documented,
not accidental. The category has to be in the name (two categories on one subject
would otherwise collide on one row name), so the fix for the churn lives at the
other end: make each category absorb its reason family, per the next paragraph,
rather than stripping the category out of the name. One residual collision is
accepted and documented on `rowName`: the name uses the Kind while the ID uses
(group, resource), so two same-named subjects of the same Kind in *different* API
groups would share a name while holding distinct IDs. Nothing in the scan table
or the owner walk can produce that pair today, and putting the API group in every
name would make the queue unreadable.

**Category absorbs the reason FAMILY, and the crash family is the cautionary
tale.**
`CrashLoopBackOff`, `Error`, `Failed`, `Signal:N` and `ExitCode:N` are five
spellings the kubelet gives one incident, so `podCategory`
(`internal/plugins/pods/colors.go`) maps all five to `plugin.CategoryCrashLoop`;
the pull family (`ImagePullBackOff`, `ErrImagePull`, `InvalidImageName`,
`ImageInspectError`) collapses to one `CategoryImagePullFailed` the same way, and
`nodes` folds its Warning pressure verdict into `node_not_ready` beside
`NotReady`. **A new `HealthCategory` implementation MUST fold its reason
families.** This is not theory — it shipped broken and unit tests did not catch
it. The identity layer was correct (`group_test.go`'s
`TestIdentityIgnoresReasonOscillation` already drove the three crash reasons
through one hand-built category); the pods plugin silently supplied THREE
categories for that one family, with `Error`/`Failed`/`Signal:N`/`ExitCode:N` all
falling through to `CategoryUnknown`, and nothing below the plugin could tell.
Two defects followed from the one mapping: the row name flipped
`pod.default.api.crashloop → pod.default.api.unknown` mid-incident and re-anchored
the drill-down, and — because `CategoryUnknown` is not in `childCategories` — the
parent rollup stopped suppressing, so the DaemonSet duplicate the whole fold
exists to remove came back on every `Error` tick. Only end-to-end verification
found it. A category is the family KEY that must not move while the reason flaps;
it is not a severity judgement about how many times something has crashed. (The
open-endedness of the pod vocabulary stands: map the known families, prefix-match
the generated forms, and return `CategoryUnknown` for the rest so a novel kubelet
string stays visible in the queue instead of being dropped.)

**One family cannot be read off the reason string at all, which is why
`HealthCategory` — not `podCategory` — has the last word.** An OOM-killed
container alternates `OOMKilled` (terminated: `computePodStatus` copies a
terminated container's reason into the phase) and `CrashLoopBackOff` (waiting out
the back-off) across successive informer ticks, and the second spelling is
indistinguishable from any other crash loop, so the row name flipped
`pod.ns.api.oom_killed` ↔ `pod.ns.api.crashloop` mid-incident and re-anchored the
drill-down. `pods.HealthCategory` therefore consults
`lastState.terminated.reason` when the reason is exactly `CrashLoopBackOff` and
answers `oom_killed` when the last death was an OOM (radar does the same, through
its `LastTerminatedReason` field). The container is chosen by mirroring
`computePodStatus`'s own reverse walk over `status.containerStatuses`
(`lastTerminatedReason`, colors.go), so the lastState read belongs to the SAME
container the reason came from; a second, "obvious" selection rule answers for a
different container on any pod with more than one. This lives in the
CLASSIFICATION layer only — `computePodStatus`, `RowHealth`, `HealthReason` and
the pods STATUS column are byte-identical with and without a `lastState` — and
`oom_killed` is NOT folded into `crashloop`. `Init:CrashLoopBackOff` is
deliberately untouched: `init_container_failed` already absorbs the whole init
family.

**`readiness_failed` is its own category, and its absence from
`symptomCategories` is the point of it.** The `NotReady` / `NotReady (x/y)`
reasons are produced only for a pod whose containers are RUNNING, so a missing
ConfigMap/Secret/imagePullSecret structurally cannot be the cause — the container
was already built. While they shared `container_waiting`, dedupe pass 2 folded
the readiness row into a missing-reference row on the same subject and promoted
that row to Error, showing "MissingImagePullSecret" for a failing probe:
misattribution, which is worse than the duplication the fold exists to remove. It
IS in `childCategories` — a failing probe under a degraded workload is still one
incident.

**Two replica-invariance rules on `plugin.Finding`, stated separately because
they hold for different reasons.** `Fingerprint` must be byte-identical across
replicas of one cause because it is an **identity input**: vary it per pod and N
replicas become N rows instead of one row with `COUNT N`. `Message` must be
replica-invariant for two independent reasons — the fold displays ONE
representative's message on behalf of every member, so a per-pod sentence would
be shown for pods it was not about; *and* the conventional fingerprint
(`plugin.FingerprintOf`, `<Reason>|<hash(message)>` — it lives beside `Finding`
because the contract it implements is documented on `Finding.Fingerprint`, and it
is the only construction of one in the tree) derives from it, so a
varying message re-breaks the first rule through the back door. A container name
in a message is fine; a pod name is not. `MissingRefs` has **two** sources of
per-replica variance to hold, not one. The first is the walk: it scans the pod
spec in a fixed order (imagePullSecrets → volumes → serviceAccount → containers →
initContainers), since first-site-wins under its per-pod dedupe means the walk
order chooses the message and therefore the fingerprint. The second is the
referenced object's own NAME, which is replica-invariant for every reference it
scans **except a StatefulSet's `volumeClaimTemplate` PVC** — `claimName` is
`<template>-<sts>-<ordinal>`, so three replicas name three different claims for
one authoring problem and the message cannot be invariant. That one branch
therefore fingerprints on the VOLUME name (template-derived, replica-invariant)
via `refScan.checkObjectAs`, while MESSAGE still names the concrete claim the
user has to go and look at: one row with `COUNT 3`, not three `COUNT 1` rows.
(`ephemeral.volumeClaimTemplate` has the same hazard and is skipped outright
instead, because it is also a routine false positive.) The rule bites from the
other side too: a reason carrying a live count (`0/3 selected pods ready`) is
fine to DISPLAY but must never reach the fingerprint — one replica appearing
would destroy and re-create the row.

**A fingerprint is for keeping CO-OCCURRING findings apart, never for labelling
mutually-exclusive ones — so the services detector fingerprints the SERVICE, not
the cause.** A workload missing both a ConfigMap and a Secret is two findings at
once, so `MissingRefs` fingerprints per missing object and gets two rows.
`services.Detect` returns at most ONE finding, so its three causes (`No
endpoints` / `0/N selected pods ready` / `Backing workload scaled to 0`) can never
need separating on one Service — and a fingerprint that discriminated them would
be embedded in the row name and re-anchor the row at every transition, two of
which happen INSIDE one incident: `live == 0` ↔ `live > 0, ready == 0` as the
last pod is rescheduled, and `NoEndpoints` → `ScaledToZero` at warm-up (the
scale-to-zero check's coverage is deliberately ungated, so it starts answering
only once the deployments bucket syncs). The causes stay distinguishable in
REASON, which is displayed and never hashed.

But the fingerprint must not be EMPTY either, and the reason is that **the row's
subject is not necessarily the Service**: `collect` owner-collapses every scanned
kind, so two Services owned by one CR — CNPG's `-rw`/`-ro`/`-r` trio, an
operator's per-role Services — share a `subjectKey` and a category. With no
fingerprint they shared an ID and folded into ONE row, which then showed one
Service's selector in MESSAGE on behalf of a Service with a different selector
(and could hide a `ScaledToZero` Warning behind another's `0/N ready` Error). So
the fingerprint is `plugin.FingerprintOf("ServiceNoEndpoints", "<ns>/<name>")`
(`services.finding`): identical across all three causes, distinct per Service,
and stable for exactly as long as the Service exists.

#### The row payload: `_source` and `_members`

**`_source` is a read-only alias, and `_members` is uncapped.** `issues.newRow`
stores `"_source": g.subject.Object` — the SUBJECT's object, not the member the
finding was detected on — where `g.subject` comes
straight out of `Store.Subscribe`/`List`/`Get`, so every row's `_source` aliases a
map the store's cache hands to every other reader. It is a stable snapshot rather
than a racing alias — `Store.CacheUpsert` DeepCopies on the way in and REPLACES
the map entry on update instead of mutating in place — but it is shared, so
nothing may write through it. The `y` path is safe only because
`plugin.MarshalYAML` DeepCopies before deleting `managedFields`; stripping in place
would delete the field from the cached object for every other view. Same rule as
the containers plugin's `_pod`: read it, never mutate it, copy first if you must
change anything.

`_members` holds every member's `{gvr, namespace, name}` ref — refs only, no
objects, re-fetched live through `Store.Get` on each `DrillDown`, because
`refreshDrillDownSplit` re-runs the drill on every informer tick and a scan-time
snapshot would drift within seconds. It is **deliberately not capped**: `DrillDown`
must reach every member of a fan-out, so a fifty-pod group must drill into fifty
pods. The ONLY cap is `describeMemberCap` in `Describe`, where a fifty-line list
is worse than a summary ("showing 10 of N"). Do not move that cap up into the row.
Two robustness rules ride along, both because this path re-runs per tick rather
than once: one malformed `_members` entry discards the WHOLE list and falls back
to the subject (returning the entries that happened to decode would present a
subset of a fan-out as if it were all of it, indistinguishably from a fan-out that
really shrank), and heterogeneous members also fall back to the subject, since a
child view takes exactly one `ResourcePlugin` and the fold's bucket key is the ID
alone — a StatefulSet's pod and its PVC really can land in one group.

#### Two-layer detection: kinds detect, the pipeline folds

**The queue is TWO layers and the split is the whole design: detection lives with
each kind, the pipeline lives in `internal/plugins/issues` and contains no
detection logic at all.** Per kind: `plugin.HealthReporter.RowHealth` (how bad),
`plugin.HealthReasoner.HealthReason` (why), the optional
`plugin.HealthCategorizer.HealthCategory` (which family), and the optional
`plugin.Detector.Detect(cl, obj) []plugin.Finding` for problems a single object's
own status cannot express — cross-object ones (a Service knows nothing about
whether pods back it) or multi-cause ones (one pod can dangle four references).
Above them, `collect` (collect.go) → `group` (group.go) → `dedupe` (dedupe.go) →
row-build (`newRow`, scan.go), resolving each kind's methods through
`plugin.ByGVR`. There is no sort stage and must not be one: `group` imposes a
deterministic (name, id) order so the pipeline is a pure function two scans can be
compared byte for byte, and DISPLAY order comes from `ui.ResourceList.SetObjects`,
which re-sorts every row set unconditionally through `sortObjects` (severity via
`SortValue`, then an unconditional `GetName()` tiebreak) and would discard any
order this package chose. Never re-implement a
kind's health, reason or category logic in the issues package — that is the entire
reason the interfaces exist, and it is why `HealthCategorizer` is an interface
rather than the `(kind, reason) → Category` map an early draft put in the issues
package. The alternative is the ~33k lines of detection plus
classification/grouping code radar needs for the equivalent feature (~20k of
detectors in `internal/k8s/detect*.go` plus a ~13k classify/group/dedupe layer in
`internal/issues/`).

**`Detector` APPENDS to `RowHealth`; it never replaces it.** `collect` synthesises
a finding from the health pair first when the object is non-Healthy and THEN
appends the plugin's `Detect` findings, so a crashlooping pod that also dangles a
reference produces **two** findings — which is precisely the input the dedupe
fixtures need. A plugin gaining `Detect` must therefore keep answering
`RowHealth`, and detectors must not re-emit health categories. Getting this
backwards (an earlier draft had a `Detector` plugin skip its health path) deletes
every crashloop/ImagePullBackOff/OOM row the moment pods gain `Detect`, i.e. ships
*fewer* rows than before the feature. On the health-synthesis path `Message` is
deliberately `""` — REASON already carries the whole signal there, and MESSAGE
exists for detector findings that must name a missing object. The scan gate is
"health pair **OR** `Detector`", not "health pair": `services` is a Detector-only
kind with no `RowHealth` at all (nothing in a Service's own object says whether
anything is behind it), and a plugin with neither is skipped.

The health pair MUST satisfy the biconditional
`RowHealth(obj) != Healthy` ⟺ `HealthReason(obj) != ""` (and, for a categorizer,
⟺ `HealthCategory(obj) != ""`), and every implementation holds it **by
construction** — `HealthReason` gates on `RowHealth` rather than re-deriving the
classification, whether by an early `return ""` for `Healthy` or by a
`switch p.RowHealth(obj)` with `default: return ""` (`nodes`); `HealthCategory`
either gates the same way or classifies `HealthReason`'s own output string (`pods`,
`persistentvolumeclaims`) — so a novel status string cannot desynchronize them. A
mismatch ships as either a blank REASON cell on an Error row or a genuinely broken
resource silently missing from the queue.

#### Scan cost

Reuse is not free, just cheap in the right currency: a scan makes **zero API
calls**, but it is real CPU, and the by-construction gating multiplies it. Every
cached object of every scanned kind runs its owning kind's `RowHealth`, and
`pods.RowHealth` deep-copies and reflection-decodes the pod status per call
(`extractPodPhase` → `NestedSlice` + `toPodStatus` + `computePodStatus`). Because
each method gates on the one below it rather than re-deriving, an UNHEALTHY pod
decodes its status **five** times per scan: `RowHealth` (1), then `HealthReason`
→ `RowHealth` (2 more), then `HealthCategory` → `HealthReason` → `RowHealth`
(2 more). A HEALTHY pod pays **two**, not one: `collect` builds the `Finding` with
`RowHealth` and `HealthReason` BOTH evaluated as struct fields and only then
consults `Valid()`, and `pods.HealthReason` opens by re-running `RowHealth` (it
returns `""` before its own `extractPodPhase`, which is the whole difference
between two and three). `MissingRefs` decodes the pod once more on top of that,
into a `corev1.Pod` — for every pod the scan VISITS, which is every
non-terminating one: the typed conversion precedes `MissingRefs`' own
`Succeeded`/`Failed` bail, so completed Job pods pay it and produce nothing. A
healthy pod therefore pays three decodes in all (two status, one typed) and an
unhealthy one six (five status, one typed). That is the real multiplier, and it is
accepted deliberately: the by-construction biconditional is worth more than the
cycles, since the alternative is four independent classifications that can
disagree. Do NOT "optimise" it by having `HealthReason` or `HealthCategory` stop
gating on the layer below.

**The bound is `O(Σ cached objects per scanned kind)` plus one bucket read per
(kind, namespace) a detector asks about — NOT one per object**, and holding that
second half is what `plugin.ScanCache` is for. Per-object classification is
linear by construction, but a Detector answering a whole-NAMESPACE question is
not: the services no-endpoints check needs the pod set, which cannot be narrowed
to the O(1) `Store.Get` the missing-reference detector uses, so run per cached
Service it re-`List`ed and re-partitioned the entire pods bucket — in
All-Namespaces mode, every pod in the cluster — plus two more full-bucket Lists
for the scale-to-zero check, on the Bubble Tea update goroutine, on every
`ResourceUpdatedMsg`. `collect` therefore decorates the `Cluster` it already
passes with a scan-scoped `plugin.ScanCache` (`plugin.WithScanCache`), and
detectors read through `plugin.CachedObjects`, which memoises one
`store.List(gvr, bucket)` per scan. The memo key is the resolved **bucket**, not
the namespace that was asked about, and that is the whole bound: in
All-Namespaces mode every namespace's question resolves to the same `(gvr, "")`
bucket, so a namespace-keyed memo re-materialises the whole bucket once per
distinct Service namespace and — with one Service per namespace, the common
layout — never hits at all. Per-namespace answers come from an index over the
cached slice, built lazily on first use. Coverage is re-resolved per call (two
`HasSynced` map reads) rather than memoised, since it is what picks the key.
`CachedObjects(cl, gvr, "")` means ALL namespaces, as `""` does in `Store.List`
and `scanEntry.bucket`, and returns the bucket VERBATIM — filtering it on
`GetNamespace() == ""` would empty it for every namespaced kind while still
reporting `covered == true`, the one answer the tri-state exists to forbid.
Widening
`Detector.Detect` with a cache parameter was considered and REJECTED — it would
put a pipeline-internal optimisation into the interface every plugin implements
— so the seam is the Cluster, and `CachedObjects` degrades to a plain live bucket
read for any caller whose Cluster carries no cache (a Detector called outside a
scan, or a test). Two consequences are deliberate: within one scan every reader
sees the same snapshot of a bucket even if an informer writes to it midway (the
more consistent answer, and the next tick re-scans with a fresh cache), and a
`ScanCache` must never outlive its scan — a retained one freezes the queue on the
first tick's data.

#### Coverage and sync

**`workload.RefExists` is a coverage TRI-STATE — `(verifiable, exists)` — and a
boolean would be unsafe.** `(true, true)` covered and present; `(true, false)`
covered and genuinely absent, the ONLY answer a caller may report as a dangling
reference; `(false, false)` the target kind is not observable from this cache, so
the question cannot be answered and the caller must stay silent. Collapsing this
onto a bool forces "I cannot see this kind" to be spelled exactly like "this
reference is broken", because an unobservable kind reads as an empty cache and an
empty cache satisfies no reference. That is not a rare edge: a user without
permission to list Secrets cluster-wide has a Secrets bucket that stays empty all
session, so EVERY Secret reference in EVERY workload is reported dangling — nine
correct rows buried under hundreds of fabricated ones, in the one view whose whole
value is that its rows are real. An empty name is likewise unverifiable rather
than missing: an unset reference is not a dangling one. `RefExists` deliberately
`Subscribe`s nothing — starting an informer from a read path makes the gate
meaningless on the first call, since the freshly created bucket is empty and
unsynced. Subscribing the reference targets is the scan's job.

**`k8s.Store.HasSynced`'s static-store rule: a pinned manifest store's bucket is
synced iff it is NON-EMPTY.** A static store runs no informer, so nothing ever
publishes sync for it, and `Subscribe` creates the empty bucket *before* the
nil-client guard — "subscribed" alone is evidence of nothing. Treating a static
store as blanket-synced would be worse than useless here: `manifest.Load`'s
`makePod` copies the whole pod template — `imagePullSecrets`, volumes,
`serviceAccountName` — so every ref the manifest does not itself define
(pull secrets and ServiceAccounts provisioned outside the chart, typically) would
be reported missing. Non-empty means a manifest that defines ConfigMaps and
references an undefined one still surfaces the authoring bug, while a manifest
with no Secrets at all stays silent.

**`Store.Get` and `Store.HasSynced` are deliberately ASYMMETRIC about the
all-namespaces bucket.** `Get(gvr, ns, name)` takes the OBJECT's namespace and
consults the `(gvr, ns)` bucket then the `(gvr, "")` bucket, keyed
`namespace/name` in both — forced, because in the `""` bucket a namespaced object
is keyed `ns/name` and the issues scan runs in All-Namespaces mode. `HasSynced` is
bucket-EXACT with no fallback, because sync is a property of a bucket while
existence is a property of an object. So the coverage gate is
`HasSynced(gvr, ns) || HasSynced(gvr, "")` and the lookup is a bare `Get` —
`RefExists` must not re-implement the namespace fallback, and must never use
`Store.List`: a per-reference `List` materialises the whole bucket, an
O(refs × bucket) allocation storm on every informer tick.

#### The owner walk and its memo

**`workload.FindTopOwner` (multi-hop, for the fold) and
`workload.FindParentByOwnerRef` (single-hop, for navigation) are separate on
purpose.** `FindParentByOwnerRef` must STAY single-hop: the Backspace/`nav-parent`
drill-up invariant above depends on it, and a Deployment is the wrong answer to
"what is this pod's parent?". `FindTopOwner` walks to the top (pod → replicaset →
deployment, pod → job → cronjob), resolving *intermediate* hops through discovery
plus the store — they need only the object — and requiring a registered plugin
only for the FINAL subject, which needs one for `_gvr`. It never returns
`(plugin, nil)` the way `FindParentByOwnerRef` deliberately does: a fold caller
hashes the subject, so a nil object is indistinguishable from no owner. Both
pickers go through the one `workload.ControllerRef` (the exported face of
`pickOwnerRef`), so `metadata.ownerReferences` is still read in exactly one place.
The walk `Subscribe`s each hop **per namespace** — not cluster-wide, which would
403 for a namespace-scoped user, and a permissions failure in this view fabricates
rows. That is a deliberate trade: the session's watch set grows by
(owner GVRs × namespaces containing a finding), measured at 12 `replicasets@<ns>`
plus 12 `deployments@<ns>` informers for 12 namespaces each holding one crashloop,
monotonically non-decreasing until `ctrl+r` or exit. `collect` memoises the walk on
the member's **direct controller ownerRef**, never on the member itself, and
`ownerKey` (collect.go) has exactly three branches:

1. **no controller ref** → `"self/" + memberKey(gvr, obj)`. An ownerless member is
   its own subject, so it must never share a slot with anything.
2. **ownerRef WITH a uid** → `"owner/<member-ns>/<uid>"`. Namespace-scoped even
   though a uid is globally unique, because an ownerReference resolves within the
   child's namespace.
3. **ownerRef WITHOUT a uid** → `"owner/<member-ns>/<apiVersion>/<Kind>/<Name>"`,
   a composite that siblings deliberately DO share.

Sharing in branches 2 and 3 is the entire point of the memo, not a hazard: every
replica of a workload carries the same ownerReference and the walk upward from it
is identical for all of them, so 50 pods of one ReplicaSet cost one walk rather
than 50 — and branch 3 is what extends that from one walk per uid-bearing owner to
one walk per owner, full stop. The thing that must never be shared is a member
with no owner, which is branch 1's job; separately, `memberKey`'s own uid→
gvr/ns/name fallback exists so that uid-less members (routine in fixtures and
hand-built objects) do not all collapse onto the empty string inside branch 1.

#### Subscription: what the scan watches

**Adding a kind to the `scanned` table does NOT subscribe it — `subscribeOnly`
does.** `collect` resolves the classifier first and `continue`s before
`Subscribe`, deliberately, so an unclassifiable kind buys no session-long watch.
ConfigMaps, Secrets and ServiceAccounts implement neither health interface nor
`Detector`, so listing them alone would leave them unwatched forever — and
`RefExists` reads an unwatched bucket as "cannot verify" and stays silent, so
every dangling-reference finding would silently disappear. `subscribeOnly` marks a
kind that is watched but never classified, and it MUST be honoured *before*
classifier resolution for exactly that reason. **PVCs need a second, subscribe-only
entry**, and the reason is the other pre-`Subscribe` skip: their scanned entry is
`allNamespacesOnly`, whose `continue` ALSO precedes `Subscribe`, so in a
namespaced pane the PVC bucket was watched at neither `@<ns>` nor `@""` and every
`claimName` was unverifiable — the whole `MissingPVC` family silently absent from
the pane a user starts in (`defaultNs` comes from the kubeconfig context).
`Subscribe` is idempotent, so in All-Namespaces mode the two entries collapse to
one watch, and unlike nodes this is a namespace-scoped watch. The four `scanEntry`
flags (`clusterScoped`, `allNamespacesOnly`, `subscribeOnly`, `stripPayload`) are
independent and must stay that way — PVCs are namespaced yet read from the `""`
bucket, and conflating the first two blanks their row namespace and breaks their
row name.

**A subscription that only answers "does it exist / does it have this key" must
be a STRIPPED one.** ConfigMaps and Secrets carry `stripPayload`, so `collect`
watches them through `k8s.Store.SubscribeStripped`, whose informer runs
`k8s.StripPayloads` over every object BEFORE the store caches it: `.data` /
`.binaryData` / `.stringData` keep their KEYS with blanked values, and
`metadata.managedFields` plus the
`kubectl.kubernetes.io/last-applied-configuration` annotation (a second copy of
the whole object) are dropped. Without it, `g I` in All-Namespaces mode caches
every `helm.sh/release.v1` Secret in the cluster — 100 KB to 1 MB per release
revision — and `unsubscribeGuarded` refuses teardown while a `ClusterPopulating`
pane is open, so only `ctrl+r` or exit reclaims it: potentially GB of RSS from
one keypress. The keys have to survive because `MissingRefs`'
`configMapKeyRef`/`secretKeyRef` checks read them (`containers.ConfigMapTextData`
/ `SecretTextData`); a name-only Secret would answer "no such key" for every env
reference in the cluster and fabricate a `MissingSecretKey` finding per
reference. **Objects from a stripped bucket are usable for existence and key
checks and nothing else.** The strip is opt-in PER SUBSCRIPTION, never a property
of the store or the kind: a Secrets pane calls plain `Subscribe`, which
SUPERSEDES a stripped subscription of the same bucket (one bucket, one informer —
`Store.subscribe` tears the stripped one down and re-lists whole), while
`SubscribeStripped` over an existing full subscription is a no-op rather than a
downgrade.

#### Dedupe: the two passes

**There are TWO dedupe passes and their ORDER is load-bearing.**
`parentRollupOverChild` runs first, then `structuralRootOverSymptom`, both keyed on
the subject and both over grouped rows (`dedupe`, dedupe.go). Pass 1 suppresses a
`parentRollupCategories` row (`workload_degraded`, …) when a `childCategories` row
on the same subject explains it — the exact screenshot bug: a crashlooping pod and
its DaemonSet at `0/1 ready` are one incident, so `2 rows → 1`. It is gated on
severity: a parent at Error with only a Warning child SURVIVES, because suppressing
it would silently downgrade the incident. Pass 2 collapses a `symptomCategories`
row (`container_waiting`, `init_container_failed`) into a
`structuralRootCategories` row on the same subject and PROMOTES the survivor to the
maximum severity it absorbed — every root on that subject, not just one, since
nothing in the data says which missing object the waiting container is stuck on and
it may well be all of them. The order matters because pass 1 READS child rows as
evidence and leaves them in place while pass 2 REMOVES them: run pass 2 first and
it destroys the evidence pass 1 needs whenever the surviving root is not itself a
child category. (With today's memberships the two happen to commute, which is a
property of the current sets and not of the passes; both facts are pinned by tests,
one of which temporarily removes `missing_config_ref` from `childCategories` to
reproduce the state every future root category starts in.) The two **non-folds** in
pass 2 are deliberate and must stay commented, because they read as omissions
otherwise: `image_pull_failed` is NOT folded under a missing imagePullSecret (a
missing pull secret surfaces as `CreateContainerConfigError`, not
`ImagePullBackOff`, so a pull failure alongside is usually independent), and
`pvc_pending` is NOT folded (it blocks scheduling, not container creation) — even
though `pvc_pending` IS a pass-1 child, which is not an inconsistency: an unbound
volume does explain why a workload has no running replicas, while a missing
ConfigMap does not explain an unbound volume. The two passes ask different
questions.

#### Refresh and teardown lifecycle

**`Refreshable.Refresh` must run BEFORE the rows are read.**
`plugin.Refreshable.Refresh(ns)` is the hook a plugin uses to make `Objects()`
current. There are **three** plugin implementors — `helmreleases/plugin.go`,
`helmreleases/helmmanifest.go` and `contexts/plugin.go` (`k8s/discovery.go` has a
`Refresh` of a different signature and is not a plugin) — and they do not all use
it the same way: the two helm ones re-fetch and refill the data `Objects()` then
returns, while `contexts.Refresh` is deliberately a no-op (`func (p *Plugin)
Refresh(string) {}`) because its `Objects()` reads the cluster manager live. The
`helmmanifest` one is the easy one to forget and the one that matters at the
documented site: a helm-manifest drill-down pane is exactly when `focused.Plugin()`
is that type. Because `plugin.Populate` *returns* the rows instead of being a
type-switch you can nest inside, the `Refreshable` probe cannot live within it: at
both Escape pop-nav sites (the two `plugin.Refreshable` asserts in
`commands.go`'s `clear-overlay` arm) `Refresh` is hoisted above the `Populate`
call, and inverting that ordering silently serves stale helm data.
In `subscribeAndPopulate` the probe survives for a different job — it gates the
async `fetchHelmReleasesCmd` dispatched after the cached rows are shown — so do not
"unify" the two shapes. All three `Refreshable` implementors are also
`SelfPopulating` (none is `ClusterPopulating`), so the set of plugins `Refresh`
runs for is unchanged by the `Populate` conversion.

**The `_ktui` subscription leak is accepted, not a bug.** `unsubscribeIfUnused`
(`internal/app/commands.go`) returns early for `_ktui` GVRs and only ever
considers each split's *own* plugin GVR, so every informer `issues.ObjectsFor`
starts persists for the session (until `ctrl+r` or exit) even after the pane
closes. That set is now the seven scanned kinds, plus the `subscribeOnly`
reference targets (ConfigMaps, Secrets, ServiceAccounts and PVCs — the last of
which is also a scanned kind), plus one informer per owner hop per namespace that
ever held a finding — the last of which is the only genuinely unbounded-looking part, bounded
in principle by (owner GVRs × cluster namespace count) and reclaimed only by
`ctrl+r` or exit. This is deliberate and matches the containers plugin's
configmap/secret subscriptions in `DescribeUncovered`; the informers are ones a
user browsing pods/deployments would start anyway. Do not "fix" it without
deciding the extra-subscription lifecycle question properly for both plugins.

The **opposite** direction — those informers being torn down *while* the queue is
still open — is NOT accepted, and `App.unsubscribeGuarded`
(`internal/app/commands.go`) guards against it by returning early whenever ANY open
split's plugin is `plugin.ClusterPopulating` (`App.anySplitClusterPopulating`).
That function is the SINGLE place either teardown path may call
`Store.Unsubscribe`: both `unsubscribeIfUnused` (per-operation teardown on the
focused pane's store) and `unsubscribeOnStoreIfUnused` (an explicit store/context —
the group-switch paths AND `closeFocusedSplit`, i.e. `ctrl+w`/`q` on the CLOSING
pane's own live store) run their own reachability scan and then delegate the actual
unsubscribe to it. Keep it that way — the guard lived in `unsubscribeIfUnused`
alone at first, which left the pane-close path free to drop a kind's cache bucket
out from under an open queue on a context other panes were still using. A
`ClusterPopulating` plugin subscribes GVRs that are not its own, so those
reachability tests (each split's own plugin GVR plus its nav-stack parents') cannot
know what such a pane needs; and
`Store.Unsubscribe` cancels the informer AND deletes the cache bucket, so tearing
one down silently empties an entire kind out of the queue while the pane keeps
rendering. Reading "healthy" while resources are broken is the one failure mode a
triage view must not have. Without the guard the repro is mundane: an `issues`
pane plus a `pods` pane, `g d` (or `ctrl+n`) on the pods pane, and pods@ns is
freed because no split claims it any more — and closing a `pods` split next to an
`issues` split frees it the same way. The guard is COARSE on purpose — while such a
pane is open, no GVR is unsubscribed at all, on any store — and that trade-off was
chosen deliberately over a `ScannedGVRs()`/`ExtraGVRs()` interface that would let
the reachability test consult a pane's extra subscriptions: it leaks in the same
direction as the accepted `_ktui` leak above and is bounded the same way (`ctrl+r`
or exit). It covers only the pane-driven teardown paths: `ctrl+r`
(`Store.UnsubscribeAll`) and a cluster dropped by `Manager.SyncRefs` still clear
these buckets, and the next scan re-subscribes them. Guarded both ways on both
paths by `TestUnsubscribeIfUnusedSkipsTeardownWhileClusterPopulatingPaneOpen` /
`TestUnsubscribeIfUnusedTearsDownWithoutClusterPopulatingPane` and
`TestCloseSplitKeepsScannedGVRWhileClusterPopulatingPaneOpen` /
`TestCloseSplitTearsDownWithoutClusterPopulatingPane`
(`internal/app/commands_test.go`), the second of each pair being the regression
guard for every ordinary plugin.

#### Deliberate divergences and the describe path

**The terminating-pod divergence is the one deliberate departure from verbatim
`RowHealth` reuse.** Pods carrying a `deletionTimestamp` are excluded from the
queue even though `plugin.IsFailedPhase("Terminating")` is true and the pods
plugin's `RowHealth` therefore reports `Error` (their red tint in the pods view is
untouched). Without the exclusion every rolling update and scale-down floods the
queue, making it loudest exactly when you are deploying and nothing is actually
wrong. Only pods are checked, because only the pods plugin consults
`deletionTimestamp` at all.

**`plugin.EventSubject` redirects the event lookup for proxy rows.** Events are
not part of any plugin's `Describe` output — the app appends them itself in the
`msgs.DetailDescribe` arm (`internal/app/app.go`), resolving a Kind via
`discovery.KindForGVR` from the *pane* plugin's GVR and matching
`involvedObject.name` against the selected row's own name. Both are wrong for a
row that proxies another object: `_ktui/v1/issues` resolves to no Kind, and the
composite `<lowercased-kind>.<ns>.<name>.<category>[.<fp8>]` row name is no
event's `involvedObject.name`, so
the whole events block was skipped. `EventSubject(obj) (gvr, name, ok)` lets such
a plugin point the lookup at its real subject — for a grouped row that is the
owner-collapsed SUBJECT's GVR and bare name, so `d` on a folded row shows the
Deployment's events, not one representative pod's; the namespace needs no redirect
because the scan stamps the subject's namespace onto the row. The probe is
resolved OUTSIDE the `describeCmd` closure (beside `gvr := p.GVR()`), because that
closure runs on another goroutine and may only read captured values — keep it
there. Fetching the events inside `issues.Describe` is not an option: events need
a store and `Describe(ctx, obj)` has no `Cluster`. Plugins that do not implement
the interface are entirely unaffected.

Note the queue's env-resolution gap is a *different* thing, not this one: the issues
plugin simply does not implement `plugin.Uncoverable`, so a row's env values render
unresolved. That is a choice, not a signature problem —
`DescribeUncovered(ctx, cl, obj)` DOES receive a `Cluster`, so the queue could
forward to the source plugin's `DescribeUncovered` with the same `cl`, exactly as
`describeSource` forwards `Describe`.

#### Scope

**Scope: only Phases A and B of the parity work have shipped.** Phase C (~15 more
self-contained detections — each pure `RowHealth`/`HealthReason`/`HealthCategory`
with zero architecture change, adding its own `plugin.Category` constants) and
Phase D (event-derived detections, needing an events informer plus a
recent-event-for-object helper) are **deferred**; Phase E (history-derived, needing
a persisted informer-diff store) is **abandoned**. See
`docs/plans/2026-08-18-issues-parity-design.md` for the full taxonomy and the
per-tier reasoning. Three Phase-C-shaped placeholders exist today and are marked in
`dedupe.go`: `rollout_stalled` and `job_failed` in `parentRollupCategories`, and
`high_restart` in `childCategories`, are spelled as `plugin.Category(...)`
literals rather than as constants, because a declared-but-unemitted constant reads
as a detection that exists and does not fire — swap them for real constants in the
change that ships their detectors. Their membership in the dedupe sets is stated
now anyway, and pinned by `TestDedupeSetMembership`: a detector landing without
its rollup suppression already in place would duplicate every child symptom
underneath it, and that failure is invisible in review.

### Edit-retry-loop invariant

`editor.Loop` (`internal/editor/loop.go`) is the single source of truth for the
`$EDITOR` retry loop: temp-file lifecycle, editor invocation, `StripComments`,
cancel-on-empty / cancel-on-unchanged (hash of the last-presented content), and
error-comment retry rewrites. The cancel hash advances to hash(retry) on every
error round, so saving a retry buffer unchanged always exits. `k8s.EditCmd`
(`internal/k8s/edit.go`) and `helm.EditValuesCmd` (`internal/helm/editvalues.go`)
are the `tea.Cmd` constructors; each builds an `editCommand`/`editValuesCommand`
whose unexported `apply(cleaned string) (retry string, err error)` method is
wired in as the loop's per-resource hook (`editor.Loop{Apply: e.apply}`) inside
its `Run()` — never hand-roll another editor loop. Loops run on the `tea.Exec` path where the Bubble Tea event loop is
suspended and input is dead, so every API call inside an `Apply` (and the
pre-loop `GetValues`) MUST be bounded by `editor.ApplyTimeout` (10s). k8s bounds
each call with per-call `context.WithTimeout`. Helm has no context-aware
get-values/upgrade action, so it bounds at the transport level: both `GetValues`
and `Upgrade` build their `action.Configuration` from a request-timeout *copy* of
the rest config (`timeoutConfig`, reached for the upgrade via
`upgradeRestConfig()`), so `cfg.Init` discovery, the pre-upgrade `action.Get`, the
storage-driver reads/writes, and the upgrade round-trips are all capped at 10s;
the OCI chart resolver adds its own bound via `ociHTTPClient()`
(`http.Client{Timeout: editor.ApplyTimeout}` on the registry client). `Upgrade`
additionally passes `ctx` to `RunWithContext` and uses `newUpgradeAction`'s
`kube.HookOnlyStrategy` (no readiness wait). `Rollback`/`Uninstall` deliberately
keep `StatusWatcherStrategy` and must NOT get the request-level timeout — a
request timeout would kill their status watches. CAVEAT (abandon-not-cancel):
helm v4's `RunWithContext` only races `ctx.Done()` against an upgrade goroutine
that itself takes no context, so on a timeout the caller gets an error but the
real upgrade keeps running detached (its result dropped); a user who re-saves
while the first upgrade is still landing can thus race two concurrent upgrades of
the same release. The per-HTTP-call transport timeout narrows this window but does
not close it, and there is no re-entrancy guard — unlike the k8s path, which
self-heals via a 409 refetch. Error semantics: parse/API/timeout errors preserve
the user's buffer under the error comment; the k8s 409 branch deliberately
presents the re-fetched server version instead (a stale resourceVersion can never
win).

Because `tea.Exec` suspends the event loop, nothing reachable from the exec
goroutine may call `Program.Send` synchronously — `Send` blocks on an unbuffered
channel until the loop resumes, so a synchronous send from inside an `Apply`
self-deadlocks the whole app. The one such path is the client-go warning
handler: Warning response headers are delivered on the goroutine that made the
API request, so `warningHandler.HandleWarningHeader` (`internal/k8s/client.go`)
MUST dispatch its send asynchronously (`go send(...)`). This was the real
"hangs on incorrect edit" bug: with fieldValidation=Warn (the server default),
an edit with an unknown field returns 200 *plus a Warning header*, and the
inline send deadlocked the apply at "applying..." — no request timeout can help
because the block happens after the HTTP round-trip, inside response
processing. Guarded by `TestWarningHandlerNeverBlocks`.
