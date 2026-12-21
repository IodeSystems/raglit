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
