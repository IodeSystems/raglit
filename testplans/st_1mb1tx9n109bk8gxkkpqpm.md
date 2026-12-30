# Test plan: st_1mb1tx9n109bk8gxkkpqpm

Probe the real poly-lsp-mcp v0.5.4 THIRD_PARTY_NOTICES from the module cache: confirm it exists, is MIT (Permission text, no copyleft rule strings), and note a distinctive grammar copyright string for the end-to-end check.

```sh produces=probe.log
{
set -e
d=$(GOWORK=off go list -m -f '{{.Dir}}' github.com/iodesystems/poly-lsp-mcp)
echo "module dir: $d"
ls -l "$d/THIRD_PARTY_NOTICES" "$d/LICENSE"
head -n 60 "$d/THIRD_PARTY_NOTICES"
echo "permission-count: $(grep -c 'Permission is hereby granted' "$d/THIRD_PARTY_NOTICES" || true)"
if grep -iE 'GNU GENERAL PUBLIC LICENSE|Mozilla Public License|GNU LESSER|GNU AFFERO' "$d/THIRD_PARTY_NOTICES"; then echo "COPYLEFT FOUND"; exit 1; fi
echo "no copyleft rule strings found"
grep -m1 -A2 'Copyright.*tree-sitter' "$d/THIRD_PARTY_NOTICES" || grep -m1 'Copyright' "$d/THIRD_PARTY_NOTICES"
} > "$OUT/probe.log" 2>&1
cat "$OUT/probe.log"
```

End-to-end: `GOWORK=off go run ./tools/notices -o <tmp>` exits 0 and the generated file's `## github.com/iodesystems/poly-lsp-mcp` section carries a `THIRD_PARTY_NOTICES` text with tree-sitter grammar entries (DerekStride/tree-sitter-sql, tree-sitter-go) that the standard file-name regexes do not match.

```sh produces=notices.md,poly-section.md
set -e
if [ ! -d web/node_modules ]; then (cd web && npm ci); fi
GOWORK=off go run ./tools/notices -o "$OUT/notices.md"
grep -q '^## github.com/iodesystems/poly-lsp-mcp ' "$OUT/notices.md"
awk '/^## github.com\/iodesystems\/poly-lsp-mcp /{insec=1} /^## / && !/^## github.com\/iodesystems\/poly-lsp-mcp /{insec=0} insec' "$OUT/notices.md" > "$OUT/poly-section.md"
grep -q '^### THIRD_PARTY_NOTICES$' "$OUT/poly-section.md"
grep -q 'https://github.com/DerekStride/tree-sitter-sql' "$OUT/poly-section.md"
grep -q 'https://github.com/tree-sitter/tree-sitter-go' "$OUT/poly-section.md"
echo "poly-lsp-mcp section carries THIRD_PARTY_NOTICES with grammar entries"
wc -l "$OUT/notices.md" "$OUT/poly-section.md"
```
