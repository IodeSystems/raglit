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
