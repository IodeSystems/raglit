# Test plan: st_1mb3hpvt44s7gbt8t2f7ay

Baseline: run the spec proof command on the unmodified file to capture the type-aware findings.

```sh produces=out.log inputs=web/src/panes/DocumentList.tsx
ls web/node_modules/.bin/oxlint 2>&1 || echo "NO_OXLINT_BIN"
if [ ! -x web/node_modules/.bin/oxlint ]; then (cd web && npm ci); fi
npx --prefix web oxlint --type-aware web/src/panes/DocumentList.tsx > "$OUT/out.log" 2>&1; ec=$?; echo "oxlint exit: $ec" >> "$OUT/out.log"; cat "$OUT/out.log"; exit $ec
```
