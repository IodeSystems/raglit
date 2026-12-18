# Blocked-node decisions resolved inside the discovering sprint (2026-12-08)

Status: decided. The rule lives in CLAUDE.md ("Sprint mechanics:
blocked-node decisions"); the aw4-side sprint-end generalization is filed as
aw4 issue i_1m9avcm968hfh9qqcrwvs8 and is NOT built here.

## The failure this answers

Sprint 424 (sprint_raglit_424, Ended) measured by sprint.read_kpis in the
research session that drafted this note (2026-12-08): wall 59.9 min; span
ledger active 10.3 min (share 0.172), pending_owner 30.7 min (share 0.513),
dispatch_wait 18.6 min (0.311), model_queue 0.2 min. End reason: "landing
never executed: p_1m9adn7ve3fp033ch5ttmj (1 subtasks)". The wait did not
shrink from sprints 421-423 — each showed dispatch_wait share 1 (65.2, 65.2,
65.1 min) and activeShare 0; in 424 it moved address to owner decisions.

The sprint's only execution task, st_1m9adpdp4dmecewrzeq0xv (work: creating
~17 regrounded dev subtasks under p_1m7gey9ax4v4qw661w4e7e), went
in_review→blocked on a plan.transitioned event at 2026-12-08 01:50:22 PST
(verdict blocked, role tech_lead). Its note (verbatim, elided):
"Everything executable around the node is done and recorded: the reground
spec (room seq 4388656, corrected 4388676), the sweep's 12 verdicts, and the
F53 spec-status check this session settled on base evidence (zero
feature.attested rows for sp_1m7tf265d*; dropGone called only at
store.go:1200 — … the F53 remainder is real, its three specs may be
carried). Filed blocking issue i_1m9agz20wadfw89nkzc1k3 naming the gap; the
node unblocks when a creation path exists." The node was carried on with the
question unresolved and the sprint ended.

## The question, and its answer

The open question was which guard refuses plan.decompose for that parent.
The sibling research route (raglit issue i_1m9assqay95sjz2h5c29t1,
"Verify a primitive is reachable before a plan depends on it") answered it:
issue.researched at 2026-12-08 05:15:58 PST, session
s_1m9awg9xxe9vawzwwwynnt, read at main@63fe6a72d — "WHICH GUARD REFUSED —
answer to the open question: it is the leaf-containment withdrawal at
dispatch time, internal/agent/run.go:883-887 …: if the node a session is
dispatched at is a subtask, plan.decompose, plan.write, plan.tasks and
plan.restate are stripped from the role's capabilities before the session
starts ("A subtask is the LEAF of containment"). The tool is never offered,
so there is no call-time refusal […]" — guarded by
internal/agent/start_test.go:167
TestPlanCreationIsNotOfferedWhereNothingCanSitUnderTheNode.

Related: p_1m7gey9ax4v4qw661w4e7e is NOT status-blocked. Its only
plan.transitioned is draft→feasible at 2026-11-15 12:44:16 PST, so the 424
refusal was not a proposed-plan guard.

## Why the rule is prompt-layer, in CLAUDE.md

aw4's prompt builder reads the project's conventions file fresh on every
session prompt (internal/agent/conventions.go: search order AGENTS.md,
agents.md, CLAUDE.md; conventionsCap = 8 << 10; "Read on every build, so a
rule edited between turns takes effect on the next one without a restart").
Raglit's is CLAUDE.md at the repo root, ~1.3KB before this change. A
standing rule there binds exactly the actors the failure names — the sprint
tech_lead and PM — with no aw4 code change. No raglit feature row covers
sprint mechanics; this is knowledge, judged on provenance.

## Why the aw4-side generalization is not built here

Sprint-end machinery only nudges for RFX-blocked work: rfxBlockNudge
(internal/command/sprintidle.go:1119 comment, :1127 func; called at
internal/command/sprint.go:3144 — aw4 code anchors as of main@9e0b490)
says whether the sprint's only remaining
work is blocked on open RFXs; the world's AllOpenRFXs/RFXOpened/MustAgreeRFX
are fed from open RFXs only (internal/command/sprint.go:818-838). The 424
blocked node's question was never an RFX, so no sprint-end check saw it. The
alternative home, ReturnToAsk (internal/command/returntoask.go:14-39),
returns a blocked item to its ask naming the blocker but does not require
the question to be answered before the sprint closes. Both are
machine-definition changes: filed as aw4 issue i_1m9avcm968hfh9qqcrwvs8
("Sprint end should route a node blocked on a decidable non-RFX question to
the sprint's tech_lead/PM before ending, instead of carrying it to backlog
with the question unresolved"; issue.ingested 2026-12-08 04:52:22 PST,
issue.triaged 05:04:00 PST), which must name its own migration of live
instances. Nothing in this change touches a machine definition.

## The declined test pin: why the rule is not pinned in noleak_test.go

Reviewer follow-up pr_1ma5k2hj96bn9caaqas4cr#1 (proposed on
st_1m9avav9tfzc4m69ey3fqt at 2026-12-18T22:06:32Z) asked whether this rule
should be pinned by a test in noleak_test.go the way
TestGuidanceNamesTheCheckForTheTouchedSurface pins "Verifying a change".
Tech-lead decision: no pin. The reason, recorded so the question is not
re-raised.

The existing pin is not prose-preservation.
TestGuidanceNamesTheCheckForTheTouchedSurface (noleak_test.go:338) has three
halves: (1) substring matching on the rule's substance ("npm run
typecheck", "web/", "npm ci", "fresh checkout"); (2) a negative half — any
line pairing web/ with the Go suite must deny it — written for the real gap
its comment names: "a one-line TSX comment change under web/ had no named
check, so the session ran the Go suite instead — 294 tests, 198s of tool
time, proving nothing about the surface it touched"; (3) a coupling — the
`npm run` script CLAUDE.md names must be one web/package.json declares, so
renaming the script on either side breaks the test instead of leaving the
guidance pointing at a command that no longer runs. Halves 2 and 3 are why
the test earns its keep: it pins a claim about a real check that runs, and a
relationship between two artifacts in this repo.

The sprint rule names nothing of the sort — no command, no path, no declared
script, no external contract — nothing in this repository whose disappearance
would make the rule point at nothing. A pin for it could therefore only be
half 1: substring matching on prose. That is a trade, not a free catch. The
positive half would catch the deletion the follow-up named: the rule text
going away with the build green is exactly what a `strings.Contains` on the
section's phrases detects — the same mechanism the existing test's own
comment names, "if the rule text goes, the build goes" (noleak_test.go:337),
and its positive half fails with "CLAUDE.md no longer names %q" when a
phrase disappears. The price is that it fails on every rewording of a rule
written for humans, which is ordinary maintenance, while catching nothing
about whether the rule is followed — which is the failure that actually
happened in sprint 424 (the blocked node carried on with its question
unresolved and the sprint ended, above) and lives in aw4's sprint-end
machinery, not here. A pin that cries wolf on every rewording while missing
the real failure is the shape TestTheGuardsOwnPatternsStillBite
(noleak_test.go:298) warns about — "A pattern that cries wolf is one somebody
switches off" (noleak_test.go:317).

The rule's real failure mode is behavioural, in aw4's sprint-end machinery,
which this repo does not own and cannot test. The enforceable half belongs to
aw4 issue i_1m9avcm968hfh9qqcrwvs8 (above); a test there would test behavior
rather than wording. So: no pin, no change to noleak_test.go, no change to
CLAUDE.md; this note is the record of the decision.