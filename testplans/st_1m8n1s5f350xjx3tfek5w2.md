# Test plan: st_1m8n1s5f350xjx3tfek5w2

# F9 explain/analyze: re-verification for feature.attest

F9 (Ingest explain and analyze) has 11 specs; 10 of them (the `sp_1m2chc3eb*`
ids below) carry no `feature.attested` event. The explain/analyze work is
already on base and the six relevant test functions exist and pass. This plan
re-verifies that on the current tree and records the spec-to-test mapping a
reviewer needs to call `feature.attest` for each of the 10 specs.

The prior research subtask (st_1m8ex5d7x6ap9dgs0788jf) produced this mapping
and its test plan PASSED on base; this plan reuses it after re-running the
tests here.

## Spec-to-test mapping (for the reviewer's feature.attest)

| Spec id | Spec (abbreviated) | Test(s) to attest |
|---|---|---|
| sp_1m2chc3eb0sdffe6qy60t3 | explain writes nothing (no index entry/fragment/job/stage/idq) | `TestExplain_WritesNothing` |
| sp_1m2chc3eb1wfds9n97brzh | explain reports the lane (light vs heavy) | `TestExplain_WritesNothing` |
| sp_1m2chc3eb8cyv8p2ydve3v | explain reports fragmenter + resolved window/stride/floor | `TestExplain_WritesNothing` |
| sp_1m2chc3eb0s7taya6pddpy | explain reports embedder configured / identity queued | `TestExplain_WritesNothing` |
| sp_1m2chc3eb0zrd7xkv53w56 | explain reports index, namespace, document identity | `TestExplain_WritesNothing` |
| sp_1m2chc3ebepbdxqb7at2nx | existing identity + hash short-circuit | `TestExplain_HashShortCircuits` |
| sp_1m2chc3eb06zgz3p43m0wg | analyze dumps fragments as stored (text/ord/page/page_spans/origin) | `TestAnalyze_DumpsFragmentsAsStored` |
| sp_1m2chc3eb5sjvas8z77cgz | analyze reports identity caption/summary + origin='identity' fragment | `TestAnalyze_DumpsFragmentsAsStored` |
| sp_1m2chc3ebep85wt3d3nh4b | explain and analyze are the same command, boolean params | `TestServeClient_IngestExplainAndAnalyze` |
| sp_1m2chc3eba2pf19e7zmn77 | default ingest unchanged (regression) | `TestGatDaemon_IngestExplainWritesNothing`, `TestGatDaemon_IngestAnalyzeReadsAsStored` |

Excluded: `sp_1m2chc3eb3nr1dxca126ew` (KindDecider label) — live claimant
st_1m8eppbsb1dz9g2ray623q; its reviewer attests it on the normal path.

Notes for the reviewer:
- `TestExplain_WritesNothing` is the primary evidence for specs 1-5: it
  builds a report and asserts the store is byte-identical before/after
  (docs, fragments, jobs, job_stages, identity_jobs all unchanged), and that
  the report is complete (Kind, Lane, Fragmenter, DocIdentity, DocExists set).
- `TestExplain_HashShortCircuits` asserts `DocExists` and
  `HashShortCircuits` when the stored hash matches the source file.
- `TestAnalyze_DumpsFragmentsAsStored` asserts fragments' stored
  page/ord/text, the surfaced identity Name/Summary, and that the
  `origin='identity'` fragment is identified at page 0 / ord 0.
- `TestServeClient_IngestExplainAndAnalyze` exercises explain and analyze as
  boolean params on the create/ingest path.
- `TestGatDaemon_IngestExplainWritesNothing` and
  `TestGatDaemon_IngestAnalyzeReadsAsStored` guard that the default ingest
  path is unchanged.

```sh produces=f9_tests.log inputs=explain_analyze_test.go,cmd/raglit/httpd_test.go,cmd/raglit/serveclient_test.go,explain.go
set -e
OUT="${OUT:-/tmp}"

echo "=== F9 explain/analyze: re-verification on base ==="

# 1. Confirm the six test functions exist in the expected files.
echo "-- test functions present --"
grep -q 'func TestExplain_WritesNothing' explain_analyze_test.go
grep -q 'func TestExplain_HashShortCircuits' explain_analyze_test.go
grep -q 'func TestAnalyze_DumpsFragmentsAsStored' explain_analyze_test.go
grep -q 'func TestGatDaemon_IngestExplainWritesNothing' cmd/raglit/httpd_test.go
grep -q 'func TestGatDaemon_IngestAnalyzeReadsAsStored' cmd/raglit/httpd_test.go
grep -q 'func TestServeClient_IngestExplainAndAnalyze' cmd/raglit/serveclient_test.go
echo "All six test functions present."

# 2. Run the six F9 explain/analyze tests.
echo "-- running the six tests --"
go test -run 'TestExplain_WritesNothing|TestExplain_HashShortCircuits|TestAnalyze_DumpsFragmentsAsStored|TestServeClient_IngestExplainAndAnalyze|TestGatDaemon_IngestExplainWritesNothing|TestGatDaemon_IngestAnalyzeReadsAsStored' -count=1 -v . ./cmd/raglit/ > "$OUT/f9_tests.log" 2>&1
tail -30 "$OUT/f9_tests.log"
echo "All six F9 explain/analyze tests pass on base."

# 3. Confirm the ExplainReport carries the fields the 10 specs promise.
echo "-- ExplainReport fields --"
for f in Lane Fragmenter FragmenterNote EmbedderConfigured IdentityQueued Index DocIdentity DocExists HashShortCircuits; do
  grep -q "\b$f\b" explain.go || { echo "MISSING field $f"; exit 1; }
done
echo "ExplainReport carries all promised fields."
```
