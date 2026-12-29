# Test plan: st_1m7wxkj0vf2623b3jfsnhe

Probe-only gate on a provisioned host. Provisioning happens before this
plan runs — the CI test job installs chromium and libnss3-tools before
`go test`, and the hand-off host is provisioned by hand the same way.
No block here installs, downloads, or extracts anything, and no block
probes for privileges. Every block that needs Chrome or certutil probes
the system PATH as it stands, reports a named `SKIP:` for the missing
capability, and fails if either is absent: a missing Chrome cannot be
masked by a present certutil, or the reverse. Any suite-owned profile
home is derived from `$HOME` and nothing else.

```sh
set -u
missing=0
if command -v google-chrome >/dev/null 2>&1 && test -x "$(command -v google-chrome)"; then
  echo "google-chrome: $(command -v google-chrome)"
  google-chrome --version
else
  echo "SKIP: google-chrome not executable on provisioned host (provision google-chrome before running this plan)"
  missing=1
fi
if command -v certutil >/dev/null 2>&1 && test -x "$(command -v certutil)"; then
  echo "certutil: $(command -v certutil)"
  certutil -h 2>&1 | head -5
else
  echo "SKIP: certutil not found on PATH on provisioned host (provision libnss3-tools before running this plan)"
  missing=1
fi
test "$missing" -eq 0
```

Determine why TestBrowserPlaysAudioOverTLSSidecar skipped for a missing
Chrome binary when a Chrome binary exists: check PATH, executability,
and --version. Final gate ANDs the Chrome and certutil probes, so a
missing capability is reported by name and fails the gate.

```sh
set -u
echo "PATH=$PATH"
echo "CHROME_BIN=${CHROME_BIN:-<unset>}"
missing=0
if command -v google-chrome >/dev/null 2>&1 && test -x "$(command -v google-chrome)"; then
  ls -l "$(command -v google-chrome)"
  google-chrome --version 2>&1 | head -2
else
  echo "SKIP: google-chrome not executable on provisioned host"
  missing=1
fi
if command -v certutil >/dev/null 2>&1 && test -x "$(command -v certutil)"; then
  echo "certutil: $(command -v certutil)"
else
  echo "SKIP: certutil not found on PATH on provisioned host"
  missing=1
fi
test "$missing" -eq 0
```

Run the browser test directly with go test on the provisioned PATH and
print its verdict. The probe gate runs first, so an unprovisioned host
fails with a named SKIP instead of recording a pass. Final gate fails
if the log contains no SKIP/FAIL/PASS verdict.

```sh
set -uo pipefail
missing=0
if ! command -v google-chrome >/dev/null 2>&1 || ! test -x "$(command -v google-chrome)"; then
  echo "SKIP: google-chrome not executable on provisioned host"
  missing=1
fi
if ! command -v certutil >/dev/null 2>&1 || ! test -x "$(command -v certutil)"; then
  echo "SKIP: certutil not found on PATH on provisioned host"
  missing=1
fi
test "$missing" -eq 0
echo "PATH=$PATH"
echo "CHROME_BIN=${CHROME_BIN:-<unset>}"
go test -count=1 -v -run '^TestBrowserPlaysAudioOverTLSSidecar$' ./attest/service/ > /tmp/browser_probe.log 2>&1 || true
cat /tmp/browser_probe.log
grep -q -E 'certutil not found|no Chrome/Chromium|--- (SKIP|FAIL|PASS)' /tmp/browser_probe.log
```

Verify the system certutil only. The host is provisioned with
libnss3-tools before this plan runs; this block consumes that
provisioning and never obtains certutil any other way. Final gate fails
if certutil is not an executable on the system PATH.

```sh
set -u
if command -v certutil >/dev/null 2>&1 && test -x "$(command -v certutil)"; then
  echo "certutil: $(command -v certutil)"
  certutil -h 2>&1 | head -5
else
  echo "SKIP: certutil not found on PATH on provisioned host (provision libnss3-tools before running this plan)"
  exit 1
fi
test -x "$(command -v certutil)"
```

