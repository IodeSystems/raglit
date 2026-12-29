# F40 spec-claim reconciliation — Piece 1 research

Research only. This document changes no claim state: no `plan.tasks`,
`plan.restate`, or `verdict.render` call was made, and no F40 code was
changed. It pins the state Piece 2 must act on.

## Headline: the brief's premise is stale

The brief said `plan.tasks` refuses a fresh claim because settled
scaffolding nodes mark the five specs delivered. On current aw4 main that
refusal does **not** fire, because `DAG.SettledClaimants` now also requires
`OnBase`, and none of the settled nodes over these specs ever landed:

- `internal/plan/dag.go:1951-1978` on aw4 `main@843a5a738278d30db0f2a653351fef606980e1bc`
  (verified twice, independently):

  ```go
  if !n.Status.Settled() || n.ReplacedBy != "" || !n.OnBase {
      continue
  }
  ```

- `OnBase` is set only by `plan.landed` (with `landedOnBase`) or
  `plan.branch_archived` — `internal/plan/dag.go:1696-1703`.
- For all eight settled nodes below, a log query for kinds
  `plan.landed` and `plan.branch_archived` returned no rows. So
  `SettledClaimants` is empty for all five specs, and the live-claimant
  check is also empty (`feature_read`: every spec `retired: no`,
  `claimants: none — no live node claims this spec`).

**Executable path (one): call `plan.tasks` directly under
`p_1m7m727shazymvwthenxt8`, with tasks naming the five specs in
`satisfies`.** No clearance, no reopening, no restate, no verdict.render.
See "Executable path for Piece 2" below. The scaffolding/closed nodes stay
exactly as they are.

The earlier graph claims that `SettledClaimants` never reads `OnBase`
(aw4 `main@4981aed1`, `main@63fe6a72`) are **stale**: the gate has since
landed, pinned by `TestSettledClaimantsSkipsASettledNodeWhoseWorkNeverReachedBase`
in `internal/plan/dag_test.go:451` (aw4 `main@843a5a7…`).

## The five specs are genuinely undelivered (measured in this checkout)

- `config.go:310-337` — `AuthConfig` has `Issuer`, `Audience`, `Admin`,
  `ClientID`, `RedirectURL`, `TokenCommand`. No allowlist field, no role
  field.
- `cmd/raglit/authsession.go:39-52` — `sessionStore` is a
  `map[string]session` in memory only; the file's header says
  "Sessions live in memory: a daemon restart logs everyone out".
  No session file is read or written.
- `cmd/raglit/authweb.go`, `callback` — after ID-token verification the
  handler calls `l.store.start(w, idt.Issuer+"#"+idt.Subject)` with no
  allowlist or role check.

## Settled nodes over the five specs: eight, not four

The brief named four. The log shows eight. Satisfies lists are from
`plan.created` / `plan.amended` events; final state is from the last
`plan.transitioned` event for each node. Every timestamp below belongs to
that node's `plan.transitioned` event, not to a neighbouring event kind.
`reason` is `(absent)` where the `plan.transitioned` payload has no
`reason` key at all.

