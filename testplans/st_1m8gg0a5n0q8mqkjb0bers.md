# Test plan: mocked bench/agent-ab run (st_1m8gg0a5n0q8mqkjb0bers)

End-to-end harness proof with no paid calls: a local mock
OpenAI-compatible `/v1/embeddings` endpoint (`mockembed.py`, deterministic
hash vectors) and a fake `claude` on PATH (`mockclaude.py`, recorded-shaped
stream-json keyed by question) run `bench/agent-ab/run.py` against the
committed fixture corpus (`--filler 0`, `--reps 1`, a `--only` subset,
`--no-ledger` so no mock row pollutes the real ledger). Asserts exit 0,
both arms in `results.jsonl`, `summary.md` per-arm rows, and that the
per-arm mean `tool_result_chars` recomputed from `results.jsonl` matches
`summary.md`. Canned answers/tool results prove the harness and
accounting only -- not the 2.0x trim bound at 321 files.

## Block 1: mocked end-to-end run on the fixture corpus

```sh inputs=bench/agent-ab/run.py,bench/agent-ab/mockembed.py,bench/agent-ab/mockclaude.py,bench/agent-ab/questions.json,bench/raglitd.py
set -u
cd "$(git rev-parse --show-toplevel)"
OUT=$(mktemp -d)
echo "out: $OUT"
rm -f bench/agent-ab/ledger.jsonl
go build -o "$OUT/raglit" ./cmd/raglit || { echo "FAIL: raglit build"; exit 1; }
python3 bench/agent-ab/mockembed.py --port 0 --ready-file "$OUT/embed.url" > "$OUT/embed.log" 2>&1 &
EMBED_PID=$!
trap 'kill $EMBED_PID 2>/dev/null || true' EXIT
for _ in $(seq 1 50); do [ -s "$OUT/embed.url" ] && break; sleep 0.1; done
[ -s "$OUT/embed.url" ] || { echo "FAIL: mockembed did not start"; cat "$OUT/embed.log"; exit 1; }
EMBED_URL=$(cat "$OUT/embed.url")
echo "mockembed: $EMBED_URL"
mkdir -p "$OUT/bin"
# Symlink, not copy: mockclaude.py resolves questions.json next to itself.
# chmod follows the symlink: a non-executable fake is skipped by execvp,
# silently falling through to a real claude on PATH.
ln -s "$PWD/bench/agent-ab/mockclaude.py" "$OUT/bin/claude"
chmod +x "$OUT/bin/claude"
[ -x "$OUT/bin/claude" ] || { echo "FAIL: fake claude not executable"; exit 1; }
PATH="$OUT/bin:$PATH" command -v claude
rc=0
PATH="$OUT/bin:$PATH" python3 bench/agent-ab/run.py --out "$OUT/ab" \
  --raglit "$OUT/raglit" --llm-url "$EMBED_URL" --model haiku --reps 1 \
  --filler 0 --only vesting,api-limit,sessions-now,leave-current \
  --no-ledger > "$OUT/run.log" 2>&1 || rc=$?
echo "run.py exit: $rc"
tail -30 "$OUT/run.log"
[ "$rc" -eq 0 ] || { echo "FAIL: mocked run exited $rc"; exit 1; }
[ -f "$OUT/ab/results.jsonl" ] || { echo "FAIL: no results.jsonl"; exit 1; }
[ -f "$OUT/ab/summary.md" ] || { echo "FAIL: no summary.md"; exit 1; }
[ ! -e bench/agent-ab/ledger.jsonl ] || { echo "FAIL: --no-ledger wrote ledger.jsonl"; exit 1; }
echo "no ledger row written"
python3 - "$OUT/ab" <<'EOF'
import json, statistics, sys
from pathlib import Path
out = Path(sys.argv[1])
rows = [json.loads(l) for l in (out / "results.jsonl").read_text().splitlines()]
assert len(rows) == 8, f"expected 8 rows (4 questions x 2 arms), got {len(rows)}"
for arm in ("grep", "raglit"):
    arm_rows = [r for r in rows if r["arm"] == arm]
    assert len(arm_rows) == 4, (arm, len(arm_rows))
    assert all(r["ok"] and r["correct"] for r in arm_rows), arm_rows
    assert all(r["tool_result_chars"] > 0 for r in arm_rows), arm_rows
assert len(list((out / "raw").glob("*.jsonl"))) == 10, "expected 8 runs + 2 probes"
meta = json.loads((out / "meta.json").read_text())
assert meta["probes"] == {"grep": 1200, "raglit": 3400}, meta["probes"]
summary = (out / "summary.md").read_text()
for qid in ("vesting", "api-limit", "sessions-now", "leave-current"):
    assert f"| {qid} |" in summary, f"missing per-question row {qid}"
for arm in ("grep", "raglit"):
    line = next(l for l in summary.splitlines() if l.startswith(f"| all | {arm} |"))
    fields = [f.strip() for f in line.split("|")]
    # fields: '', set, arm, correct, input, output, turns, tool calls,
    #         tool_result_chars, cost, wall, ''
    assert fields[3] == "4/4", line
    recomputed = statistics.mean(r["tool_result_chars"] for r in rows
                                 if r["arm"] == arm and r["ok"])
    recorded = float(fields[8].replace(",", ""))
    assert abs(recorded - recomputed) < 0.51, (arm, recorded, recomputed)
    print(f"{arm}: summary tool_result_chars {recorded} == recomputed {recomputed}")
print("mocked run assertions ok")
EOF
```
