# raglit

## Work items

Work items are aw4 issues in project raglit. This repo has no plan/ directory;
this overrides the global Planning rule. Do not recreate plan/.

- A finding, a next step, a follow-up or a decision for Carl: file it as an
  issue. Run from ~/local/src/iodesystems/aw4 (`--home` is relative):

  ```
  cat > body.txt <<'BODY'
  what you measured, and how
  BODY
  aw4 issue ask "<one line>" --body "$(cat body.txt)" --project raglit --by <you>
  ```

  Write the body with a quoted heredoc. A backtick in an inline `--body` is
  command-substituted and silently lost.
- Design reasoning (why the code is the way it is): `docs/design/`. Those notes
  are history; their status marks are stale.
- The raglit project's aw4 share is 0. aw4 schedules raglit work only when
  valued work in another project depends on it. Do not change the share.

## Verifying a change

The Go suite (`go test ./...`) is not the check for files under `web/`. A
change under `web/` is verified by the typecheck script `web/package.json`
declares:

```
cd web && npm ci && npm run typecheck
```

On a fresh checkout `web/node_modules` does not exist yet, so `npm ci` in
`web/` comes first — `make web/node_modules/.package-lock.json` does the
same install. `.github/workflows/ci.yml` runs the pair in that order.
`TestGuidanceNamesTheCheckForTheTouchedSurface` in `noleak_test.go` pins this
rule; removing the text fails the build.

The developer test entry point is `cmd/t`: `go run ./cmd/t list` lists
every test name in the repository and runs none, and `go run ./cmd/t run`
runs the whole suite with one result line per test. `cmd/t` is not the gate;
the declared check stays `go test ./...`.
`TestGuidanceNamesTheDeveloperTestEntryPoint` in `noleak_test.go` pins
this rule; removing the text fails the build.

## Tracked files at base

When a plan or task verifies the base-state of tracked files — what is
tracked, what is ignored, or what is present at base — verify it through
`git ls-files` (for example `git ls-files --cached --others --exclude-standard`),
never a content grep. Content grep does not see binary files: it misses them
entirely and answers "does this string appear in text I can read", not "is
this path tracked". A binary file such as a `.pyc` cache is invisible to it,
so finding nothing that way does not show that nothing is tracked.
`TestClaudeMDNamesTheTrackedFileRule` in `noleak_test.go` pins this
rule; removing the text fails the build.

## Leaks

This repo is public. Tracked files must not name a real matter, a real person
from a corpus, or an absolute home path; `TestNoRealMatterDetail` enforces it.
Issue bodies in aw4 are private and may carry operator detail.

## Sprint mechanics: blocked-node decisions

When a node under your plan goes blocked on a question, classify the question
before the node leaves the sprint:

- **Decidable now** — a measurement, a probe, an RFX you can answer, or a
  plan.decompose you can issue resolves it.
- **Not decidable now** — no measurement in reach answers it.

Decidable now: resolve it inside the sprint that discovered it. Run or
dispatch the measurement, answer the RFX, or issue the decompose yourself —
do not carry the node to backlog with the question open. A blocked node whose
answer is a single probe must not outlive its sprint.

Not decidable now: before the node leaves the sprint, record the question as
an issue unknown (issue.add_unknown) with why the work turns on the answer,
so the next sprint starts from the question, not a re-derivation.

Sprint-end check, discharged by the sprint's tech_lead and PM as their own
actions before closing the sprint: every blocked node the sprint carries has
had its question classified; a blocked node whose answer is a single probe
has been resolved, or explicitly re-scoped with a reason recorded on the
node.
