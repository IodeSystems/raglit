# Test plan: st_1mb1nndp5a2czv387w5sww

Add `rehype-highlight` as a real dependency of web/ and regenerate `web/package-lock.json` with npm (no hand-editing of the lockfile).

```sh inputs=web/package.json,web/package-lock.json
set -o pipefail
cd web && npm install --no-audit --no-fund rehype-highlight 2>&1 | tail -5
grep -n rehype-highlight package.json
node -e "const l=require('./package-lock.json'); console.log('lock rehype-highlight:', !!(l.packages && l.packages['node_modules/rehype-highlight']))"
```

Run the two new Transcript specs under the throwaway harness used for Dashboard (vitest, Testing Library and jsdom installed `--no-save`, minimal jsdom vitest config with the react plugin), then remove the generated config so the committed tree keeps only the real dependency, the component, the stylesheet and the test file.

```sh
set -o pipefail
cd web && npm i --no-save --no-audit --no-fund vitest @testing-library/react jsdom 2>&1 | tail -3
cat > vitest.config.testplan.ts <<'EOF'
import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";

export default defineConfig({
  plugins: [react()],
  test: {
    environment: "jsdom",
    globals: false,
  },
});
EOF
npx vitest run --config vitest.config.testplan.ts src/panes/Transcript.test.tsx 2>&1 | tail -30
status=$?
rm -f vitest.config.testplan.ts
exit $status
```

Discrimination check: temporarily remove the `rehypePlugins` line, run the new tests (they must fail — in particular the declared-language test), then restore Transcript.tsx byte-for-byte from backup and confirm the plugin is back. The block passes only if vitest failed without the plugin.

```sh
set -o pipefail
cd web && npm i --no-save --no-audit --no-fund vitest @testing-library/react jsdom 2>&1 | tail -1
cat > vitest.config.testplan.ts <<'EOF'
import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";
export default defineConfig({ plugins: [react()], test: { environment: "jsdom", globals: false } });
EOF
cp src/panes/Transcript.tsx /tmp/Transcript.tsx.bak
sed -i '/rehypePlugins/d' src/panes/Transcript.tsx
npx vitest run --config vitest.config.testplan.ts src/panes/Transcript.test.tsx 2>&1 | tail -15
status=$?
cp /tmp/Transcript.tsx.bak src/panes/Transcript.tsx
rm -f vitest.config.testplan.ts /tmp/Transcript.tsx.bak
grep -n rehypePlugins src/panes/Transcript.tsx
test $status -ne 0
```

Clean install from the regenerated lockfile, then typecheck and bundle. On the untouched baseline `tsc` already fails on Search.tsx and on Dashboard.test.tsx (TS2307 for vitest / @testing-library/react, which are throwaway-harness installs, not package.json dependencies). The block asserts this change adds no errors outside that baseline — no errors in Transcript.tsx or styles, and none in any other non-test file — then bundles with `vite build` directly (the `build` script's `tsc -b` step stops on the pre-existing errors) and restores `web/dist` placeholders.

```sh
set -o pipefail
cd web && npm ci 2>&1 | tail -1
out=$(npm run typecheck 2>&1); echo "typecheck exit: $?"
printf '%s\n' "$out" | grep -oE '^src/[^(:]+:[0-9]+: error TS[0-9]+' | sed 's/:[0-9]*: error TS[0-9]*//' | sort | uniq -c
if printf '%s\n' "$out" | grep -E '^src/panes/Transcript\.tsx|^src/styles'; then echo "typecheck errors in non-test files of this change"; exit 1; fi
if printf '%s\n' "$out" | grep -E '^src/' | grep -vE '^src/panes/Search\.tsx|^src/panes/.*\.test\.tsx'; then echo "typecheck errors outside baseline Search.tsx and *.test.tsx"; exit 1; fi
echo "typecheck errors confined to baseline: Search.tsx and *.test.tsx (vitest/Testing Library not in package.json)"
npx vite build 2>&1 | tail -8
git clean -fd dist
git checkout -- dist
test -z "$(git status --porcelain -- dist)"
```

Clean the `vite build` output from the typecheck block out of `web/dist` (untracked build assets only; the tracked placeholders are restored) so the committed tree keeps only the five declared files plus the test plan.

```sh
cd web && git clean -fd dist
git checkout -- dist
git status --porcelain -- dist
test -z "$(git status --porcelain -- dist)"
```

Fix the lockfile registry: the environment's default npm registry is a local mirror, so the four new packages were recorded with `127.0.0.1:4873` resolved URLs. Regenerate the lockfile against the official registry (`--package-lock-only`, so nothing is hand-edited), assert no local-registry URLs remain, and prove `npm ci` still installs from it.

```sh
set -o pipefail
cd web && npm install --package-lock-only --no-audit --no-fund --registry https://registry.npmjs.org/ rehype-highlight 2>&1 | tail -3
grep -c '127.0.0.1:4873' package-lock.json || echo "no local-registry URLs in lockfile"
grep -A2 '"node_modules/rehype-highlight"' package-lock.json | head -3
npm ci 2>&1 | tail -1
node -e "const l=require('./package-lock.json'); console.log('rehype-highlight in lock:', !!(l.packages && l.packages['node_modules/rehype-highlight']))"
```

After rewriting the three remaining mirror `resolved` URLs to registry.npmjs.org (same tarballs and integrity hashes), assert no local-registry URLs remain and that `npm ci` installs cleanly from the final lockfile.

```sh
set -o pipefail
cd web
if grep -q '127.0.0.1:4873' package-lock.json; then echo "local-registry URLs remain"; exit 1; fi
npm ci 2>&1 | tail -2
node -e "const l=require('./package-lock.json'); console.log('rehype-highlight in lock:', !!(l.packages && l.packages['node_modules/rehype-highlight']))"
```
