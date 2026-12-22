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
`make fmt` (committed against `main...HEAD`, staged/unstaged against
`HEAD`, and untracked Go files) and runs `gofmt -s -l` on it.

```sh produces=fmt-test.log inputs=fmt_test.go,Makefile
set -e
go test -run 'TestChangedGoFilesAreGofmtClean' -count=1 -v . > "$OUT/fmt-test.log" 2>&1
cat "$OUT/fmt-test.log"
```

## Block 3 — `gofmt -s -l` is empty over the changed set

An independent assertion over the same changed set, not through the
test: any offender fails the block and is named.

```sh produces=gofmt-l.log inputs=Makefile,fmt_test.go
set -e
{
  files=$( { git diff --name-only --diff-filter=ACMR main...HEAD -- '*.go'; git diff --name-only --diff-filter=ACMR HEAD -- '*.go'; git ls-files --others --exclude-standard -- '*.go'; } | sort -u )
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
