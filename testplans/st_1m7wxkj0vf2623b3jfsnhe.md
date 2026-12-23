# Test plan: st_1m7wxkj0vf2623b3jfsnhe

Probe the tooling the later blocks actually consume: an executable Chrome and a resolvable certutil (system or locally extracted under /tmp/nss-tools). sudo/apt availability is reported as information only and is never gated on, since the later blocks use /usr/bin/google-chrome and a locally extracted certutil with no sudo. If certutil is not already resolvable, extract libnss3-tools locally (download only, no install, no sudo) exactly as blocks 4-5 do, so the probe does not depend on a prior block having run. Final gate fails if /usr/bin/google-chrome is not executable or certutil is not resolvable after prepending /tmp/nss-tools/root/usr/bin to PATH.

```sh
set -u
echo "== identity =="; id
echo "== os =="; uname -srm; head -3 /etc/os-release 2>/dev/null || true
echo "== binaries =="; for b in sudo apt-get dpkg google-chrome chromium chromium-browser certutil; do printf '%s: ' "$b"; command -v "$b" || echo MISSING; done
ls /usr/bin/*chrom* /usr/local/bin/*chrom* 2>/dev/null || echo "no chrome binaries in /usr/bin or /usr/local/bin"
if sudo -n true 2>/dev/null; then echo "sudo -n OK"; else echo "sudo -n UNAVAILABLE"; fi
if PATH="/tmp/nss-tools/root/usr/bin:$PATH" command -v certutil >/dev/null 2>&1; then
  echo "certutil already resolvable (system or locally extracted)"
else
  echo "certutil not resolvable; extracting libnss3-tools locally (no install, no sudo)"
  mkdir -p /tmp/nss-tools
  (cd /tmp/nss-tools && apt-get download libnss3-tools && dpkg-deb -x libnss3-tools_*.deb root)
fi
# Final gate: the locally available tooling the later blocks use, no sudo.
test -x /usr/bin/google-chrome && PATH="/tmp/nss-tools/root/usr/bin:$PATH" command -v certutil
```

Determine why TestBrowserPlaysAudioOverTLSSidecar skipped for a missing Chrome binary when /usr/bin/google-chrome exists: check PATH, executability, and --version. Final gate fails if /usr/bin/google-chrome is not executable.

```sh
set -u
echo "PATH=$PATH"
ls -l /usr/bin/google-chrome /usr/bin/google-chrome-stable
/usr/bin/google-chrome --version 2>&1 | head -2
command -v google-chrome
test -x /usr/bin/google-chrome
```

Run the browser test directly with go test (same PATH/CHROME_BIN as the probe) and print its skip reason. Final gate fails if the log contains no SKIP/FAIL/PASS verdict.

```sh
set -uo pipefail
echo "PATH=$PATH"
echo "CHROME_BIN=${CHROME_BIN:-<unset>}"
go test -count=1 -v -run '^TestBrowserPlaysAudioOverTLSSidecar$' ./attest/service/ > /tmp/browser_probe.log 2>&1 || true
cat /tmp/browser_probe.log
grep -q -E 'certutil not found|no Chrome/Chromium|--- (SKIP|FAIL|PASS)' /tmp/browser_probe.log
```

Download (no install, no root) the libnss3-tools package containing certutil so it can be extracted locally and put on PATH only for a test run. Final gate fails if the .deb is absent.

```sh
set -uo pipefail
mkdir -p /tmp/nss-tools
cd /tmp/nss-tools
apt-get download libnss3-tools 2>&1 | tail -5
ls -l libnss3-tools_*.deb
dpkg-deb --info libnss3-tools_*.deb | head -20
```

Extract libnss3-tools locally (no install) and verify certutil runs from the extracted tree with system libraries. Final gate fails if the extracted binary is absent.

```sh
set -u
cd /tmp/nss-tools
dpkg-deb -x libnss3-tools_*.deb root
ls -l root/usr/bin/certutil
ldd root/usr/bin/certutil
PATH="/tmp/nss-tools/root/usr/bin:$PATH" certutil -h 2>&1 | head -5
test -x root/usr/bin/certutil
```

Run TestBrowserPlaysAudioOverTLSSidecar with google-chrome (system) and certutil (locally extracted libnss3-tools, PATH only) to exercise the live CDP playback assertion. Final gate fails unless the test PASSes, not skips.

```sh
set -uo pipefail
export PATH="/tmp/nss-tools/root/usr/bin:$PATH"
command -v google-chrome certutil
go test -count=1 -v -timeout 120s -run '^TestBrowserPlaysAudioOverTLSSidecar$' ./attest/service/ > /tmp/browser_pass.log 2>&1 || true
cat /tmp/browser_pass.log
grep -q '^--- PASS: TestBrowserPlaysAudioOverTLSSidecar' /tmp/browser_pass.log
```

Re-run the browser playback test plus the new Linux-only platform test and the TLS trust-boundary test with the edited code, using system Chrome and locally extracted certutil. Final gates fail unless the browser test PASSes and the file is gofmt-clean.

```sh inputs=attest/service/browser_tls_test.go
set -uo pipefail
export PATH="/tmp/nss-tools/root/usr/bin:$PATH"
command -v google-chrome certutil
gofmt -l attest/service/browser_tls_test.go
go test -count=1 -v -timeout 120s -run '^(TestBrowserPlaysAudioOverTLSSidecar|TestBrowserCAImportIsLinuxOnly|TestTLSSidecarTrustBoundary)$' ./attest/service/ > /tmp/browser_pass2.log 2>&1 || true
cat /tmp/browser_pass2.log
grep -q '^--- PASS: TestBrowserPlaysAudioOverTLSSidecar' /tmp/browser_pass2.log
test -z "$(gofmt -l attest/service/browser_tls_test.go)"
```
