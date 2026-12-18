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

## Leaks

This repo is public. Tracked files must not name a real matter, a real person
from a corpus, or an absolute home path; `TestNoRealMatterDetail` enforces it.
Issue bodies in aw4 are private and may carry operator detail.
