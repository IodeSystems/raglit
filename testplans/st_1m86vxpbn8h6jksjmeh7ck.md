# Test plan: st_1m86vxpbn8h6jksjmeh7ck

Diagnostic: why `git worktree add` fails with "Read-only file system" — which dir is the common git dir, and whether it and the checkout are writable from the harness.

```sh produces=diag.log
set -eu
common=$(git rev-parse --git-common-dir)
absgit=$(git rev-parse --absolute-git-dir)
{
echo "pwd: $(pwd)"
echo "toplevel: $(git rev-parse --show-toplevel)"
echo "git-dir: $absgit"
echo "common-dir: $common"
echo "--- .git layout:"
ls -la "$absgit" | head -20
echo "--- common-dir/worktrees:"
ls -la "$common/worktrees" 2>&1 | head -10
echo "--- writability probe on common dir:"
if touch "$common/.aw4_wtest" 2>/dev/null; then rm -f "$common/.aw4_wtest"; echo "COMMON WRITABLE"; else echo "COMMON READ-ONLY"; fi
echo "--- writability probe on checkout:"
if touch .aw4_wtest 2>/dev/null; then rm -f .aw4_wtest; echo "CHECKOUT WRITABLE"; else echo "CHECKOUT READ-ONLY"; fi
} > "$OUT/diag.log" 2>&1
cat "$OUT/diag.log"
```

The D4 proof test itself: two worktrees (hung off a local clone because the harness mounts the main checkout's common .git read-only) run the full suite concurrently and both exit 0.

```sh produces=isolation.log inputs=worktree_isolation_test.go
set -eu
go test -count=1 -run TestTwoWorktreesRunTheSuiteAtOnce -v -timeout 900s . > "$OUT/isolation.log" 2>&1
tail -5 "$OUT/isolation.log"
```
