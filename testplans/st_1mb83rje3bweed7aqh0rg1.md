# Test plan: st_1mb83rje3bweed7aqh0rg1

The landing refusal was `TestPool_GCEvictsLRU` and `TestReconcile_HappyPathUntouched` exceeding the 2m per-test budget under landing load without declaring themselves long (both pass on main when run alone). Each now declares itself directly in its own body with `testlong.Declare` (literal reason/unit), `Total`, and `Step` per phase/subtest, so the runner sees the `aw4-long-test` and `aw4-progress` markers and the tests still pass. Changed test files are gofmt -s clean.

```sh inputs=pool_test.go,reconcile_test.go,figures_test.go,internal/testlong/testlong.go
set -e
out=$(gofmt -s -l figures_test.go pool_test.go reconcile_test.go)
test -z "$out" || { echo "unformatted: $out"; exit 1; }
go test . -run '^(TestPool_GCEvictsLRU|TestReconcile_HappyPathUntouched)$' -v -count=1 -timeout 300s 2>&1 | tee /tmp/long_decl2.log
grep -q 'aw4-long-test {"reason":"pool Put/Get/GC over SQLite under parallel landing load","unit":"phases"}' /tmp/long_decl2.log
grep -q 'aw4-progress {"n":6,"total":6,"unit":"phases"}' /tmp/long_decl2.log
grep -q 'aw4-long-test {"reason":"three live-path ingest subtests over SQLite under parallel landing load","unit":"subtests"}' /tmp/long_decl2.log
grep -q 'aw4-progress {"n":3,"total":3,"unit":"subtests"}' /tmp/long_decl2.log
grep -q '^--- PASS: TestPool_GCEvictsLRU ' /tmp/long_decl2.log
grep -q '^--- PASS: TestReconcile_HappyPathUntouched ' /tmp/long_decl2.log
echo LONG-DECLARATIONS-EMIT-AND-TESTS-PASS
```
