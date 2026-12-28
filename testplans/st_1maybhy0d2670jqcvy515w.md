# Test plan: st_1maybhy0d2670jqcvy515w

Research deliverable: the exact `git ls-files -t -z` entry format the
dev subtask (filter `S` entries in `candidateFiles` and `gitFiles`)
must parse. Measured 2026-12-28 on git 2.53.0 in real throwaway
repos (Blocks 1–3); no code was changed.

## Findings — the parse rule

- **Entry format is exactly 2 prefix bytes + path + NUL terminator.**
  Byte 0 is one status character, byte 1 is a single space `0x20`,
  bytes `2:` are the raw path, and entries are separated (and the
  output terminated) by `\0`. Example raw bytes:
  `b'? untracked.txt\x00H tracked.txt\x00S skip.txt\x00'`. The
  plan's unverified "two characters plus a space" (3-byte prefix)
  assumption is **wrong**: stripping 3 bytes corrupts every path
  (`H tracked.txt` → `racked.txt`; Block 3 asserts this).
- **Statuses observed.** Cached on-disk files: `H`; cached files with
  `--skip-worktree` (on disk or removed): `S`; untracked
  (`--others`): `?`. `S` appears regardless of whether the file is
  still on disk. A real cone-mode sparse checkout marks the
  out-of-cone file `S` and removes it from disk — the same bit
  `update-index --skip-worktree` sets (Block 3).
- **Drop only `S`; keep everything else.** A cached file modified or
  deleted in the worktree still reports `H` under `-t`, and
  `--assume-unchanged` reports `H` under `-t` (only `-v` shows
  lowercase `h`). So `-t` does not replace the per-file stat guard
  for genuinely deleted files, and the filter must be a blacklist
  (first byte `S`), not an `H`/`?` allowlist — other `-t` letters
  were not exercised and must pass through.
- **`-z` is load-bearing.** With `-z`, paths are raw bytes: spaces,
  newlines, quotes, backslashes, a leading dash, and non-ASCII UTF-8
  appear unescaped, identically under `core.quotePath` true and
  false. Without `-z`, git C-quotes such names (`"with\nnewline.txt"`,
  octal escapes for UTF-8), which would need unquoting. Parse with
  the existing `TrimRight(out, "\x00")` + split on `\x00` (an empty
  repo emits 0 bytes, so the loop sees only the empty entry).
- **Pathspec form is unaffected.** The `gitFiles` shape
  `--literal-pathspecs -C <root> ls-files ... -z -- <spec>` with
  `-t` inserted yields the same 2-byte prefix for spaced, newline,
  and skip-worktree names (Block 2).
- **Ordering.** Untracked `?` entries come before cached entries,
  then alphabetical; do not depend on interleaving — filter per
  entry.

Parse, for both `sources.go:candidateFiles` and `tree.go:gitFiles`:

```go
if len(entry) < 2 || entry[1] != ' ' {
    // malformed: dev to decide (skip vs. keep verbatim); never observed
    // in any fixture here, including empty repos.
}
if entry[0] == 'S' {
    continue
}
rel := entry[2:]
```

## Block 1 — Basic `-t -z` format: H, S, ?, and the other statuses

Build a real git repo with one file per index state: a plain cached
file (`tracked.txt`, `sub/nested.txt`), a cached file with
`--skip-worktree` kept on disk (`skip.txt`), one with `--skip-worktree`
removed from disk (`skip-offdisk.txt`), `--assume-unchanged`
(`assume.txt`), a worktree-modified cached file, a cached file deleted
from the worktree, an untracked file, and an ignored file. Dump
`git ls-files -t --cached --others --exclude-standard -z` (the exact
flags `candidateFiles` and `gitFiles` use, plus `-t`) as `od -c` and
as a Python `repr` of the raw bytes and of each NUL-split entry, and
compare with the same command without `-t`, without `-z`, and with
`-v`. This pins the prefix length, the separator byte, the
terminator, and which status letter each state gets.

