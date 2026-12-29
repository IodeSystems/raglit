package raglit

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// TestBrowserTestplanProbesProvisionedHostOnly guards the browser-playback
// testplan against regressing into self-provisioning: blocks that download
// and extract a certutil, prepend an extracted tree to PATH, or probe for
// privileges can record a pass on a host that was never provisioned, and a
// gate that checks only one capability can be masked by the other.
//
// The guard scans only the executable ```sh blocks, not the prose: prose may
// describe the provisioned-host rule, but the code a runner executes must
// contain none of the self-provisioning mechanisms. The positive half pins
// the composition — every block that probes both capabilities gates on an
// executable google-chrome AND an executable certutil, each missing branch
// sets missing=1, and a final test "$missing" -eq 0 after both assignments
// fails the block — so neither check alone, nor a gate whose failure
// assignments were neutralised, can record a pass on an unprovisioned host.
// The block count is pinned to exactly the eight enumerated blocks and the
// single-capability and profile-home blocks are pinned by index, so
// deleting a whole probe block fails. The absence half pins what must not
// be there: no package download or extraction, no privilege probe, no PATH
// rewrite, and no hardcoded home path; a suite-owned profile home must be
// created under $HOME. TestCIWorkflowTestJobInstallsChromiumAndLibnss3Tools
// separately pins that CI installs chromium and libnss3-tools before go
// test; this test pins that the plan consumes that provisioning instead of
// working around it.
func TestBrowserTestplanProbesProvisionedHostOnly(t *testing.T) {
	data, err := os.ReadFile("testplans/st_1m7wxkj0vf2623b3jfsnhe.md")
	if err != nil {
		t.Fatalf("read browser testplan: %v", err)
	}
	blocks := shBlocks(string(data))
	if len(blocks) != 8 {
		t.Fatalf("browser testplan has %d sh blocks, want exactly 8 (probe, diagnosis, diagnostic run, system certutil, system Chrome, profile home, playback pass, three-test pass)", len(blocks))
	}
	code := strings.Join(blocks, "\n")

	requireContains := func(t *testing.T, what, haystack string, subs ...string) {
		t.Helper()
		for _, sub := range subs {
			if !strings.Contains(haystack, sub) {
				t.Errorf("%s lacks %q", what, sub)
			}
		}
	}

	// requireMissingGate pins the AND-gate failure semantics, not just the
	// probe strings: both capabilities are probed for executability on the
	// system PATH, each with a named SKIP, at least two branches set
	// missing=1 (one per capability), and the final
	// test "$missing" -eq 0 comes after both assignments. Removing the
	// final gate, or changing an assignment to missing=0, therefore fails
	// this guard instead of letting an unprovisioned host record a pass.
	requireMissingGate := func(t *testing.T, what, block string) {
		t.Helper()
		requireContains(t, what, block,
			`command -v google-chrome`,
			`test -x "$(command -v google-chrome)"`,
			`command -v certutil`,
			`test -x "$(command -v certutil)"`,
			"SKIP: google-chrome",
			"SKIP: certutil",
			`test "$missing" -eq 0`,
		)
		if n := strings.Count(block, "missing=1"); n < 2 {
			t.Errorf("%s has %d missing=1 assignments, want at least 2 (one per capability)", what, n)
		}
		if gate := strings.Index(block, `test "$missing" -eq 0`); gate >= 0 && gate <= strings.LastIndex(block, "missing=1") {
			t.Errorf("%s checks test \"$missing\" -eq 0 before the last missing=1 assignment; the gate would pass before either probe fails", what)
		}
	}
	for _, probe := range []struct {
		idx  int
		name string
	}{
		{0, "probe"},
		{1, "diagnosis"},
		{2, "diagnostic run"},
		{6, "playback pass"},
		{7, "three-test pass"},
	} {
		requireMissingGate(t, "sh block "+strconv.Itoa(probe.idx)+" ("+probe.name+")", blocks[probe.idx])
	}
	// The first block additionally runs both capabilities it probes.
	requireContains(t, "first sh block (provisioned-host gate)", blocks[0],
		"google-chrome --version",
		"certutil -h",
	)

	// Positive: the single-capability blocks gate on their own capability
	// only and fail outright when it is absent.
	requireContains(t, "sh block 3 (system certutil)", blocks[3],
		`command -v certutil`,
		`test -x "$(command -v certutil)"`,
		"certutil -h",
		"SKIP: certutil",
		"exit 1",
	)
	if strings.Contains(blocks[3], "google-chrome") {
		t.Errorf("sh block 3 (system certutil) probes google-chrome; it must gate on certutil only")
	}
	requireContains(t, "sh block 4 (system Chrome)", blocks[4],
		`command -v google-chrome`,
		`test -x "$(command -v google-chrome)"`,
		"google-chrome --version",
		"SKIP: google-chrome",
		"exit 1",
	)
	if strings.Contains(blocks[4], "certutil") {
		t.Errorf("sh block 4 (system Chrome) probes certutil; it must gate on google-chrome only")
	}
	// Positive: the profile-home block derives its home from $HOME and
	// fails if the created home is not under $HOME.
	if !regexp.MustCompile(`(?m)^BROWSER_PROFILE_HOME=.*\$HOME`).MatchString(blocks[5]) {
		t.Errorf("sh block 5 (profile home) has no BROWSER_PROFILE_HOME assignment derived from $HOME")
	}
	requireContains(t, "sh block 5 (profile home)", blocks[5],
		`mktemp -d "$HOME/`,
		`"$HOME"/*`,
		"exit 1",
	)

	// Positive: the run blocks exercise the tests they gate on.
	requireContains(t, "sh block 2 (diagnostic run)", blocks[2],
		`-run '^TestBrowserPlaysAudioOverTLSSidecar$'`,
		`grep -q -E 'certutil not found|no Chrome/Chromium|--- (SKIP|FAIL|PASS)'`,
	)
	requireContains(t, "sh block 6 (playback pass)", blocks[6],
		`-run '^TestBrowserPlaysAudioOverTLSSidecar$'`,
		`^--- PASS: TestBrowserPlaysAudioOverTLSSidecar`,
	)
	requireContains(t, "sh block 7 (three-test pass)", blocks[7],
		"TestBrowserPlaysAudioOverTLSSidecar|TestBrowserCAImportIsLinuxOnly|TestTLSSidecarTrustBoundary",
		`^--- PASS: TestBrowserPlaysAudioOverTLSSidecar`,
		`^--- PASS: TestBrowserCAImportIsLinuxOnly`,
		`^--- PASS: TestTLSSidecarTrustBoundary`,
		`test -z "$(gofmt -l attest/service/browser_tls_test.go)"`,
	)

	// Absence: no self-provisioning, no privilege probe, no PATH rewrite
	// in any executable block.
	for _, forbidden := range []string{"dpkg-deb", "apt-get", "nss-tools", "apt download"} {
		if strings.Contains(code, forbidden) {
			t.Errorf("sh blocks contain forbidden self-provisioning token %q", forbidden)
		}
	}
	if regexp.MustCompile(`\bsudo\b`).MatchString(code) {
		t.Errorf("sh blocks contain a sudo probe; provisioning happens before the plan runs")
	}
	if regexp.MustCompile(`(?m)^\s*(export\s+)?PATH\s*=`).MatchString(code) {
		t.Errorf("sh blocks assign PATH; the plan must probe the system PATH as provisioned")
	}
	if regexp.MustCompile(`/(home|Users)/[a-z]`).MatchString(code) {
		t.Errorf("sh blocks contain a hardcoded home path; derive suite-owned homes from $HOME")
	}
	if strings.Contains(code, "/root/") {
		t.Errorf("sh blocks contain a hardcoded /root/ path; derive suite-owned homes from $HOME")
	}
}

// shBlocks returns the contents of each ```sh fence in a testplan, in
// order, ignoring prose outside the fences.
func shBlocks(plan string) []string {
	var blocks []string
	var cur []string
	inBlock := false
	for _, line := range strings.Split(plan, "\n") {
		trimmed := strings.TrimSpace(line)
		if !inBlock && strings.HasPrefix(trimmed, "```sh") {
			inBlock, cur = true, nil
			continue
		}
		if inBlock && trimmed == "```" {
			blocks = append(blocks, strings.Join(cur, "\n"))
			inBlock = false
			continue
		}
		if inBlock {
			cur = append(cur, line)
		}
	}
	return blocks
}
