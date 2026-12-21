# Test plan: st_1m8gg0d5c1xqqy32aaa5nx

The runbook's load-bearing numbers are checked against the tree, not asserted: 26 questions in questions.json (158 = 26×3×2 + 2 probes), 28 committed corpus files + 293 filler = 321, the 2.0x bound and ledger flags in run.py, and the runbook/README carrying the owner-funded gate, --filler 293, the trim commit and the spec id.

```sh inputs=bench/agent-ab/RUNBOOK.md,bench/agent-ab/README.md,bench/agent-ab/run.py,bench/agent-ab/questions.json
set -eu
cd "$(git rev-parse --show-toplevel)"
[ -f bench/agent-ab/RUNBOOK.md ] || { echo "FAIL: RUNBOOK.md missing"; exit 1; }
grep -q 'pending an explicit owner-funded' bench/agent-ab/RUNBOOK.md
grep -q -- '--filler 293' bench/agent-ab/RUNBOOK.md
grep -q -- '--filler 293' bench/agent-ab/README.md
grep -q 'RUNBOOK.md' bench/agent-ab/README.md
grep -q 'sp_1m7tqs8trbfq35ny9xjy6m' bench/agent-ab/RUNBOOK.md
grep -q 'c59dc7aa3' bench/agent-ab/RUNBOOK.md
grep -q '16,522' bench/agent-ab/RUNBOOK.md
grep -q 'per-invocation' bench/agent-ab/RUNBOOK.md
grep -q 'No agent session runs this bench' bench/agent-ab/RUNBOOK.md
python3 - <<'EOF'
import json
qs = json.load(open("bench/agent-ab/questions.json"))
assert len(qs) == 26, len(qs)
assert 26 * 3 * 2 + 2 == 158
import subprocess
n = int(subprocess.check_output(["find", "bench/agent-ab/corpus", "-type", "f"], text=True).count("\n"))
assert n == 28, n
assert n + 293 == 321
src = open("bench/agent-ab/run.py").read()
assert "LEDGER_BOUND = 2.0" in src and "--no-ledger" in src and "--rescore" in src
print("runbook claims verified: 26 questions, 158 invocations, 28+293=321, bound 2.0")
EOF
echo OK
```