```sh produces=basic.log
set -e
R=$(mktemp -d)
trap 'rm -rf "$R"' EXIT
git --version
git init -q -b main "$R"
cd "$R"
git config user.email test@example.invalid
git config user.name Test
printf 'tracked\n' > tracked.txt
printf 'skip\n' > skip.txt
printf 'skip-offdisk\n' > skip-offdisk.txt
printf 'assume\n' > assume.txt
printf 'modified\n' > modified.txt
printf 'deleted\n' > deleted.txt
mkdir -p sub
printf 'nested\n' > sub/nested.txt
printf 'ignored.txt\n' > .gitignore
printf 'ignored\n' > ignored.txt
git add -A
git commit -qm initial
git update-index --skip-worktree -- skip.txt
git update-index --skip-worktree -- skip-offdisk.txt
rm skip-offdisk.txt
git update-index --assume-unchanged -- assume.txt
printf 'modified working tree\n' >> modified.txt
rm deleted.txt
printf 'untracked\n' > untracked.txt
echo "=== ls-files -t -z --cached --others --exclude-standard (od -c) ==="
git ls-files -t --cached --others --exclude-standard -z | od -c
echo "=== same, python repr of raw bytes and NUL-split entries ==="
git ls-files -t --cached --others --exclude-standard -z | python3 -c 'import sys; data=sys.stdin.buffer.read(); print("raw repr:", repr(data)); print("entries:", [repr(e) for e in data.split(b"\x00")])'
echo "=== without -t, with -z (python repr) ==="
git ls-files --cached --others --exclude-standard -z | python3 -c 'import sys; data=sys.stdin.buffer.read(); print("raw repr:", repr(data)); print("entries:", [repr(e) for e in data.split(b"\x00")])'
echo "=== -t without -z (cat -A) ==="
git ls-files -t --cached --others --exclude-standard | cat -A
echo "=== -v without -z (cat -A) ==="
git ls-files -v --cached --others --exclude-standard | cat -A
echo "=== git status --porcelain (for modified/deleted context) ==="
git status --porcelain | cat -A
{
  echo "=== ls-files -t -z --cached --others --exclude-standard (od -c) ==="
  git ls-files -t --cached --others --exclude-standard -z | od -c
  echo "=== same, python repr of raw bytes and NUL-split entries ==="
  git ls-files -t --cached --others --exclude-standard -z | python3 -c 'import sys; data=sys.stdin.buffer.read(); print("raw repr:", repr(data)); print("entries:", [repr(e) for e in data.split(b"\x00")])'
  echo "=== without -t, with -z (python repr) ==="
  git ls-files --cached --others --exclude-standard -z | python3 -c 'import sys; data=sys.stdin.buffer.read(); print("raw repr:", repr(data)); print("entries:", [repr(e) for e in data.split(b"\x00")])'
  echo "=== -t without -z (cat -A) ==="
  git ls-files -t --cached --others --exclude-standard | cat -A
  echo "=== -v without -z (cat -A) ==="
  git ls-files -v --cached --others --exclude-standard | cat -A
} > "$OUT/basic.log" 2>&1
cat "$OUT/basic.log"
```

## Block 2 — Special filenames and the pathspec form

Repeat the dump in a repo whose names contain a space, a real
newline, a double quote, a backslash, non-ASCII UTF-8, and a leading
dash — including a skip-worktree file whose name contains a space
(`skip space.txt`), so the parser must strip exactly the first two
bytes rather than splitting on whitespace. Compare `-z` with and
without `-z`, and `core.quotePath` true with false, to see whether
quoting/escaping ever touches `-t -z` output. Finally run the exact
`--literal-pathspecs ... ls-files ... -z -- <spec>` shape `gitFiles`
uses (with `-t` inserted) on a spaced, a skip-worktree spaced, and a
newline-named file, to confirm the prefix survives pathspec filtering.

