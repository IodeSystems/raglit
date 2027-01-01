# Test plan: st_1mb8ncnyrf8gjm7gn6nta0

## F10 descent attestation re-verification (spec-to-test mapping)

No code change: both specs were delivered on base by the prior descent
wiring (main@4b270f4b5). This block re-runs, on the current tree, the
two proof tests the reviewer attests against:

- sp_1m2chxgrt9fx19t4pxnhny (sp_10e: unflagged pages take the existing
  single-read path unchanged) — `TestDescendUnflaggedPageTakesSingleRead`
  (descend_test.go). With AutoDescend/Tile/Hint/budgets all set, a
  normal-resolution letter page (200 dpi) must make exactly one model
  call, produce no TILE FRAGMENT, and return text/engine byte-for-byte
  equal to the pre-descent `PageWithEngine` control on a fresh fake.
- sp_1m2chxgrtfd2rx08decb66 (sp_10c: the strategy block — Descend, Tile,
  AutoDescend, Hint and budgets MaxCalls/MaxChildren/MaxTransforms/
  MaxEscalations/MinRegionIn — actually bounds ingest descent) —
  `TestDescendBudgetsAndHintBoundDescent` (descend_test.go). Subtests
  drive `PageWithDescent` on flagged pages asking for more work than the
  budget allows and assert exact call counts for MaxCalls (including
  the tiled path), MaxChildren, MinRegionIn, MaxTransforms and
  MaxEscalations, zero-budget fallback to RegionReader defaults, and
  that Hint reaches every prompt with a clause Hint winning over the
  block Hint (and no hint block when no Hint is configured).

The script greps both test definitions, runs both tests with
`-count=1`, and asserts both PASS lines are present.

```sh produces=descent.log inputs=descend_test.go
set -e
grep -n '^func TestDescendUnflaggedPageTakesSingleRead' descend_test.go
grep -n '^func TestDescendBudgetsAndHintBoundDescent' descend_test.go
go test -count=1 -run '^(TestDescendUnflaggedPageTakesSingleRead|TestDescendBudgetsAndHintBoundDescent)$' -v . > "$OUT/descent.log" 2>&1
cat "$OUT/descent.log"
grep -q -- '--- PASS: TestDescendUnflaggedPageTakesSingleRead' "$OUT/descent.log"
grep -q -- '--- PASS: TestDescendBudgetsAndHintBoundDescent' "$OUT/descent.log"
grep -q '^ok' "$OUT/descent.log"
```
