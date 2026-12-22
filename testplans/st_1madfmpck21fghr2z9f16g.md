# Test plan: st_1madfmpck21fghr2z9f16g

# Test plan: st_1madfmpck21fghr2z9f16g

Discriminating fake-testing.TB test for the OverBudget path: a declaration
emitted at simulated t=0 must spare a test whose progress lands at a
simulated 121s, while an undeclared test past 120s emits no marker for the
runner to spare. The fake clock in `internal/testlong/testlong_test.go`
advances simulated time without sleeping, so 121s costs no wall time.
Production code is unchanged.

## Block 1 — the discriminating test passes, verbosely, both subtests

The declared-before-120s subtest asserts the first line is `aw4-long-test`
at simulated t=0 and that `aw4-progress` lines follow at 121s; the
undeclared subtest asserts zero marker lines past 120s. It fails if
`Declare` defers its marker, if `Step` stops emitting progress, or if the
declaration order changes.

```sh produces=overbudget.log inputs=internal/testlong/testlong_test.go,internal/testlong/testlong.go
set -euo pipefail
go test ./internal/testlong/ -run '^TestOverBudgetIsDiscriminatedByDeclarationBefore120s$' -v -count=1 | tee "$OUT/overbudget.log"
grep -q -- '--- PASS: TestOverBudgetIsDiscriminatedByDeclarationBefore120s' "$OUT/overbudget.log"
grep -q -- '--- PASS: TestOverBudgetIsDiscriminatedByDeclarationBefore120s/declared_at_t=0_then_progress_past_120s' "$OUT/overbudget.log"
grep -q -- '--- PASS: TestOverBudgetIsDiscriminatedByDeclarationBefore120s/undeclared_past_120s_emits_no_marker' "$OUT/overbudget.log"
grep -q -- '^ok' "$OUT/overbudget.log"
```

## Block 2 — full package passes and the changed Go files are gofmt-clean

Runs the whole `./internal/testlong/` package (not just the new test) and
asserts `gofmt -l` is empty for the touched files, so a whitespace-only
refusal cannot consume a review round.

```sh produces=full-package.log inputs=internal/testlong/testlong_test.go,internal/testlong/testlong.go
set -euo pipefail
# gofmt gate: whitespace-only refusals must not consume a review round.
unformatted="$(gofmt -l internal/testlong/testlong_test.go internal/testlong/testlong.go)"
if [ -n "$unformatted" ]; then
  echo "gofmt -l reports unformatted files:" >&2
  echo "$unformatted" >&2
  exit 1
fi
go test ./internal/testlong/ -v -count=1 | tee "$OUT/full-package.log"
grep -q -- '^ok' "$OUT/full-package.log"
```