```sh produces=special.log
set -e
R=$(mktemp -d)
trap 'rm -rf "$R"' EXIT
git --version
git init -q -b main "$R"
cd "$R"
git config user.email test@example.invalid
git config user.name Test
python3 - <<'PY'
import os
for name in ["plain.txt", "tracked space.txt", "skip space.txt"]:
    with open(name, "w") as f:
        f.write(name + "\n")
PY
git add -- plain.txt "tracked space.txt" "skip space.txt"
git commit -qm initial
git update-index --skip-worktree -- "skip space.txt"
rm -- "skip space.txt"
python3 - <<'PY'
for name in ["untracked space.txt", "with\nnewline.txt", 'with"quote.txt', "with\\backslash.txt", "ünïcode-ファイル.txt", "-leading-dash.txt"]:
    with open(name, "w") as f:
        f.write(name + "\n")
PY
{
  echo "=== -t -z, core.quotePath=true (default) ==="
  git config core.quotePath true
  git ls-files -t --cached --others --exclude-standard -z | python3 -c 'import sys; data=sys.stdin.buffer.read(); print("raw repr:", repr(data)); print("entries:", [repr(e) for e in data.split(b"\x00")])'
  echo "=== -t without -z, core.quotePath=true ==="
  git ls-files -t --cached --others --exclude-standard | cat -A
  echo "=== -t -z, core.quotePath=false ==="
  git config core.quotePath false
  git ls-files -t --cached --others --exclude-standard -z | python3 -c 'import sys; data=sys.stdin.buffer.read(); print("raw repr:", repr(data)); print("entries:", [repr(e) for e in data.split(b"\x00")])'
  echo "=== -t without -z, core.quotePath=false ==="
  git ls-files -t --cached --others --exclude-standard | cat -A
  echo "=== pathspec form used by gitFiles: --literal-pathspecs ... -t ... -z -- 'tracked space.txt' ==="
  git --literal-pathspecs ls-files -t --cached --others --exclude-standard -z -- "tracked space.txt" | python3 -c 'import sys; data=sys.stdin.buffer.read(); print("raw repr:", repr(data))'
  echo "=== pathspec form: -- 'skip space.txt' ==="
  git --literal-pathspecs ls-files -t --cached --others --exclude-standard -z -- "skip space.txt" | python3 -c 'import sys; data=sys.stdin.buffer.read(); print("raw repr:", repr(data))'
  echo "=== pathspec form: -- 'with\\nnewline.txt' (literal newline name) ==="
  git --literal-pathspecs ls-files -t --cached --others --exclude-standard -z -- "$(printf 'with\nnewline.txt')" | python3 -c 'import sys; data=sys.stdin.buffer.read(); print("raw repr:", repr(data))'
} > "$OUT/special.log" 2>&1
cat "$OUT/special.log"
```

## Block 3 — The parse rule, asserted, plus the sparse-checkout tie-in

Assert the rule Block 1–2 suggest against a fresh fixture (including a
spaced skip-worktree name and an off-disk one): the output ends in a
NUL; splitting on NUL leaves an empty tail; every entry is at least 3
bytes, has `0x20` at byte 1 and a status byte (`H`/`S`/`?`) at byte 0;
dropping only entries whose first byte is `S` and taking `entry[2:]`
as the path yields exactly the on-disk set, and both the unverified
3-byte-prefix strip and a no-strip parse are shown to differ (so a
test asserting this rule fails if the `-t` handling is removed). Then:
an empty repo emits 0 bytes, and a real cone-mode sparse checkout
(`sparse-checkout init --cone; sparse-checkout set --cone a`) marks the
out-of-cone file `S` and removes it from disk — the same bit
`update-index --skip-worktree` sets, which is what the dev test
exercises.

