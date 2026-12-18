# SelfSubjectBindings API (read-only list)

`selfsubjectbindings.gcp.managed.openshift.io/v1` is a public, read-only,
self-scoped view of the calling user's RoleBindings. It exists for client
fleet discovery: `osd projects list`, `osd can-i`, and similar tooling can
learn everything the caller is authorized to do — including region limits —
in one call.

## Semantics

- **Self-scoped.** Every entry carries `metadata.name` = the RoleBinding's
  name and `metadata.namespace` = the namespace whose access it grants. The
  serving gecko can reproduce the full RBAC picture for the caller: Roles
  and RoleBindings are replicated to every region (`--replicate`; see
  `helm/charts/gecko-replication/values.yaml`).
- **Spec/status split.** `spec` mirrors the bound RoleBinding as stored:
  `{roleRef: {kind, name, apiGroup}, conditions: [...]}`. `status` carries
  what the server worked out: `{permissions: [...]}`, the referenced
  role's complete permission set resolved server-side, so callers do not
  need `role.get` or `platformrole.get` to understand their own access.
  Conditions are the binding's structured requirements copied verbatim.
- **Every entry is a live grant.** Only effective bindings are served: a
  binding whose policy failed to install (missing role, unsupported
  roleRef, empty role, unknown permission, invalid conditions) grants
  nothing and does not appear. Broken grants are not lost — the server
  logs every skipped binding at policy reload, and operators can inspect
  the RoleBinding itself on the private API.
- **Snapshot-backed.** Entries come from the authorization snapshot the
  server also enforces: one reload reads all Roles, PlatformRoles and
  RoleBindings and installs, together and atomically, the Cedar policy
  set, the per-subject index this list serves, and the entity parents
  authorization builds principals from. The list, object authorization,
  and collection admission all evaluate the same generation, so they can
  never disagree. `metadata.resourceVersion` on the list is the snapshot
  generation; it changes when a reload installs new state. Watchers on
  the RBAC stores trigger a reload on every change, so the list tracks
  the enforced policy with watcher latency, not per-write.
- **A snapshot, not a verdict.** Entries say what this replica's
  snapshot contains, not that any future request will be allowed:
  regional replicas reload independently and can briefly serve
  different generations while RBAC changes propagate, and deployments
  can disable Cedar enforcement by feature flag — the list is served
  either way. Treat `can-i` results as advisory; the server decides at
  request time.
- **Verbs.** `list` only. There is no `get` (there is no meaningful
  single-entry fetch) and no writes; other verbs return 403, as do
  named and namespaced paths. Label, field, and shard selectors are
  rejected with 400: an unfiltered response must never be returned for
  a filtered request. `?watch=true` is not implemented for this
  resource and returns 501. These contract answers hold whether or not
  Cedar authorization is enabled for the public API.
- **Authentication.** Not an exemption: a valid identity token is required
  (401 otherwise). Authenticated callers with no bindings get an empty
  `items: []`, never an error. With auth disabled the derived store fails
  closed: empty list.

## What the entries mean

- One entry per effective binding with `spec.subject` equal to the caller.
  Entries are ordered by (namespace, name); pagination uses standard
  `limit`/`continue`. Continue tokens are position-based, so they keep
  working across snapshot generations and API server replicas (each
  replica numbers generations independently).
- `spec.conditions` carry the region/name limits verbatim, e.g.
  `{key: region, operator: In, values: [us-east1]}`. An omitted
  `conditions` field means the binding has no restriction. At
  authorization time the server evaluates conditions against the
  **target object**: `name` requirements match the object's
  `metadata.name`; `region` requirements match the object's region — a
  Cluster's `spec.platform.gcp.region`, or a NodePool's zone-derived
  region — not the serving API server's region. Resources without a
  region attribute (roles, rolebindings) have no `resourceRegion` in the
  Cedar context, so a region requirement on them fails closed.
- `status.permissions` use the same permission strings as PlatformRole/Role
  (e.g. `cluster.get`), i.e. the same strings Cedar authorization keys
  on. An entry grants its permissions when its conditions (if any)
  evaluate to true at authorization time.

## What this resource is not

