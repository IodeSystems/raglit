# raglit — build/install with a source stamp.
#
# `make install` puts a SELF-UPDATING binary on your PATH: it carries the path of
# this tree, and rebuilds itself when the tree changed before running. Edit
# source, run `raglit`, get the new build. `RAGLIT_NO_AUTOBUILD=1` opts out per
# invocation.
#
# A plain `go install ./cmd/raglit` leaves srcDir empty and never self-updates —
# that is the release build, and it is the right default for anything shipped.
#
# The problem this exists to stop: a raglit twenty commits behind sat on PATH
# shadowing a current one and answered a real command with "unknown command".

SRCDIR  := $(abspath $(dir $(lastword $(MAKEFILE_LIST))))
LDFLAGS := -X main.srcDir=$(SRCDIR)
GOBIN   := $(shell go env GOBIN)
ifeq ($(GOBIN),)
GOBIN   := $(shell go env GOPATH)/bin
endif

.PHONY: build install stamped release release-manifest release-manifest-unsigned test lint clean web web-dev generate notices fmt

# Codegen runs OUR sqlc, never the one on PATH.
#
# The fork (../sqlc, fix/sqlite-rune-offsets) carries one patch: the sqlite
# engine reported RUNE offsets where the rest of sqlc indexes BYTES, so a single
# multibyte character anywhere in a query file shifts every rewrite after it.
# An em-dash in a comment is enough — a statement carries its leading comments,
# because that is how `-- name:` is found.
#
# Upstream v1.30.0 does not fail cleanly on this. It moved a trailing `= ?;` to
# the FRONT of two queries here and exited zero, and the damage surfaced as ~40
# tests failing with `SQL logic error: near "=": syntax error` — a message that
# describes the generated Go and says nothing about the comment that caused it.
# It also happily generates correct output for an all-ASCII file, so the trap
# only springs once somebody writes a comment with punctuation in it.
#
# So this target BUILDS the fork and refuses to fall back. A `sqlc generate`
# typed by hand picks up whatever is on PATH and will silently corrupt the tree;
# use `make generate`.
SQLC_SRC := $(abspath $(SRCDIR)/../sqlc)
PLUGIN_SRC := $(abspath $(SRCDIR)/../sqlc-go-codegen-metaquery)

bin/sqlc: $(SQLC_SRC)/go.mod
	@test -d "$(SQLC_SRC)" || { echo "missing sibling checkout $(SQLC_SRC) — see docs/design/daemon-ui.md"; exit 1; }
	@mkdir -p bin
	cd $(SQLC_SRC) && go build -o $(SRCDIR)/bin/sqlc ./cmd/sqlc
	@echo "built $(SRCDIR)/bin/sqlc ($$($(SRCDIR)/bin/sqlc version)) from $(SQLC_SRC)"

$(PLUGIN_SRC)/bin/sqlc-go-codegen-metaquery:
	$(MAKE) -C $(PLUGIN_SRC) bin/sqlc-go-codegen-metaquery

generate: bin/sqlc $(PLUGIN_SRC)/bin/sqlc-go-codegen-metaquery ## regenerate internal/db (uses ../sqlc, NOT the PATH sqlc)
	./bin/sqlc generate
	@echo "regenerated internal/db — run 'make test' before committing"

# The review UI is a React/vite app in web/. web/dist is //go:embed'd; the real
# vite build is GENERATED (web/embed.go says why), and only a two-file
# PLACEHOLDER bundle is committed so a clean checkout compiles, serves a page,
# and passes the SPA tests without node.
#
# `web` is deliberately not a prerequisite of `build`/`install`: a Go-only change
# should not shell out to npm, and a Go build must keep working on a machine with
# no node. The committed placeholder is what that binary serves until someone
# runs `make web`; if dist/index.html were deleted entirely the binary would
# serve a page that SAYS the UI was not built — never a blank one.
#
# `release` DOES depend on it: a shipped binary with no UI is the one case where
# the honest page is not good enough.
web: ## rebuild the embedded review UI (replaces the committed placeholder in dist)
	cd web && npm ci && npm run build

web-dev: ## vite dev server against a running daemon (RAGLIT_DAEMON=url to point it)
	cd web && npm run dev

build: ## build ./raglit, source-stamped
	go build -ldflags "$(LDFLAGS)" -o raglit ./cmd/raglit

# ~/.local/bin is on PATH by default on most Linux desktops and is where the
# rest of the fleet installs; $(GOBIN) often is not. A SYMLINK, not a second
# copy: two copies drift apart (a self-update rewrites one), and a stale copy
# shadowing a current one is the problem this file exists to stop.
BINDIR ?= $(HOME)/.local/bin

# `stamped` builds a source-stamped binary at $(OUT) WITH the real UI: vite
# into web/dist, go build, then web/dist back to the committed placeholder so
# the tree stays clean. Without the UI step the binary embeds the placeholder
# page. Self-update (cmd/raglit/selfbuild.go) rebuilds through this target too,
# so a rebuilt binary keeps its UI.
OUT ?= $(GOBIN)/raglit

web/node_modules/.package-lock.json: web/package.json web/package-lock.json
	@command -v npm >/dev/null || { echo "npm not found — the UI build needs node (brew install node / apt-get install nodejs npm)"; exit 1; }
	cd web && npm ci
	@touch $@

stamped: web/node_modules/.package-lock.json
	cd web && npm run build
	@go build -ldflags "$(LDFLAGS)" -o $(OUT) ./cmd/raglit; s=$$?; \
		git checkout -- web/dist && git clean -fdq web/dist; exit $$s