```sh produces=parse.log
set -e
R=$(mktemp -d)
E=$(mktemp -d)
trap 'rm -rf "$R" "$E"' EXIT
git init -q -b main "$R"
cd "$R"
git config user.email test@example.invalid
git config user.name Test
printf 'x\n' > tracked.txt
printf 'x\n' > skip.txt
printf 'x\n' > skip-offdisk.txt
printf 'x\n' > "skip space.txt"
git add -A
git commit -qm initial
git update-index --skip-worktree -- skip.txt skip-offdisk.txt "skip space.txt"
rm skip-offdisk.txt "skip space.txt"
printf 'x\n' > untracked.txt
python3 - <<'PY'
import subprocess, sys
raw = subprocess.run(["git", "ls-files", "-t", "--cached", "--others", "--exclude-standard", "-z"], capture_output=True, check=True).stdout
print("raw repr:", repr(raw))
assert raw.endswith(b"\x00"), "no trailing NUL"
parts = raw.split(b"\x00")
assert parts[-1] == b"", "expected empty tail after final NUL"
entries = parts[:-1]
assert entries, "no entries"
for e in entries:
    assert len(e) >= 3, f"entry too short: {e!r}"
    assert e[1:2] == b" ", f"byte 1 is not a space: {e!r}"
    assert e[0:1] in (b"H", b"S", b"?"), f"unexpected status byte in fixture: {e!r}"
    assert e[2:3] != b" ", f"byte 2 is a space (would mean a wider prefix): {e!r}"
kept = sorted(e[2:].decode() for e in entries if e[0:1] != b"S")
dropped = sorted(e[2:].decode() for e in entries if e[0:1] == b"S")
print("kept (strip exactly 2 bytes, drop only S):", kept)
print("dropped (S):", dropped)
assert kept == ["tracked.txt", "untracked.txt"], kept
assert dropped == ["skip space.txt", "skip-offdisk.txt", "skip.txt"], dropped
# Discrimination: the plan's unverified 3-byte-prefix assumption corrupts every path.
assert entries[0][3:] != entries[0][2:], "3-byte strip did not corrupt (test would not discriminate)"
print("3-byte strip of first entry:", entries[0][3:], "vs correct:", entries[0][2:])
# Discrimination: parsing the -t output with the current no-strip code keeps the prefix as part of the path.
assert entries[0] != entries[0][2:], "no-strip parse did not differ (test would not discriminate)"
print("PARSE RULE OK: drop only first-byte S; path is entry[2:]; terminator is NUL")
PY
echo "=== empty repo ==="
git init -q -b main "$E"
git -C "$E" ls-files -t --cached --others --exclude-standard -z | python3 -c 'import sys; data=sys.stdin.buffer.read(); print("raw repr:", repr(data)); assert data == b"", data'
echo "empty repo: 0 bytes OK"
echo "=== sparse-checkout (cone) tie-in ==="
S=$(mktemp -d)
trap 'rm -rf "$R" "$E" "$S"' EXIT
git init -q -b main "$S"
cd "$S"
git config user.email test@example.invalid
git config user.name Test
mkdir -p a b
printf 'keep\n' > a/keep.txt
printf 'skip\n' > b/skipme.txt
git add -A
git commit -qm initial
git sparse-checkout init --cone
git sparse-checkout set --cone a
git ls-files -t --cached --others --exclude-standard -z | python3 -c 'import sys; data=sys.stdin.buffer.read(); print("raw repr:", repr(data)); entries=[e for e in data.split(b"\x00") if e]; d=dict((e[2:].decode(), e[:1].decode()) for e in entries); print("status by path:", d); assert d == {"a/keep.txt": "H", "b/skipme.txt": "S"}, d; print("b/skipme.txt on disk?", __import__("os").path.exists("b/skipme.txt"))'
{
  echo "=== parse-rule assertions on H/S/? fixture ==="
  cd "$R"
  python3 - <<'PY'
import subprocess
raw = subprocess.run(["git", "ls-files", "-t", "--cached", "--others", "--exclude-standard", "-z"], capture_output=True, check=True).stdout
print("raw repr:", repr(raw))
entries = [e for e in raw.split(b"\x00") if e]
for e in entries:
    assert len(e) >= 3 and e[1:2] == b" " and e[0:1] in (b"H", b"S", b"?"), repr(e)
kept = sorted(e[2:].decode() for e in entries if e[0:1] != b"S")
dropped = sorted(e[2:].decode() for e in entries if e[0:1] == b"S")
print("kept:", kept); print("dropped:", dropped)
assert kept == ["tracked.txt", "untracked.txt"] and dropped == ["skip space.txt", "skip-offdisk.txt", "skip.txt"]
print("PARSE RULE OK")
PY
  echo "=== empty repo ==="
  git -C "$E" ls-files -t --cached --others --exclude-standard -z | python3 -c 'import sys; data=sys.stdin.buffer.read(); print("raw repr:", repr(data)); assert data == b""'
  echo "=== sparse-checkout (cone) tie-in ==="
  cd "$S"
  git ls-files -t --cached --others --exclude-standard -z | python3 -c 'import sys, os; data=sys.stdin.buffer.read(); print("raw repr:", repr(data)); entries=[e for e in data.split(b"\x00") if e]; d=dict((e[2:].decode(), e[:1].decode()) for e in entries); print("status by path:", d); assert d == {"a/keep.txt": "H", "b/skipme.txt": "S"}, d; print("b/skipme.txt on disk?", os.path.exists("b/skipme.txt"))'
} > "$OUT/parse.log" 2>&1
cat "$OUT/parse.log"
```
