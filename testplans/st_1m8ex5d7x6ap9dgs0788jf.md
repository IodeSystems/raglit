# Test plan: st_1m8ex5d7x6ap9dgs0788jf

# F9 explain/analyze suite: verification on base

F9's explain/analyze work landed on base. The 10 hardenable specs (sp_1m2chc3eb*)
were judged and closed but none carries a `feature.attested` event. This block
verifies the six relevant test functions exist and pass on the current tree
(which mirrors base — this branch has 0 own commits).

## Spec-to-test mapping (for the reviewer)

| Spec id | Spec (abbreviated) | Primary test | Composition |
|---|---|---|---|
| sp_1m2chc3eb0sdffe6qy60t3 | explain writes nothing | `TestExplain_WritesNothing` | `TestGatDaemon_IngestExplainWritesNothing` |
| sp_1m2chc3eb1wfds9n97brzh | explain reports the lane | `TestExplain_WritesNothing` | |
| sp_1m2chc3eb8cyv8p2ydve3v | explain reports fragmenter + params | `TestExplain_WritesNothing` | |
| sp_1m2chc3eb0s7taya6pddpy | explain reports embedder/identity | `TestExplain_WritesNothing` | |
| sp_1m2chc3eb0zrd7xkv53w56 | explain reports index/namespace/identity | `TestExplain_WritesNothing` | |
| sp_1m2chc3ebepbdxqb7at2nx | existing identity + hash short-circuit | `TestExplain_HashShortCircuits` | |
| sp_1m2chc3eb06zgz3p43m0wg | analyze dumps fragments as stored | `TestAnalyze_DumpsFragmentsAsStored` | `TestGatDaemon_IngestAnalyzeReadsAsStored` |
| sp_1m2chc3eb5sjvas8z77cgz | analyze reports identity caption/summary | `TestAnalyze_DumpsFragmentsAsStored` | |
| sp_1m2chc3ebep85wt3d3nh4b | same command, boolean params | `TestServeClient_IngestExplainAndAnalyze` | |
| sp_1m2chc3eba2pf19e7zmn77 | default ingest unchanged | `TestGatDaemon_IngestExplainWritesNothing` + `TestGatDaemon_IngestAnalyzeReadsAsStored` | full suite as regression |

Excluded: sp_1m2chc3eb3nr1dxca126ew (live claimant st_1m8eppbsb1dz9g2ray623q).

```sh produces=f9_tests.log inputs=explain_analyze_test.go,cmd/raglit/httpd_test.go,cmd/raglit/serveclient_test.go
set -e
OUT="${OUT:-/tmp}"

# Confirm the six test functions exist in the expected files.
echo "Checking test functions exist..."
grep -q 'func TestExplain_WritesNothing' explain_analyze_test.go
grep -q 'func TestExplain_HashShortCircuits' explain_analyze_test.go
grep -q 'func TestAnalyze_DumpsFragmentsAsStored' explain_analyze_test.go
grep -q 'func TestGatDaemon_IngestExplainWritesNothing' cmd/raglit/httpd_test.go
grep -q 'func TestGatDaemon_IngestAnalyzeReadsAsStored' cmd/raglit/httpd_test.go
grep -q 'func TestServeClient_IngestExplainAndAnalyze' cmd/raglit/serveclient_test.go
echo "All six test functions present."

# Run the six F9 explain/analyze tests.
echo "Running F9 explain/analyze tests..."
go test -run 'TestExplain_WritesNothing|TestExplain_HashShortCircuits|TestAnalyze_DumpsFragmentsAsStored|TestServeClient_IngestExplainAndAnalyze|TestGatDaemon_IngestExplainWritesNothing|TestGatDaemon_IngestAnalyzeReadsAsStored' -count=1 -v . ./cmd/raglit/ > "$OUT/f9_tests.log" 2>&1
echo "Test output:"
tail -20 "$OUT/f9_tests.log"
echo ""
echo "Result: all F9 explain/analyze tests pass on base."
```