| Spec | Node | Final `plan.transitioned` |
|---|---|---|
| `sp_1m7fptf476vjfv8yq6npxg`, `sp_1m7fptf47cwn6a9pq429ex` | `st_1m7frvqms3p5yy803s9jra` (parent `p_1m2ec4gfc77w8y8ngfxg3y`) | seq 3026908, `2026-11-15 09:36:51.140309 -0800 PST`: `from=feasible`, `to=invalidated`, `verdict=invalidated`, `reason=(absent)`, `by=s_1m7g3gefse3207kw9daz4h` |
| `sp_1m7fptf476vjfv8yq6npxg`, `sp_1m7fptf47cwn6a9pq429ex` | `st_1m7g762vtbcg4w7cwn6mmc` (parent `p_1m2hfxrzk08edep8zq9hzc`) | seq 3030682, `2026-11-15 10:47:14.575186 -0800 PST`: `from=draft`, `to=closed`, `verdict=not_needed`, `reason=scaffolding`, `by=s_1m7g7twq8cajncbsmqjdd2` |
| `sp_1m7fptf478ks3je0gvj45p` | `st_1m7frvqs7es860hk8npqtg` (parent `p_1m2ec4gfc77w8y8ngfxg3y`) — **omitted by the brief** | seq 3027138, `2026-11-15 09:39:33.973761 -0800 PST`: `from=draft`, `to=closed`, `verdict=not_needed`, `reason=superseded`, `by=s_1m7g3gefse3207kw9daz4h` |
| `sp_1m7fptf478ks3je0gvj45p`, `sp_1m7fptf470rd51bmk9hd0m` | `st_1m7g7630waakep2d56f8cw` (parent `p_1m2hfxrzk08edep8zq9hzc`) | seq 3030690, `2026-11-15 10:47:16.138844 -0800 PST`: `from=draft`, `to=closed`, `verdict=not_needed`, `reason=scaffolding`, `by=s_1m7g7twq8cajncbsmqjdd2` |
| `sp_1m7fptf475kzye94321dpm` | `st_1m7frvqxp06f2d5xq3wr7a` (parent `p_1m2ec4gfc77w8y8ngfxg3y`) — **omitted by the brief** | seq 3027143, `2026-11-15 09:39:35.591437 -0800 PST`: `from=draft`, `to=closed`, `verdict=not_needed`, `reason=superseded`, `by=s_1m7g3gefse3207kw9daz4h` |
| `sp_1m7fptf475kzye94321dpm` | `st_1m7g762q54m4avzfz4h87m` (parent `p_1m2hfxrzk08edep8zq9hzc`) — **omitted by the brief** | seq 3030751, `2026-11-15 10:47:45.630069 -0800 PST`: `from=feasible`, `to=invalidated`, `verdict=invalidated`, `reason=(absent)`, `by=s_1m7g7twq8cajncbsmqjdd2` |
| `sp_1m7fptf475kzye94321dpm` | `st_1m7g7637dfm21f7v4q35h9` (parent `p_1m2hfxrzk08edep8zq9hzc`) | seq 3030695, `2026-11-15 10:47:17.82986 -0800 PST`: `from=draft`, `to=closed`, `verdict=not_needed`, `reason=scaffolding`, `by=s_1m7g7twq8cajncbsmqjdd2` |
| `sp_1m7fptf470rd51bmk9hd0m` | `st_1m7frvr241g6ay5nn298df` (parent `p_1m2ec4gfc77w8y8ngfxg3y`) — **omitted by the brief** | seq 3027151, `2026-11-15 09:39:37.286491 -0800 PST`: `from=draft`, `to=closed`, `verdict=not_needed`, `reason=superseded`, `by=s_1m7g3gefse3207kw9daz4h` |

Parent plans, final `plan.transitioned` events:

- `p_1m2ec4gfc77w8y8ngfxg3y`: seq 3027220, `2026-11-15 09:40:15.374242 -0800 PST`:
  `from=feasible`, `to=invalidated`, `verdict=invalidated`, `reason=(absent)`,
  `by=s_1m7g3gefse3207kw9daz4h`.
- `p_1m2hfxrzk08edep8zq9hzc`: seq 3030779, `2026-11-15 10:48:08.977996 -0800 PST`:
  `from=feasible`, `to=invalidated`, `verdict=invalidated`, `reason=(absent)`,
  `by=s_1m7g7twq8cajncbsmqjdd2`.

Target plan `p_1m7m727shazymvwthenxt8`: `plan.created` seq 3158016,
`2026-11-16 23:38:10.097117 -0800 PST`, payload `issue=i_1m6p06733evk384zg7sc02`,
`projects=["raglit"]`, `kind=implementation_plan`, with **no `by` field**;
followed by `plan.grounded` and `plan.written`. It has zero
`plan.transitioned` events and no `plan.created` names it as `parent`
(there are `dispatch.held` events for it, a different aggregate).
So no live or settled child of it claims any of the five specs.

## The two refusals, verbatim

Quoted from aw4 source on `main@843a5a738278d30db0f2a653351fef606980e1bc`,
not from a live attempt — this session holds no `plan.*` tool. The
`plan.tasks` text is therefore what *would* be returned if
`SettledClaimants` were non-empty; on current main it is not.

`plan.tasks` settled-claimant refusal,
`internal/tool/plantasks.go:523-528` (guard at `:518`):

