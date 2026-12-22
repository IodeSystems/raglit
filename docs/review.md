# Review notes

## Long-running tests

A test that legitimately runs longer than the per-test budget must say
so in its own body, before doing the long work, using
`internal/testlong`:

```go
p := testlong.Declare(t, "<why it is long>", "<unit>")
p.Total(n)
// as each unit of work completes:
p.Step(1)
```

The reason states what makes the test long and the unit names what
`Total` and `Step` count. Declaring a test long does not exempt it from
passing; if a test can be made faster, make it faster instead.

### Marker protocol

The runner recognises only the `aw4-*` JSON marker lines that
`Declare`, `Total` and `Step` emit through `t.Logf`; human-readable
lines are dropped and leave the test undeclared:

```
aw4-long-test {"reason":"<why it is long>","unit":"<unit>"}
aw4-progress {"n":<completed>,"total":<total>,"unit":"<unit>"}
```

`Declare` emits the `aw4-long-test` declaration. `Total` emits
`aw4-progress` at `n=0` against the new total, and each `Step` emits
`aw4-progress` with the running count, so the runner can distinguish a
slow test that is still making progress from one that is hung.

### Scan requirement

The harness's static scan only recognises a declaration that appears
directly in the test function's body, passing that test's own `t`, with
the reason and unit written as string literals. A `Declare` hidden in a
helper, forwarded through another `testing.TB`, or built from variables
is not seen by the scan, so the test stays undeclared at runtime.

## Format before presenting

Run `make fmt` before presenting a hand-off.

`make fmt` runs `gofmt -s -w` over the Go files changed by this
hand-off — committed against `main...HEAD`, staged or unstaged against
`HEAD`, and untracked — and nothing else, so pre-existing unformatted
files on base are left alone and the diff stays the change. The worktree
leg is against `HEAD`, not `main`, so files `main` changed since the
branch was cut are not mistaken for this change's files. A missing
`main` ref degrades instead of skipping: the committed leg falls back
to `HEAD^`/`HEAD~1`, and the worktree and untracked legs are always
gathered. With no ancestor base at all a committed-only change cannot
be told from base, so the committed leg is dropped rather than
scanning every tracked file — 37 untouched files on base are already
unformatted, and that scan would fail every hand-off on base dirt. `TestChangedGoFilesAreGofmtClean` (root `fmt_test.go`) checks
the same changed set with `gofmt -s -l` and fails naming every offender,
with the `gofmt -s -d` diff to inspect it; it skips only when git or
gofmt themselves are unavailable, naming the reason. The hand-off test
plan runs `make fmt`, then that test, then a `gofmt -s -l` assertion
over the changed set, plus a negative control in a no-`main` checkout.

Formatting is the dev's hand-off work, not a review finding. A review
round is spent on substance; whitespace-only refusals waste it.
