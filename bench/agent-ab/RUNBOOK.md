# Live run: bench/agent-ab (F56 proof)

This is the runbook for the one measurement that proves or refutes the F56
bench-arm promise (`sp_1m7tqs8trbfq35ny9xjy6m`): at the 321-file corpus, the
raglit arm's mean `tool_result_chars` is at most 2x the grep arm's, with the
raglit arm's correctness unchanged.

## Status: not run — pending an explicit owner-funded update

**No agent session runs this bench.** It needs a live OpenAI-compatible
embeddings endpoint and a real, paid `claude -p` model, neither of which a
dispatched session has. The live run is pending an explicit owner-funded
staging/production update: an owner approves the spend, then a human operator
runs the commands below and records the result. Until then there is no
`results.jsonl` / `summary.md` for the live run and no ledger row to attest
to — the mocked run in `README.md` must not be attested as proof of the
spec, because its canned answers and tool-result sizes say nothing about a
real model's retrieval or the 2.0x bound.

The surface under test is already landed: the trim is commit `c59dc7aa3`
(`trimSearchHits`, wired into the MCP search handler). This runbook measures
that surface; it does not change code. The ledger infra in `run.py` (the
2.0x bound check and the `ledger.jsonl` row on a real run and on
`--rescore`, `--no-ledger`, and the duplicate guard) is also already landed.

## What the run costs

- 26 questions in `questions.json`, both arms, `--reps 3`: **158 `claude -p`
  invocations** (26 × 3 × 2 arms, plus one no-tool probe per arm).
- `--max-usd 1.0` is a **per-invocation** cap passed to
  `claude --max-budget-usd`, not a cap on the whole run. The owner must
  approve a total budget for all 158 calls; do not read `--max-usd 1.0` as
  "the run costs at most $1.00".
- One embeddings endpoint for the raglit arm's index build: `--llm-url`
  (or `$RAGLIT_LLM_URL`), OpenAI-compatible `/v1/embeddings`, embed model
  `nomic-embed-text` by default (`--embed-model`). Without `--llm-url`,
  `run.py` hard-exits before doing anything.

## Prerequisites

1. Owner approval of the paid model + embeddings spend, recorded before
   the run starts.
2. `claude` CLI installed and authenticated, on `PATH`.
3. A reachable embeddings endpoint (base URL, as `mockembed.py` prints —
   i.e. the server root, not `.../v1/embeddings`).
4. Build the raglit binary from the tree being measured:

       make build          # produces ./raglit in the checkout root

   Record the commit being measured (`git rev-parse HEAD`) in the run notes;
   it should be at or after `c59dc7aa3`.

## The run

Use a fresh `--out` directory outside the repository (the ledger row keys
on the resolved `--out` path, so reusing an old `--out` can be mistaken for
an already-recorded run). Pass `--filler 293` explicitly: the committed
corpus is 28 files, so 28 + 293 = **321**. The default `--filler 300`
would make a 328-file corpus, whose numbers are not comparable with the
pre-trim 321-file baseline (16,522 vs 5,680 chars, ~2.9x) — do not omit
the flag.

    python3 bench/agent-ab/run.py \
      --out /tmp/agent-ab-live-<date> \
      --raglit "$PWD/raglit" \
      --llm-url <real-embed-endpoint> \
      --model haiku --reps 3 --filler 293 --max-usd 1.0

Do **not** pass `--no-ledger` on the live run: the run must append its row
to `bench/agent-ab/ledger.jsonl`. The run ends by writing
`<out>/results.jsonl`, `<out>/summary.md` and `<out>/meta.json`, and by
appending exactly one ledger row. If the ratio is over 2.0x, `run.py`
still writes all of those, then exits nonzero with
`raglit arm's mean tool result size is <ratio>x the grep arm's, over the
2.0x bound`. A nonzero exit here is a result, not a harness failure — the
ledger row is the record of it.

## Reading the result

1. Confirm the corpus in `summary.md` reads `corpus 321 files` and that
   the ledger row has `corpus_files: 321`, `model: "haiku"`,
   `reps: 3`, and per-arm `mean_tool_result_chars`.
2. Take the `| all | raglit |` and `| all | grep |` rows' **tool result
   chars** (mean) columns. The raglit/grep ratio from those two numbers
   must match the ledger row's `ratio`.
3. Read the **correct** columns of the same two rows first: a cheap wrong
   answer is not a saving. Record both arms' correct counts. There is no
   committed pre-trim correctness baseline, so "correctness unchanged" is
   judged on this run — raglit correct count not below the grep arm's on
   the same questions, and a spot check of the raglit answers in
   `results.jsonl` against the scorer's regexes. Report a drop as a
   finding; do not average it away.
4. If you need to re-score without re-running the model, use
   `python3 bench/agent-ab/run.py --rescore --out <dir>`: it re-scores
   from `results.jsonl` and prints `already recorded` without appending a
   second ledger row for the same run. Never re-run the live command
   against the same `--out` to "fix" a number.

## Recording the result

Only after the live run above, an operator records it in the experiment
ledger (`experiment.record`) with exactly these fields:

- **metric**: raglit-vs-grep mean `tool_result_chars` ratio at 321 files
- **baseline**: pre-trim 16,522 / 5,680 ≈ 2.9x (2026-10-25, scratch run)
- **change**: trim commit `c59dc7aa3`
- **result**: the ratio from the ledger row / `summary.md` of the live run
  above, with its `--out` directory and the measured commit
- **verdict**: `kept` if ratio ≤ 2.0x and correctness is unchanged;
  `reverted` (or the promise judged false) if the ratio is still over
  2.0x or correctness dropped

Then `feature.attest` the F56 spec `sp_1m7tqs8trbfq35ny9xjy6m` to that
ledger row / bench result. Attest only a live run's row — never the mock,
and never an over-bound row as proof the promise holds. If the ratio is
over 2.0x, that is a real finding about the trim: record it, leave the
spec unattested as proof, and let the owner decide (re-trim, or amend the
bound). This runbook does not assume the outcome.

## Mocked dry run (optional, no paid calls)

To check the machine, build, `claude`-on-`PATH` and endpoint plumbing
before spending, run the mocked harness from `README.md`:
`mockembed.py` + `mockclaude.py` as `claude`, `--filler 0 --no-ledger`
(plus a `--only` subset). It proves the harness, scoring, `summary.md`
shape and per-arm `tool_result_chars` accounting only. `--no-ledger` keeps
the mock row out of `ledger.jsonl`; do not use a mocked `--out` for the
live run.
