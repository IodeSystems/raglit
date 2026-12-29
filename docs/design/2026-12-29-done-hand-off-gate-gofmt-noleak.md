# Done hand-off gate: gofmt and no-real-matter checks

Research answer for plan p_1mazm5g2nea2e4j0nmej11, subtask
st_1mazmj83r52hcwx43ktwjc. Question: which declaration makes the
`done` hand-off gate run `gofmt` and `TestNoRealMatterDetail` for
raglit, and is any code change needed?

## Answer

**A declaration suffices. No aw4 code change, and no raglit code
change, is required.** Declare a `fmt` stage and a `test` stage in
raglit's project properties, and add the two root tests to
`always_run` on the existing `test_suite` property. That is an
operator CLI operation (see "How properties are set"), not a code
change. Do not file an aw4 RFX or a separate aw4 plan for this.

The hand-off that matters runs every declared stage, not the
dev-named test filter. The `checking -> in_review` transition is a
separate, later gate and runs only `check`; do not confuse the two.

## 1. Does declaring stages suffice at `done`?

Yes. Evidence, from the aw4 source at the base queried for this
research:

- `doneInner` calls `project.RunStages` for a leased, unjudged
  session at `internal/agent/done.go:411-414`, strictly before any
  commit of the session's own work (the session commit is at
  `done.go:538`; the only commit in between is the stage-output
  commit at `done.go:415-426`). A failing stage stops the run as
  `*StageFailed` (`internal/project/pipeline.go:113,168`) and
  `done` returns "not finished" before the commit and before the
  `ready` transition (`done.go:703-707`). So a failing `test`
  stage refuses `done` pre-commit and pre-hand-off.
- `RunStages` iterates `runOrder = {Gen, Fmt, preCommit, Lint,
  Test}` (`internal/project/pipeline.go:19-20`), keeping only
  classes with a declared `Command` (`pipeline.go:85-91`), unless
  `pipeline: {"disabled": true}` (`pipeline.go:48-62`). Raglit has
  no `pipeline` row, so the pipeline is enabled. `check` and
  `test_suite` are not stages.
- `checking -> in_review` is different: `transitionOnce` runs
  `p.Command(class)` for the single `RequiresCommand` of the row
  (`internal/command/command.go:4962-5025`), which for
  `check_passed` is `check` only. A failure there is rendered as
  `check_failed` after the commit
  (`internal/command/transition.go:1701-1703`). Declaring stages
  therefore does not (and need not) change the checking gate.
- The dev-named `test_filter` hand-off is a separate gate
  (`internal/agent/done.go:45-48,852`). `RunStages` does not
  consult it, so the two root tests run at `done` regardless of
  what filter a dev names.

### The fmt stage fixes; the test stage refuses

`make fmt` rewrites files, it does not refuse. A `fmt` stage
therefore makes the first close stick by formatting the change
(and its output rides in the stage-output commit at
`done.go:415-426`), but it never refuses an unformatted file.
The refusal comes from the `test` stage: because `fmt` runs
before `test` in `runOrder`, `TestChangedGoFilesAreGofmtClean`
normally passes after the fix, and fails (refusing `done`) only
if the fmt stage is absent, disabled, or itself fails. Declaring
only one of the two stages leaves half the gap open: `fmt` alone
never refuses, `test` alone refuses without auto-fixing.

### The fmt enumeration behaves in a leased worktree

Both `make fmt` (`Makefile:150-163`) and
`TestChangedGoFilesAreGofmtClean` (`fmt_test.go:42`, enumeration
in `changedGoFiles`, `fmt_test.go:109-`) gather three legs:
committed changes against `main...HEAD` (degrading to
`HEAD^...HEAD`, then `HEAD~1...HEAD`), worktree changes against
`HEAD`, and untracked `*.go` files. `RunStages` runs in the
leased worktree root (`internal/project/pipeline.go:79`;
`internal/project/run.go:248` resolves `dir` under that root;
`CommandConfig.Dir` empty means the root itself,
`internal/project/project.go:518-519`). At stage time `HEAD` is
still the previous tip, so the worktree and untracked legs —
not the committed leg — are what catch the in-flight change;
the enumeration was written for exactly this. A missing `main`
ref degrades instead of skipping (`fmt_test.go:66-96`).

