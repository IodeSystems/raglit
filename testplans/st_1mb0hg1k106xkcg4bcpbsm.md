# Test plan: st_1mb0hg1k106xkcg4bcpbsm

Piece 1 document exists and names all five F40 specs plus the brief-omitted settled node; the raglit tree is still undelivered (no allowlist/role field in AuthConfig, in-memory-only session store, unconditional iss#sub grant in the OIDC callback), so reconciling claim state — not code — is the correct scope.

```sh inputs=docs/design/2026-12-29-f40-spec-claim-reconciliation.md,config.go,cmd/raglit/authsession.go,cmd/raglit/authweb.go
set -e
test -s docs/design/2026-12-29-f40-spec-claim-reconciliation.md
grep -q 'sp_1m7fptf476vjfv8yq6npxg' docs/design/2026-12-29-f40-spec-claim-reconciliation.md
grep -q 'sp_1m7fptf470rd51bmk9hd0m' docs/design/2026-12-29-f40-spec-claim-reconciliation.md
grep -q 'st_1m7frvr241g6ay5nn298df' docs/design/2026-12-29-f40-spec-claim-reconciliation.md
# Undelivered: AuthConfig has no allowlist/role field (fields are Issuer/Audience/Admin/ClientID/RedirectURL/TokenCommand)
! sed -n '/^type AuthConfig struct/,/^}/p' config.go | grep -qi 'allowlist\|role'
# Sessions are in-memory only: no session file read/write in authsession.go
! grep -q 'sessions\.json' cmd/raglit/authsession.go
grep -q 'map\[string\]session' cmd/raglit/authsession.go
# OIDC callback grants iss#sub unconditionally
grep -q 'l.store.start(w, idt.Issuer+"#"+idt.Subject)' cmd/raglit/authweb.go
echo F40-UNDERDELIVERED-AND-DOC-PRESENT
```

The reopening refusal was `TestBusy_RemoveWhileWritersCommit` exceeding the 2m per-test budget under landing load without declaring itself long. It now declares itself directly in its body (`testlong.Declare` with literal reason/unit, `Total(2)`, `Step(1)` per store subtest), so the runner sees the `aw4-long-test` and `aw4-progress` markers and the test still passes.

```sh inputs=busy_test.go,internal/testlong/testlong.go
set -e
go test . -run '^TestBusy_RemoveWhileWritersCommit$' -v -count=1 -timeout 300s 2>&1 | tee /tmp/busy_long.log
grep -q 'aw4-long-test {"reason":"200 removals per store while two writers commit continuously","unit":"stores"}' /tmp/busy_long.log
grep -q 'aw4-progress {"n":2,"total":2,"unit":"stores"}' /tmp/busy_long.log
grep -q '^--- PASS: TestBusy_RemoveWhileWritersCommit ' /tmp/busy_long.log
echo BUSY-TEST-DECLARED-LONG-AND-PASSES
```
