# Test plan: st_1m8g8ad3n0ckw91tg7mwr4

## The comment now states what the server does

The facet comment in `SearchPane` used to say the server binds the facet params
"once the endpoint subtask lands". The endpoint landed: `cmd/raglit/httpd.go`
binds `fkind`, `frole`, `fcontent`, `ftype` and `forigin`, and
`TestSearchFacetParamNarrowsHits` proves `fkind=guide` narrows the hits. So the
comment is now present tense, matching `web/src/router.tsx`, which already said
it that way.

The block checks the wording against the code it talks about, not just
rewrites it: the anticipation clause is gone from the source, the comment now
reads present tense, and the five bindings it describes exist in the daemon.

A comment carries no behaviour, so there is no test to ship for the tense
itself; `cmd/raglit` passing (294 tests) is the regression check on the tree.

```sh produces=out.log
{
  echo "== 1. the stale anticipation clause is gone from the source =="
  # Scoped to the source, not the plan prose that quotes the old wording.
  if grep -rn --exclude-dir=node_modules --exclude-dir=.git --exclude-dir=testplans "subtask lands" web cmd internal docs 2>/dev/null ; then
    echo "FAIL: an anticipation-tense 'subtask lands' comment is still present"
    exit 1
  fi
  echo "no matches — clean"

  echo
  echo "== 2. the facet comment at web/src/panes/Search.tsx now says it in the present tense =="
  grep -n -B2 -A1 "facet values selected in the URL" web/src/panes/Search.tsx

  echo
  echo "== 3. what makes the present tense true: the daemon binds the five facet params =="
  grep -n 'query:"f' cmd/raglit/httpd.go

  echo
  echo "== 4. and the narrowing is exercised at the HTTP level =="
  grep -n "fkind=guide" cmd/raglit/httpd_test.go

  echo
  echo "== 5. the touched file still typechecks =="
  if [ -f web/node_modules/.package-lock.json ]; then
    (cd web && npx tsc -b --noEmit) && echo "typecheck ok"
  else
    echo "node_modules absent — skipped; the edit is inside a // comment"
  fi
} > "$OUT/out.log" 2>&1
status=$?
cat "$OUT/out.log"
exit $status
```