### One residual gap, stated plainly

`TestNoRealMatterDetail` scans only `git ls-files`
(`noleak_test.go:228-230`), i.e. tracked/index files. `RunStages`
runs before the session commit (`done.go:411` before `:538`), so
a bad value planted in a brand-new *untracked* file is not seen
by the `done` test stage (the fmt test, by contrast, has an
untracked leg and does see it). Modified tracked files are seen,
because the test reads file contents from disk. The landing
`always_run` declaration (below) is what catches the untracked
case, after the first close — so the declaration closes the
landing gap, but the `done` gate's no-real-matter coverage is
tracked-files-only. Closing that residual gap would need either
a stage-time commit first or a scan change; neither is promised
here.

## 2. Exact declaration values

Current raglit properties (queried from the live
`project_properties` table for this research; raglit has rows for
`check` and `test_suite` only — no `fmt`, `test`, `lint`, `gen`):

- `check`: `{"argv": ["sh", "-c", "go vet ./..."], "timeout_seconds": 180}`
- `test_suite`: `{"argv": ["go", "test", "./..."], "list": ["go", "test", "./...", "-list", ".*"], "report": ["sh", "-c", "go test ./... -v 2>/dev/null | sed -n 's/^--- \\(PASS\\|FAIL\\): \\([A-Za-z0-9_]*\\).*/\\1 \\2/p'"], "timeout_seconds": 600}` — no `always_run`.

`CommandConfig` takes `argv` (never a shell string except via an
explicit `sh -c`, as the current `check` does),
`internal/project/project.go:454-460`; there is no `package` or
`form` field — package scoping goes in the `argv` patterns and
the optional `dir` (empty = worktree root, which is what these
want). Declare:

```sh
aw4 project property raglit --class fmt --config '{"argv":["make","fmt"],"timeout_seconds":120}'
aw4 project property raglit --class test --config '{"argv":["go","test","-run","^(TestChangedGoFilesAreGofmtClean|TestNoRealMatterDetail)$","-count=1","."],"timeout_seconds":180}'
```

Notes on the `test` stage argv:

- Package form is `.` (the root package, `package raglit` in
  `fmt_test.go:42` and `noleak_test.go:228`; grep confirms each
  name is defined in exactly one file, both at the root).
  `./...` would also work — the `-run` pattern matches nothing
  elsewhere — but `.` runs exactly the two intended tests.
- `-count=1` must be in the argv. `Exec` injects `-count=1`
  (via `GoFresh`) only for class `test.run`
  (`internal/project/run.go:280-287`), not for the `done` `test`
  stage. Both tests depend on git state (`git diff`, `git
  ls-files`) rather than only on package files, so a cached pass
  could mask a newly planted violation.
- Measured locally on this branch: the two tests pass together
  in 7.7s wall including build, so `timeout_seconds: 180`
  (matching the existing `check`) has ample headroom.

### `always_run` on `test_suite` — yes, for both tests

Landing selects tests by import reachability from the change
(`internal/command/testselect.go`), and the always-run set is
read from the `test_suite` property only
(`testselect.go:211-215`; `internal/project/project.go:530-535`).
These two root tests import nothing a change touches, so
without `always_run` landing selection misses them — the
original gap. Add them to `test_suite`; the gofmt test is
redundant with landing's in-process gofmt gate on changed
`.go` files (`internal/project/land.go:732-742`,
`internal/project/gofmtgate.go:12-19,71-97`) but harmless,
and `TestNoRealMatterDetail` is the one landing would
otherwise miss.