- **Not an enforcement mechanism.** Nothing here authorizes anything.
  Admission still runs through the per-object Cedar checks on the
  clusters/nodepools/... resources; this resource only reports grants.
- **Not `SelfSubjectAccessReview`.** It answers "what do I hold", not
  "may I do X right now". For `can-i`, clients evaluate the returned
  permissions and conditions themselves (see below), or a future
  server-side review resource can provide an exact Cedar-evaluated
  answer. Enforcement never trusts the client evaluation.
- **Not `SelfSubjectRulesReview` merged rules.** Entries are kept per
  binding on purpose: merging `verbs × resources` would discard which
  binding (and which conditions) produced each permission. A
  per-namespace merged view is trivial client-side grouping if needed.
- **Not raw RoleBindings.** Operator internals (annotations, labels,
  creationTimestamp) are deliberately not copied; only the flattened
  fields above are served. Broken bindings are likewise not served at
  all — see "Every entry is a live grant".
- **No writes, no watch, no `get`, no namespaced variant.** A namespaced
  view (`/namespaces/{ns}/selfsubjectbindings`) can be added later as a
  filtering refinement without changing this contract.

## Client-side evaluation (can-i)

Clients that implement `can-i` should mirror the server exactly:

1. Candidate bindings: entries whose `metadata.namespace` equals the
   target namespace.
2. Grant test: `status.permissions` contains the required permission.
3. Conditions: all requirements must hold. Both `In` and `NotIn` require
   the attribute to be present: a requirement on an absent attribute
   never passes (e.g. a `name` requirement against a `cluster.create`
   carrying only `generateName`; the server's compiled policy enforces
   the same via `context has <attribute>`). `name` requirements match
   the target object's metadata.name; `region` requirements match the
   **target object's** region (see "What the entries mean"). Values match
   whole-string, case-sensitive; `*` inside a value matches any run of
   characters; `In` needs at least one match, `NotIn` forbids all
   matches. Requirements are ANDed, including repeated keys.
4. Invalid conditions (server would fail closed): deny.

The server remains the enforcement point; the client check is a UX
convenience and must not be treated as authoritative.

## Cost reasoning

List cost is a map lookup in the authorization snapshot plus entry
conversion: proportional to the requested page (the caller's whole
entry set only when no `limit` is given), with zero store access
(benchmark in `pkg/selfsubjectbindings/bench_test.go`). At fleet
scale (5,000 projects, 55,000 bindings), a typical caller (~100
bindings) lists in ~90µs; a heavy caller (5,000 bindings) in ~5ms.

Authorization paths also read no stores per request: object authorization
builds entity parents from the same snapshot, and collection admission
scans only the caller's snapshot entries. The per-user `spec.subject`
Spanner scan is gone from every path; stores are read only during reload.

The cost moves to the reload: one full rebuild per RBAC watch event,
already true for the Cedar policy set before this resource existed. At
55,000 bindings a rebuild takes ~650ms and allocates ~730MB of garbage on
the benchmark machine; the per-subject index adds only its O(n) map
inserts on top. Retained memory is one small struct per binding with
permission slices shared with the loaded roles (~tens of MB at this
scale). If watch-event churn ever makes reload storms a concern, debouncing
watcher reloads is the fix — a separate change to the reload loop, not to
this resource.

## Failure modes

- Unauthenticated → 401.
- Authenticated, no bindings (or none effective) → `items: []`.
- A failed reload keeps the last good snapshot; the list, object
  authorization, and collection admission keep serving it, consistently.
- Private API serving path (no caller identity) or auth disabled →
  `items: []`, fail closed.

## Non-goals (explicit)

- No server-side `can-i`/`SelfSubjectAccessReview`-style exact decision;
  a follow-up can add it.
- No merged `rules` view (`SelfSubjectRulesReview`-style); grouping is a
  client concern.
- No cross-principal listing (admin tooling should use the private API).
- No writes, watch, export, or apply.
- No condition evaluation or region normalization by the server.
- `osd projects list` client work: follow-up in the gcp-hcp-ctl repo; the
  endpoint contract above is what it will consume.
- No change to RoleBinding conditions or Cedar policy generation.
- No orlop changes; the memory-store field-filter fix ships separately.