```go
add("task %d (%q) was refused: spec %s is already satisfied by a settled node:\n%s\n"+
    "The spec is already delivered; cutting a new subtask for it would close as duplicate.\n"+
    "If the fix makes the code live up to a SETTLED spec without changing what it "+
    "promises, name that spec in hardens. Otherwise, if the settled node's "+
    "delivery was wrong, reopen it or file a new issue.",
    i+1, t.Title, t.Satisfies[0], strings.Join(lines, "\n"))
```

`plan.restate` with dispositions,
`internal/command/restate.go:969-970`:

```go
refusals = append(refusals, fmt.Sprintf(
    "the disposition for %s names a spec no live node stops satisfying under this shape", d.Spec))
```

The restate condition: a disposition survives only if its spec is in
`affected` (or the spec's `tree.SpecOwner` row is `Retired`), and
`affected` is built from `dag.Children(node)` **skipping
`k.Status.Settled()`** (`restate.go:914-931`). No live node holds any of
the five specs, so naming any of them in dispositions is refused — and
restate cannot reach the settled nodes at all. Restate is not a path.

## Why the other candidate mechanisms are not paths

- **`verdict.render`** (`internal/tool/planning.go:613-640`) only builds a
  `command.Transition` and calls `Cmds.Transition`. It writes no
  `Satisfies`, `ReplacedBy`, or `OnBase`. It cannot clear a claim.
- **Reopening an `invalidated` node**: the transitions table has 48 rows,
  10 with `to_status='invalidated'` and **0 with
  `from_status='invalidated'`**. There is no outgoing transition from
  `invalidated`, so the two invalidated nodes above (and their parent
  plans) cannot be reopened.
- **Reopening a `closed` node** is likewise unnecessary: the path below
  does not need it, and Piece 2 must not attempt it.

## Executable path for Piece 2

1. Call `plan.tasks` under `p_1m7m727shazymvwthenxt8` with tasks naming
   the five spec ids in `satisfies`.
2. Preconditions: the calling session must pass `planAnswersSession`
   (`internal/tool/plantasks.go:100-134`) — the plan's creator, a session
   answering its primary ask issue `i_1m6p06733evk384zg7sc02` (or the
   delta that issue triages to), or the qualifying project-subject
   tech-lead lift. The actor is specified by role/ask, not session id:
   `plan.created` for the target plan carries no `by` field, so no live
   holder could be identified from the log. Normal task validation still
   applies (dev tasks need files, satisfies, tests).
3. No clearance step first: `SettledClaimants` is already empty (no
   `OnBase` claimant) and there is no live claimant, so the delivered-mark
   refusal does not fire. Do not run `verdict.render`, `plan.restate`, or
   any reopening. Leave all eight settled nodes untouched.
4. Proof of the target state: the `plan.tasks` call creates the live
   subtask(s) claiming the five specs. A refusal on a *different* ground
   (validation, session, sizing) is not the delivered-mark ground and
   should be reported as such, not treated as a claim-state block.

If the `OnBase` gate in `SettledClaimants` were reverted, this path would
close and no executable path would exist: `invalidated` is terminal,
restate cannot reach settled nodes, and `verdict.render` cannot write
`Satisfies`/`ReplacedBy`/`OnBase` — a machinery fix (a settled-node
supersede/reopen that sets `ReplacedBy` or clears the claim) would be
required. That fix is out of scope here; on current main it is not needed.

## Provenance

- Event-log state (eight nodes, parent plans, target plan, absence of
  `plan.landed`/`plan.branch_archived`): research sessions
  `s_1mb0p6mv8c7w7f9h9r79yc` (first pass) and `s_1mb0peg5p4jah41wb7gqew`
  (independent re-check of all eight nodes, kind counts, final
  `plan.transitioned` payloads, satisfies lists).
- `SettledClaimants`/`OnBase` code and test: research sessions
  `s_1mb0p6mv8c7w7f9h9r79yc` and `s_1mb0pd3r7cpfdxttd1sn00`
  (independent re-read at `main@843a5a738278d30db0f2a653351fef606980e1bc`).
- Refusal texts, restate condition, `verdict.render`, transitions table:
  research session `s_1mb0ph6m3cknjdxz7zn933` (aw4
  `main@843a5a738278d30db0f2a653351fef606980e1bc`).
- Code undelivered: read directly in this checkout
  (`config.go:310-337`, `cmd/raglit/authsession.go`, `cmd/raglit/authweb.go`);
  live-claimant state from `feature_read` for all five spec ids.