The root-only spelling is a double dot: `..TestNoRealMatterDetail`.
`AlwaysRunTests` (`internal/project/gosuite.go:44-61`) splits
at the last `.` only when it is not the first character, so
`.TestNoRealMatterDetail` falls through to the bare-name branch
(empty package = whichever package has the name,
`internal/testsel/covmap.go:131-133`), while `..TestRoot`
parses to `{Package: ".", Name: "TestRoot"}` — proven by
`internal/project/landskip_test.go:121-135`. Use:

```json
"always_run": ["..TestChangedGoFilesAreGofmtClean", "..TestNoRealMatterDetail"]
```

**Upsert replaces the whole config.** `ProjectPropertyNow`
(`internal/command/writes10b.go:172,236-245`) upserts on
`(project, class)`, so re-setting `test_suite` must carry the
existing `argv`, `list`, `report`, and `timeout_seconds`
verbatim, plus `always_run`. Setting only `argv` and
`always_run` would silently drop `list` and `report`.

## 3. Is an aw4 change required?

No. Question 1 shows `done` runs all declared stages
(`done.go:411`) independent of the dev-named filter, and a
failing stage refuses before commit. The declaration is the
whole fix at hand-off, and `always_run` is the whole fix at
landing. No RFX and no separate aw4 plan should be filed. If a
future verification subtask shows `RunStages` skipping these
classes in practice, that evidence — not this research — would
be the basis for reopening the question.

## 4. How properties are set, and how to verify the gate fires

### Who runs it

Properties are DB rows in `project_properties`, not repo files
(`internal/cli/project.go:20-24`); there is no `.aw4` or
`project.toml` declaration for `check`/`fmt`/`test`/`test_suite`.
The write path is the CLI only:

```sh
aw4 project property <project> --class <class> --config '<JSON>' [--capacity N] [--by <who>]
```

Defined at `internal/cli/project.go:145-175`; it goes through
the daemon (`internal/cli/daemonclient.go:57-80`) to
`ProjectPropertyNow` (`internal/command/writes10b.go:172`).
No dispatched role holds a property-editing capability — the
only surface is the CLI (`internal/command/startable.go:486-518`)
— so an **operator/person runs it on a machine with daemon
access**; a dev subtask cannot declare these stages itself.
(The following subtasks are therefore ops subtasks, not dev
subtasks, for the declaration step.)

### Verification (follow-up subtask)

On a scratch change in a leased worktree, after the three
declarations above:

1. **Unformatted changed file.** Run the exact `test` stage
   argv directly: it fails naming the file (with the
   `gofmt -s -d` hint). Then run `make fmt` and re-run: it
   passes. Then call `done` with an unformatted change in the
   worktree: `done` succeeds and the stage-output commit
   contains the formatted file — this is the fix-sticks proof,
   not a refusal proof (see "The fmt stage fixes; the test
   stage refuses"). A `done` refusal on unformatted input is
   only expected if the fmt stage is absent or failing; do not
   report a successful `done` here as a missed refusal.
2. **Bad value in a tracked file.** Plant a value that
   `TestNoRealMatterDetail` rejects — for example an address
   that does not match the allowlist at `noleak_test.go:207` —
   in an already-tracked file, then call `done`: it refuses
   (test stage fails, no commit). Fix the value and call
   `done` again: it passes. Planting in a new untracked file
   is not a valid probe of the `done` gate (see the residual
   gap above); use that case, if at all, to prove the landing
   `always_run` selection picks the test up.
3. **Landing selection.** Confirm `always_run` is in effect:
   a change touching no imports of the root tests still
   selects both tests at landing (testselect output), and a
   planted bad value in a tracked file refuses landing too.

## Decomposition implied

1. Ops subtask: set the `fmt` and `test` properties and the
   full `test_suite` config with `always_run` as above
   (operator-run CLI; preserve existing `test_suite` fields).
2. Ops/dev verification subtask: the three probes above on a
   scratch change, recorded with the actual `done` outcomes.

No code change to raglit or aw4 is part of either subtask.
