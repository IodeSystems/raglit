# Test plan: st_1mb1rdzna6bqwkx11qwwhb

The landing refusal was three cmd/raglit tests exceeding the 2m per-test budget under landing load without declaring themselves long (they pass on main, taking 71s for TestServiceLoginAdmin_Print alone under load). Each now declares itself directly in its body with testlong.Declare (literal reason/unit), Total, and Step per phase, so the runner sees the aw4-long-test and aw4-progress markers and the tests still pass.

```sh inputs=cmd/raglit/tagsapi_test.go,cmd/raglit/service_login_test.go,cmd/raglit/mcphttp_test.go,internal/testlong/testlong.go
set -e
cd cmd/raglit
go test . -run '^(TestMergeTagsRoute_TrailFirst_RecordsBeforeApply|TestServiceLoginAdmin_Print|TestMCPHTTP_CreateUploadForgetDrop)$' -v -count=1 -timeout 600s 2>&1 | tee /tmp/long_decl.log
grep -q 'aw4-long-test {"reason":"builds a tagged corpus daemon and blocks a merge on the SQLite write lock","unit":"phases"}' /tmp/long_decl.log
grep -q 'aw4-progress {"n":3,"total":3,"unit":"phases"}' /tmp/long_decl.log
grep -q 'aw4-long-test {"reason":"builds an OIDC auth test daemon and serves a login URL","unit":"phases"}' /tmp/long_decl.log
grep -q 'aw4-progress {"n":3,"total":3,"unit":"phases"}' /tmp/long_decl.log
grep -q 'aw4-long-test {"reason":"starts an MCP test daemon and drives a create/upload/drop lifecycle","unit":"phases"}' /tmp/long_decl.log
grep -q 'aw4-progress {"n":4,"total":4,"unit":"phases"}' /tmp/long_decl.log
grep -q '^--- PASS: TestMergeTagsRoute_TrailFirst_RecordsBeforeApply ' /tmp/long_decl.log
grep -q '^--- PASS: TestServiceLoginAdmin_Print ' /tmp/long_decl.log
grep -q '^--- PASS: TestMCPHTTP_CreateUploadForgetDrop ' /tmp/long_decl.log
echo LONG-DECLARATIONS-EMIT-AND-TESTS-PASS
```

Changed test files are gofmt -s clean.

```sh inputs=cmd/raglit/mcphttp_test.go,cmd/raglit/service_login_test.go,cmd/raglit/tagsapi_test.go
set -e
out=$(gofmt -s -l cmd/raglit/mcphttp_test.go cmd/raglit/service_login_test.go cmd/raglit/tagsapi_test.go)
test -z "$out" || { echo "unformatted: $out"; exit 1; }
echo GOFMT-CLEAN
```