install: ## install a self-updating raglit (with the UI) to $(GOBIN), linked from $(BINDIR)
	@mkdir -p $(GOBIN) $(BINDIR)
	@$(MAKE) --no-print-directory stamped OUT=$(GOBIN)/raglit
	@if [ "$(abspath $(BINDIR))" != "$(abspath $(GOBIN))" ]; then ln -sfn $(GOBIN)/raglit $(BINDIR)/raglit; echo "linked $(BINDIR)/raglit -> $(GOBIN)/raglit"; fi
	@echo "installed $(GOBIN)/raglit (self-updating from $(SRCDIR))"

# Every dependency a release ships must be under an allowed license, and the
# tarball carries their notices (tools/notices). Needs web/node_modules.
notices: web/node_modules/.package-lock.json ## check dependency licenses; write THIRD_PARTY_NOTICES.md
	go run ./tools/notices -o THIRD_PARTY_NOTICES.md

release: web ## install WITHOUT the source stamp — never self-updates (builds the UI first)
	go install ./cmd/raglit

# The signed manifest release builds update from (cmd/raglit/releaseupdate.go).
# Run by the owner AFTER the release workflow has published VERSION: it
# downloads that release's archives, checks them against its SHA256SUMS, writes
# raglit-manifest.json, and signs it through websign (Carl's browser; the key,
# dun's 0B8E69E68561D609 shared with para and corrallm, is in his 1Password).
# .env.local holds the websign token (websign enroll -product raglit). The
# trusted comment "raglit vX.Y.Z manifest" is what the updater checks: the key
# is shared. A release without the two files is never offered to a daemon.
RELEASE_DIR := dist/$(VERSION)
release-manifest-unsigned: ## write dist/<version>/raglit-manifest.json for a published release (VERSION=vX.Y.Z)
	@test -n "$(VERSION)" || { echo "make release-manifest: VERSION=vX.Y.Z"; exit 1; }
	rm -rf $(RELEASE_DIR)
	mkdir -p $(RELEASE_DIR)
	gh release download $(VERSION) --repo IodeSystems/raglit --pattern 'raglit_*.tar.gz' --pattern SHA256SUMS --dir $(RELEASE_DIR)
	cd $(RELEASE_DIR) && sha256sum -c SHA256SUMS
	go run ./tools/mkmanifest -version $(VERSION) -dist $(RELEASE_DIR) -url https://github.com/IodeSystems/raglit/releases/download/$(VERSION) -o $(RELEASE_DIR)/raglit-manifest.json

release-manifest: release-manifest-unsigned ## sign (websign) and upload raglit-manifest.json for a published release (VERSION=vX.Y.Z)
	websign sign -env .env.local -comment "raglit $(VERSION) manifest" -o $(RELEASE_DIR)/raglit-manifest.json.minisig $(RELEASE_DIR)/raglit-manifest.json
	minisign -V -p cmd/raglit/minisign.pub -m $(RELEASE_DIR)/raglit-manifest.json | grep -qx 'Trusted comment: raglit $(VERSION) manifest'
	gh release upload $(VERSION) --repo IodeSystems/raglit --clobber $(RELEASE_DIR)/raglit-manifest.json $(RELEASE_DIR)/raglit-manifest.json.minisig

# Hand-off formatting gate: format only the Go files changed against
# main — committed (main...HEAD), staged/unstaged against HEAD, and
# untracked — so pre-existing unformatted files on base are never
# reformatted and `make fmt`'s diff stays the change. The worktree leg
# is against HEAD, not main, so files main changed since this branch was
# cut are not mistaken for this change's files. A missing `main` ref
# degrades to HEAD^/HEAD~1, then to the worktree and untracked legs
# only (no ancestor base cannot be told from base, and an all-tracked
# scan would reformat pre-existing unformatted files on base),
# matching TestChangedGoFilesAreGofmtClean; each git call is checked
# so a failure exits 1 instead of formatting an empty set. Run before
# presenting a hand-off.
fmt: ## gofmt -s -w the Go files changed against main
	@command -v git >/dev/null && command -v gofmt >/dev/null || { echo "make fmt: git or gofmt unavailable"; exit 1; }; \
	 if committed=$$(git diff --name-only --diff-filter=ACMR main...HEAD -- '*.go'); then :; \
	 elif committed=$$(git diff --name-only --diff-filter=ACMR 'HEAD^...HEAD' -- '*.go'); then :; \
	 elif committed=$$(git diff --name-only --diff-filter=ACMR 'HEAD~1...HEAD' -- '*.go'); then :; \
	 else committed=""; fi; \
	 wt=""; \
	 if git rev-parse --verify --quiet HEAD >/dev/null 2>&1; then \
	   wt=$$(git diff --name-only --diff-filter=ACMR HEAD -- '*.go') || { echo "make fmt: git diff HEAD failed"; exit 1; }; fi; \
	 untracked=$$(git ls-files --others --exclude-standard -- '*.go') || { echo "make fmt: git ls-files failed"; exit 1; }; \
	 files=$$(printf '%s\n%s\n%s\n' "$$committed" "$$wt" "$$untracked" | grep -v '^$$' | sort -u); \
	 if [ -z "$$files" ]; then echo "make fmt: no Go files changed against main"; exit 0; fi; \
	 echo "make fmt: $$files"; \
	 printf '%s\n' $$files | while IFS= read -r f; do [ -f "$$f" ] && gofmt -s -w "$$f"; done

test:
	go test ./... -count=1

clean:
	rm -f raglit
