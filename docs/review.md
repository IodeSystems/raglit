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
`Total` and `Step` count. `Step` reports progress through `t.Log`, so a
runner can distinguish a slow test that is still making progress from
one that is hung. Declaring a test long does not exempt it from
passing; if a test can be made faster, make it faster instead.
