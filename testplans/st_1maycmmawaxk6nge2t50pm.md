# Test plan: st_1maycmmawaxk6nge2t50pm

Landing was refused because cmd/raglit/selfbuild.go was not gofmt-clean. Run gofmt -w on the two files this subtask touches and verify neither is listed by gofmt -l, then run the spec test for the fingerprint primitive.

```sh inputs=cmd/raglit/selfbuild.go,cmd/raglit/selfbuild_test.go
gofmt -w cmd/raglit/selfbuild.go cmd/raglit/selfbuild_test.go
test -z "$(gofmt -l cmd/raglit/selfbuild.go cmd/raglit/selfbuild_test.go)" || { echo "still not gofmt-clean:"; gofmt -l cmd/raglit/selfbuild.go cmd/raglit/selfbuild_test.go; exit 1; }
go test ./cmd/raglit/ -run '^TestTreeFingerprintChangesWithContentNotMtime$' -count=1 -v
```