Verify the system google-chrome only, on the system PATH. Final gate
fails if google-chrome is not an executable on the system PATH.

```sh
set -u
if command -v google-chrome >/dev/null 2>&1 && test -x "$(command -v google-chrome)"; then
  echo "google-chrome: $(command -v google-chrome)"
  google-chrome --version 2>&1 | head -2
else
  echo "SKIP: google-chrome not executable on provisioned host (provision google-chrome before running this plan)"
  exit 1
fi
test -x "$(command -v google-chrome)"
```

Suite-owned profile home, derived from $HOME only. No hardcoded home
path appears anywhere in this plan: the temporary profile home is
created under $HOME and removed on exit. Final gate fails if the
profile home is not under $HOME.

```sh
set -u
test -n "${HOME:-}"
BROWSER_PROFILE_HOME="$(mktemp -d "$HOME/.cache/raglit-browser-profile.XXXXXX")"
trap 'rm -rf "$BROWSER_PROFILE_HOME"' EXIT
echo "BROWSER_PROFILE_HOME=$BROWSER_PROFILE_HOME"
test -d "$BROWSER_PROFILE_HOME"
case "$BROWSER_PROFILE_HOME" in
  "$HOME"/*) ;;
  *) echo "SKIP: suite-owned profile home is not under \$HOME"; exit 1 ;;
esac
```

Run TestBrowserPlaysAudioOverTLSSidecar with the system google-chrome
and the system certutil, on the system PATH, to exercise the live CDP
playback assertion. Final gate fails unless the test PASSes, not skips.

```sh
set -uo pipefail
missing=0
if ! command -v google-chrome >/dev/null 2>&1 || ! test -x "$(command -v google-chrome)"; then
  echo "SKIP: google-chrome not executable on provisioned host"
  missing=1
fi
if ! command -v certutil >/dev/null 2>&1 || ! test -x "$(command -v certutil)"; then
  echo "SKIP: certutil not found on PATH on provisioned host"
  missing=1
fi
test "$missing" -eq 0
go test -count=1 -v -timeout 120s -run '^TestBrowserPlaysAudioOverTLSSidecar$' ./attest/service/ > /tmp/browser_pass.log 2>&1 || true
cat /tmp/browser_pass.log
grep -q '^--- PASS: TestBrowserPlaysAudioOverTLSSidecar' /tmp/browser_pass.log
```

Re-run the browser playback test plus the Linux-only platform test and
the TLS trust-boundary test with the edited code, using the system
google-chrome and system certutil on the system PATH. Final gates fail
unless all three tests PASS and the file is gofmt-clean.

```sh inputs=attest/service/browser_tls_test.go
set -uo pipefail
missing=0
if ! command -v google-chrome >/dev/null 2>&1 || ! test -x "$(command -v google-chrome)"; then
  echo "SKIP: google-chrome not executable on provisioned host"
  missing=1
fi
if ! command -v certutil >/dev/null 2>&1 || ! test -x "$(command -v certutil)"; then
  echo "SKIP: certutil not found on PATH on provisioned host"
  missing=1
fi
test "$missing" -eq 0
gofmt -l attest/service/browser_tls_test.go
go test -count=1 -v -timeout 120s -run '^(TestBrowserPlaysAudioOverTLSSidecar|TestBrowserCAImportIsLinuxOnly|TestTLSSidecarTrustBoundary)$' ./attest/service/ > /tmp/browser_pass2.log 2>&1 || true
cat /tmp/browser_pass2.log
grep -q '^--- PASS: TestBrowserPlaysAudioOverTLSSidecar' /tmp/browser_pass2.log
grep -q '^--- PASS: TestBrowserCAImportIsLinuxOnly' /tmp/browser_pass2.log
grep -q '^--- PASS: TestTLSSidecarTrustBoundary' /tmp/browser_pass2.log
test -z "$(gofmt -l attest/service/browser_tls_test.go)"
```
