# Test plan: st_1madfmsg34y33rgbkpwjc1

Gofmt hand-off gate: `make fmt` formats only the Go files changed
against `main`, and `TestChangedGoFilesAreGofmtClean` fails naming every
changed Go file that is not `gofmt -s` clean. The changed-files scoping
keeps the gate independent of pre-existing unformatted files on base.

## Block 1 — `make fmt` formats the changed Go files

The hand-off formats before presenting; this is the first step, so a
later block cannot pass over an unformatted tree that `make fmt` would
have fixed.

```sh produces=fmt.log inputs=Makefile,fmt_test.go,docs/review.md
set -e
make fmt > "$OUT/fmt.log" 2>&1
cat "$OUT/fmt.log"
```

## Block 2 — the new gate test passes on the formatted change

`TestChangedGoFilesAreGofmtClean` enumerates the same changed set as
`make fmt` (committed against `main...HEAD`, degrading to
`HEAD^`/`HEAD~1`, staged/unstaged against `HEAD`, and untracked Go
files) and runs `gofmt -s -l` on it. It must report PASS, not SKIP.

```sh produces=fmt-test.log inputs=fmt_test.go,Makefile
set -e
go test -run 'TestChangedGoFilesAreGofmtClean' -count=1 -v . > "$OUT/fmt-test.log" 2>&1
cat "$OUT/fmt-test.log"
```

## Block 3 — `gofmt -s -l` is empty over the changed set

An independent assertion over the same changed set, not through the
test: any offender fails the block and is named. `pipefail` is set and
each `git` call is checked (the committed leg degrades
`main...HEAD` → `HEAD^...HEAD` → `HEAD~1...HEAD` → dropped, mirroring
the test), so a failed `git diff` cannot collapse into an empty set
and pass as "no changed Go files".

```sh produces=gofmt-l.log inputs=Makefile,fmt_test.go
set -e
set -o pipefail
{
  if committed=$(git diff --name-only --diff-filter=ACMR main...HEAD -- '*.go'); then :;
  elif committed=$(git diff --name-only --diff-filter=ACMR 'HEAD^...HEAD' -- '*.go'); then :;
  elif committed=$(git diff --name-only --diff-filter=ACMR 'HEAD~1...HEAD' -- '*.go'); then :;
  else committed=""; fi
  wt=""
  if git rev-parse --verify --quiet HEAD >/dev/null 2>&1; then
    wt=$(git diff --name-only --diff-filter=ACMR HEAD -- '*.go') || { echo "git diff HEAD failed"; exit 1; }
  fi
  untracked=$(git ls-files --others --exclude-standard -- '*.go') || { echo "git ls-files --others failed"; exit 1; }
  files=$(printf '%s\n%s\n%s\n' "$committed" "$wt" "$untracked" | grep -v '^$' | sort -u || true)
  echo "changed Go files:"
  printf '%s\n' "$files"
  if [ -n "$files" ]; then
    offenders=$(printf '%s\n' "$files" | while IFS= read -r f; do [ -f "$f" ] && printf '%s\n' "$f"; done | xargs -r gofmt -s -l)
    echo "gofmt -s -l offenders: ${offenders:-none}"
    [ -z "$offenders" ] || { echo "unformatted changed Go files:"; printf '%s\n' "$offenders"; exit 1; }
  else
    echo "no changed Go files against main"
  fi
} > "$OUT/gofmt-l.log" 2>&1
cat "$OUT/gofmt-l.log"
```

## Block 4 — negative control: an unformatted changed file fails, named

A gate that cannot fail proves nothing. Plant an unformatted untracked
Go file, assert the test fails and names it with the `gofmt -s -d` hint,
then remove the plant. The `trap` removes it even if an assertion fails.

```sh produces=fmt-negative.log inputs=fmt_test.go
set -e
trap 'rm -f fmt_gate_probe.go' EXIT
printf 'package raglit\n\nfunc fmtGateProbe() int {\n    return 1\n}\n' > fmt_gate_probe.go
if go test -run 'TestChangedGoFilesAreGofmtClean' -count=1 -v . > "$OUT/fmt-negative.log" 2>&1; then
  echo "FAIL: TestChangedGoFilesAreGofmtClean passed with unformatted fmt_gate_probe.go"
  cat "$OUT/fmt-negative.log"
  exit 1
fi
grep -q 'fmt_gate_probe.go' "$OUT/fmt-negative.log" || { echo "failure did not name the offender"; cat "$OUT/fmt-negative.log"; exit 1; }
grep -q 'gofmt -s -d' "$OUT/fmt-negative.log" || { echo "failure did not give the gofmt -s -d hint"; cat "$OUT/fmt-negative.log"; exit 1; }
rm -f fmt_gate_probe.go
trap - EXIT
echo "negative control: unformatted changed Go file fails and is named"
grep 'fmt_gate_probe.go' "$OUT/fmt-negative.log" || true
```

## Block 5 — negative control in a no-`main` checkout: fails, and passes clean (not SKIP)

The isolated hand-off harness has no `main` ref. In a fresh `git init`
with no commits and no `main`, an unformatted untracked file must still
be named (the untracked leg is always gathered), and with no offender
the test must PASS — not SKIP. Copies only `fmt_test.go` into a
temporary repo, so the real checkout's refs are untouched.

```sh produces=fmt-no-main.log inputs=fmt_test.go
set -e
set -o pipefail
root=$PWD
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/probe"
cd "$tmp/probe"
git init -q
printf 'module fmtprobe\n\ngo 1.27\n' > go.mod
cp "$root/fmt_test.go" .
printf 'package raglit\n\nfunc fmtGateProbe() int {\n    return 1\n}\n' > fmt_gate_probe.go
if go test -run 'TestChangedGoFilesAreGofmtClean' -count=1 -v . > "$OUT/fmt-no-main.log" 2>&1; then
  echo "FAIL: TestChangedGoFilesAreGofmtClean passed with unformatted fmt_gate_probe.go and no main ref"
  cat "$OUT/fmt-no-main.log"
  exit 1
fi
cat "$OUT/fmt-no-main.log"
grep -q 'fmt_gate_probe.go' "$OUT/fmt-no-main.log" || { echo "no-main failure did not name the offender"; exit 1; }
grep -q 'gofmt -s -d' "$OUT/fmt-no-main.log" || { echo "no-main failure did not give the gofmt -s -d hint"; exit 1; }
if grep -q -- '--- SKIP: TestChangedGoFilesAreGofmtClean' "$OUT/fmt-no-main.log"; then
  echo "FAIL: test skipped in a no-main checkout instead of failing"
  exit 1
fi
rm -f fmt_gate_probe.go
go test -run 'TestChangedGoFilesAreGofmtClean' -count=1 -v . > "$OUT/fmt-no-main-clean.log" 2>&1
cat "$OUT/fmt-no-main-clean.log"
grep -q -- '--- PASS: TestChangedGoFilesAreGofmtClean' "$OUT/fmt-no-main-clean.log" || { echo "clean no-main run did not PASS"; exit 1; }
if grep -q -- '--- SKIP: TestChangedGoFilesAreGofmtClean' "$OUT/fmt-no-main-clean.log"; then
  echo "FAIL: test skipped in a clean no-main checkout instead of passing"
  exit 1
fi
echo "no-main control: unformatted file named; clean run PASSes, not SKIP"
```
