# Test plan: st_1m8n1wtkd6wvt78df8k25j

The guardrail works: no `__pycache__` artifact is tracked in the index, `.gitignore`'s new `__pycache__/` entry makes `git check-ignore` match cache paths anywhere in the repo (including the exact path that caused the send-back, `bench/__pycache__/raglitd.cpython-314.pyc`), and a regenerated `.pyc` leaves git status silent about it even with unrelated changes in the worktree, so no Python run can clobber a tracked file again.

```sh inputs=.gitignore
set -e
# 1. No Python bytecode cache file is tracked anywhere in the index.
TRACKED=$(git ls-files '*__pycache__*')
if [ -n "$TRACKED" ]; then
  echo "FAIL: tracked __pycache__ artifacts:"; echo "$TRACKED"; exit 1
fi
echo "PASS: git ls-files '*__pycache__*' is empty"
# 2. The .gitignore guard matches cache paths repo-wide.
for p in bench/__pycache__/raglitd.cpython-314.pyc x/__pycache__/a.pyc __pycache__/b.pyc; do
  if ! git check-ignore -q "$p"; then
    echo "FAIL: $p is not ignored"; exit 1
  fi
  echo "PASS: $p is ignored"
done
# 3. A regenerated cache file is invisible to git status, even with other
#    uncommitted changes in the worktree.
mkdir -p bench/__pycache__
echo "stub" > bench/__pycache__/raglitd.cpython-314.pyc
REPORTED=$(git status --porcelain bench/__pycache__)
if [ -z "$REPORTED" ]; then
  echo "PASS: git status reports nothing for a regenerated .pyc"
else
  echo "FAIL: git status reports the .pyc:"; echo "$REPORTED"; rm -rf bench/__pycache__; exit 1
fi
rm -rf bench/__pycache__
```