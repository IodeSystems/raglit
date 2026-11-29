# Test plan: st_1m89sa97xd7d70pf5eyvmz

F71 composition tests: per-index embed model is used for search queries, and an index without embed_model keeps the project default.

```sh produces=out.log inputs=embedmodelfor_test.go,registry.go
set -o pipefail
go test -v -run 'TestSearchUsesPerIndexEmbedModel|TestSearchKeepsProjectDefaultEmbedModel' . > "$OUT/out.log" 2>&1
grep -E -- '--- (PASS|FAIL):|^(ok|FAIL)' "$OUT/out.log"
```

F71 composition tests pass: per-index embed model is used for search queries, and an index without embed_model keeps the project default.

```sh produces=out.log inputs=embedmodelfor_test.go,registry.go
go test -v -run 'TestSearchUsesPerIndexEmbedModel|TestSearchKeepsProjectDefaultEmbedModel' . > "$OUT/out.log" 2>&1
```
