# Test plan: st_1mb1kwkyd0bhheersf6nqn

Web typecheck for the new bulkRetryJobs/bulkDeleteJobs api.ts functions and the Retry failed / Clear done controls in Activity.tsx.

```sh inputs=web/src/api.ts,web/src/panes/Activity.tsx,web/package.json
cd web && npm ci && npm run typecheck
```

Confirm the touched files themselves are type-clean; remaining typecheck failures are in untouched files (pre-existing at base: Dashboard.test.tsx imports vitest, absent from base web/package.json).

```sh inputs=web/src/api.ts,web/src/panes/Activity.tsx
cd web && npm run typecheck 2>&1 | grep -E 'src/(api\.ts|panes/Activity\.tsx)'; rc=${PIPESTATUS[1]}; echo "grep rc=$rc (1 means no errors in touched files)"; test "$rc" -eq 1
```
