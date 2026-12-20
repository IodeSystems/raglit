# Runbook: add an `indexes` block and run `raglit sync`

> **OPERATOR-ONLY.** This runbook is for the operator, against the operator's
> real `.raglit/config.json` and real index store, outside any agent checkout.
> No agent session is to be dispatched against operator state to carry it out:
> the choice of project, roots, and include/ignore globs is the operator's,
> and only the operator can read that project's config or run sync against
> its store. The automated proof of the procedure is the fixture test
> `TestSync_HonoursIndexesBlock` in `cmd/raglit/sync_test.go`, which runs
> `runSync` against a test-daemon sidecar and a throwaway fixture project.

**When to use.** `raglit sync` refuses for a project with:

```
config has no "indexes" to sync — add roots + include/ignore to <path>
```

The project's `.raglit/config.json` has no `indexes` key, so there is
nothing for sync to select. The product already supports per-project index
configuration; the fix is adding the block to that one config file.

**What this does NOT do.** This is not a product change. No code or spec
change is involved: `sync`, `PlanSources`, and the `indexes` shape on
`Config` already implement it. The runbook documents the edit and its
verification; it adds no new behaviour.

---

## Parameters

Fill these in before starting:

| Name | Description |
|------|-------------|
| `PROJECT_DIR` | The project directory holding `.raglit/config.json` (the path named in the refusal, minus `/.raglit/config.json`). |
| `INDEX` | The name of the new index, e.g. `code` or `docs`. |
| `roots` | The directory or directories `INDEX` scans, relative to `PROJECT_DIR` (typically `["."]` for the whole project, or a named subdirectory). |
| `include` | Globs a file must match to be selected, e.g. `["*.go", "*.md"]` for a code tree. |
| `ignore` | Extra globs to drop, unioned with the project-level and built-in ignore. |

---

## Step 0 — Locate the project and confirm the refusal

The refusal names the config path. Confirm that path has no `indexes` key:

```bash
cd PROJECT_DIR
grep -q '"indexes"' .raglit/config.json || echo "no indexes block"
```

If the grep finds an `indexes` key, this runbook is not the fix — the
refusal came from something else; stop and investigate. Preserve every
other key in `config.json` (`project`, model settings, and so on): this
edit adds one key and touches nothing else.

---

## Step 1 — Add the `indexes` block

Add an `indexes` entry modelled on the shape used in this repo's local
`.raglit/config.json` (gitignored, so read it on this machine if present):

```json
"indexes": {
  "code": {
    "roots":   [ "." ],
    "include": [ "*.go", "*.md" ],
    "ignore":  [ "*_test.go" ]
  }
}
```

Rules for filling it in:

- A `root` is either a bare path string (`"."` above) or an object
  `{"path": "./docs", "include": [...], "ignore": [...]}`. A root's
  `include` overrides the index's; a root's `ignore` is unioned with the
  index's and the project's.
- `include`/`ignore` follow the corpus: a code tree wants
  `["*.go", "*.md"]` (plus `*_test.go` in `ignore` if tests should be
  excluded); a document corpus wants `["*.pdf", "*.md", "*.eml",
  "*.mbox"]`-style includes.
- The built-in ignore always applies regardless: dot-entries,
  `node_modules`, `vendor`, and raglit's own `*.raglit-transcription.md`
  / `*.raglit-regions.json` sidecars are never selected.
- A minimal valid index is just a name plus one `roots` entry; `include`
  and `ignore` only narrow it.
- Leave `watch` as-is. Adding `watch: true` here is not part of this fix
  (see Step 3).

Validate the JSON parses before running anything:

```bash
python3 -m json.tool .raglit/config.json > /dev/null && echo ok
```

---

## Step 2 — Verify with a dry run (before touching the daemon)

```bash
cd PROJECT_DIR
raglit sync --dry-run
```

This lists, per index, the files the new roots select and changes
nothing. Expect one header per index, e.g.:

```
index "code": 2 file(s)
   PROJECT_DIR/main.go
   PROJECT_DIR/README.md
```

Confirm the list is what you expect: not empty, and not over-broad (no
generated output, vendored trees, or file kinds you did not intend). If
it is wrong, fix `roots`/`include`/`ignore` and re-run the dry run — do
not proceed to the real sync.

---

## Step 3 — Run the real sync

```bash
cd PROJECT_DIR
raglit sync
```

This enqueues the selected files; the daemon drains the queue in the
background. Expect a per-index line plus a summary:

```
index "code": queued 2, current 0, removed 0, failed 0, skipped 0
queued 2 file(s), removed 0 document(s) across 1 index(es) — the daemon drains the queue in the background.
```

Verify the counts against the dry run: `queued` should equal the dry
run's file count, and `failed` should be 0. Re-running `raglit sync`
after the queue has drained should report `queued 0, current N` — the
second run counts the files already ingested instead of re-queuing
them.

If the config already has `watch: true`, this first `sync` also
registers the home with the daemon, which then re-ingests on change.
That registration is a consequence of the existing setting, not
something this runbook adds.

---

## What went wrong and why the order matters

| Symptom | Cause |
|---------|-------|
| `config has no "indexes"` after the edit | The edit went to a different project's config, or the JSON did not parse and the old file is still in place. Re-check Step 0 against the path in the refusal. |
| Dry run lists nothing | `roots` points at the wrong directory, or `include` matches nothing under it. Fix the globs and re-run the dry run. |
| Dry run lists far too much | `include` is missing or too broad; built-in ignore still drops dot-entries and vendor trees, but nothing else. Narrow `include` before the real sync. |
| Real sync reports `queued 0` on the first run | The dry run and the real sync selected different sets — usually a config edit between them. Re-run the dry run and compare. |
| Second sync still queues instead of reporting `current` | The queue has not drained yet: `current` counts files already ingested, not files merely queued. Wait for the drain, then re-run. |

---

## Code references

| Claim | Location |
|-------|----------|
| `runSync` refuses when `len(cfg.Indexes) == 0` | `cmd/raglit/sync.go:55` |
| Dry run prints `index %q: %d file(s)` and changes nothing | `cmd/raglit/sync.go:75` |
| Real sync POSTs `/api/sync`, then prints `queued %d file(s), removed %d document(s) across %d index(es)` | `cmd/raglit/sync.go:89`, `cmd/raglit/sync.go:106` |
| `watch: true` registers the home via `/api/watch` after a real sync | `cmd/raglit/sync.go:111` |
| `PlanSources` resolves each index's roots to concrete files | `sources.go:106` |
| `Config.Indexes`, `IndexConfig`, `Root` (bare string or `{path, include, ignore}`) | `config.go:222`, `config.go:335`, `config.go:376` |
| Built-in ignore: dot-entries, `node_modules`, `vendor`, raglit sidecars | `sources.go:33` |
| Automated proof: dry run, first sync, drained second sync, no-indexes refusal | `cmd/raglit/sync_test.go` (`TestSync_HonoursIndexesBlock`, `TestSync_NoIndexesRefused`) |
