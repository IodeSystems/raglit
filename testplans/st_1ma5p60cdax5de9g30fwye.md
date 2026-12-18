# Test plan: st_1ma5p60cdax5de9g30fwye

Probe: what `go test -list` actually prints, so the list parser is written against the real output shape rather than a guess.

```sh
set -e
go test -list '.*' ./tools/... 2>&1 | head -40
echo "--- rc=$?"
go version
```

The repo-wide case, proved once by hand: `t list` names every test in the repository, `t run` reports one line per test across the whole suite, and the declared check for a Go-only change (`go vet ./...`) passes. The fixture composition tests in `cmd/t/main_test.go` prove the behaviour; this block records the numbers on the real tree.

```sh produces=out.log inputs=cmd/t/main.go,cmd/t/main_test.go,go.mod
set -eu
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
go build -o "$tmp/t" ./cmd/t

{
  echo "== declared check: go vet ./..."
  go vet ./...
  echo "vet ok"

  names=$("$tmp/t" list | wc -l)
  funcs=$(git ls-files | grep '_test\.go$' | xargs grep -hE '^func (Test|Benchmark|Fuzz|Example)' | wc -l)
  echo "== t list: $names qualified names | repo test funcs: $funcs"

  "$tmp/t" run > "$tmp/run.out" 2> "$tmp/run.err" && code=0 || code=$?
  echo "== t run: exit=$code stdout lines=$(wc -l < "$tmp/run.out")"
  echo "-- status tally"
  awk '{print $2}' "$tmp/run.out" | sort | uniq -c
  echo "-- first 3 lines"
  head -3 "$tmp/run.out"
  echo "-- noise lines on stdout (want 0):"
  grep -cE '^(ok|\?|===|---|PASS|FAIL)' "$tmp/run.out" || true
} > "$OUT/out.log" 2>&1

cat "$OUT/out.log"
```

The landing gate refused this change because a changed Go file was not gofmt-clean on the merged result. This block measures that rather than assumes it: it lists the changed files gofmt would rewrite and fails if any are listed.

```sh produces=out.log inputs=cmd/t/main.go,cmd/t/main_test.go
set -eu
{
  echo "== gofmt -l over the changed Go files (empty means clean)"
  bad=$(gofmt -l cmd/t/main.go cmd/t/main_test.go)
  echo "${bad:-<none>}"
  echo "== gofmt -d cmd/t/main_test.go"
  gofmt -d cmd/t/main_test.go || true
  test -z "$bad"
} > "$OUT/out.log" 2>&1
cat "$OUT/out.log"
```
