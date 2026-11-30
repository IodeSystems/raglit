# 2026-11-29 — send-backs citing test state on main carry a fresh main run

A process rule for the reviewer role, proposed as follow-up
sprint_raglit_406#4134213 of issue i_1m8enq1fac6hsyx2d6t8q2, proposed by
the tech lead 2026-11-29T13:28:51Z. A send-back in sprint raglit_406 was built on
a claim about a test's state on main at a commit the branch had already
overtaken, and the rework round re-litigated that environment state instead of
the code. This note records the rule and the enforcement that carries it.

**The rule.** When a reviewer issues a `back_to_active` verdict that cites a
test's state on main — "test X passes on main", "test X fails on main" — the
verdict must include a `lit.test.main` run at the base tip that is current at
verdict time, not at a commit the branch was behind. That run is the one the
branch must be judged against.

## The motivating incident

The follow-up that proposed the rule records the incident, quoted as filed:

> In this sprint the only send-back (F71 search subtask
> st_1m89sa97xd7d70pf5eyvmz) was built on
> "TestDocuments_HashIsSha256OfSourceBytes passes on main at a6b1cb43d"; the
> dev re-ran at the same base and got the opposite, and this duty's run on the
> now-current tip fc481fa2d shows the test FAILS in isolation (Documents = [],
> want one document, remove_test.go:34). Three sessions read the same test
> three ways across the same day. The rework round burned 11.6 active min
> re-litigating environment state.

The superseded commit in the quote (a6b1cb43d) is the one the send-back cited;
fc481fa2d is the base tip by the time the rework round ran the same test
itself. The dispute was about which main the claim was about, not about the
branch's code.

## The mechanism

`lit.test.main` runs a named test — or the project's check — on current main,
in a main worktree, with the result recorded against the main commit. A
`lit.test.main` result therefore names the exact main it measured, which is
what makes "current at verdict time" checkable: a verdict citing a main run
older than the base tip at verdict time is stale on its face.

Enforcement lives in aw4's rule tables — the `verdict.render` rule table and
the reviewer guidelines — which this note justifies as the operational
counterpart of the rule. The rule table is outside this repo; nothing here
changes it.

## Scope

A convention for what evidence a `back_to_active` verdict must carry. It
changes no code in this repo. The send-back itself is unchanged in shape — the
verdict is still a reviewer judgement — only the evidence it must attach.
