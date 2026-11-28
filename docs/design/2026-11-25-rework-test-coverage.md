# 2026-11-25 — test coverage on rework rounds

A process convention for the dev role, proposed in the sprint 260
retrospective (issue i_1m5v4c3x6at3e3avtp0ffy, follow-up
sprint_raglit_260#3871720, proposed by the tech lead 2026-11-25). Two of that
sprint's three rework rounds were gaps the tests should have caught, and this
note records the behaviour that would have closed them the first time.

**The convention.** When a review finding names a branch the test suite does
not cover, the rework round must add the missing test case before the node
re-enters review. The second review is then a confirmation of the fix, not a
re-discovery of the gap.

## The two motivating cases

**F41 fetch-join (st_1m8804h3j7exp10nh7crq0).** The three-way fate of a
fetched item — fetched / cited / never_touched — was implemented
incrementally. Round 2 added the `cited` branch in code, but the test
asserted only "fetched" and "never_touched", so the cited map population and
its precedence over "fetched" had no test case. The issue records 2
send-backs to close it.

**F51 priority API (st_1m898vmzf8w5jv9gnbhbaf).** `Backfill` reads
`q.order[0]` under the lock, releases it, runs the backfill, then
re-acquires to do `q.order = q.order[1:]`. A concurrent `SetPriority`
reorders the slice in the unlocked window, so the advance removes the wrong
entry — an index is lost and the old one is re-processed. The tests do not
run `Backfill` concurrently with `SetPriority`, which is why they stayed
green; review caught it.

## The mechanism

The send-back names the branch that is untested. The rework round answers it
with a test case for exactly that branch — the cited map populated and
outranking "fetched", in the first case; `Backfill` running concurrently with
`SetPriority` through a gated (channel-driven) race window, in the second —
and the node re-enters review only once that
case exists and passes. Review verifies the test, it does not have to find
the missing one.

## Scope

This is a convention for the dev role's rework behaviour. It changes no code
here and nothing in aw4's done-gate, which is a separate project; the gate
could enforce a rule of this shape, but that is not what this note proposes.
