package raglit

import (
	"os"
	"regexp"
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
// the composition — the first block gates on an executable google-chrome
// AND an executable certutil, each with a named SKIP — so neither check
// alone can satisfy it. The absence half pins what must not be there: no
// package download or extraction, no privilege probe, no PATH rewrite, and
// no hardcoded home path; a suite-owned profile home must be created under
// $HOME. TestCIWorkflowTestJobInstallsChromiumAndLibnss3Tools separately
// pins that CI installs chromium and libnss3-tools before go test; this
// test pins that the plan consumes that provisioning instead of working
// around it.
func TestBrowserTestplanProbesProvisionedHostOnly(t *testing.T) {
	data, err := os.ReadFile("testplans/st_1m7wxkj0vf2623b3jfsnhe.md")
	if err != nil {
		t.Fatalf("read browser testplan: %v", err)
	}
	blocks := shBlocks(string(data))
	if len(blocks) < 6 {
		t.Fatalf("browser testplan has %d sh blocks, want at least 6 (probe, diagnosis, diagnostic run, system certutil, system Chrome, profile home, playback pass, three-test pass)", len(blocks))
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

	// Positive: the first block is the AND gate. Both capabilities are
	// probed for executability on the system PATH, each with a named SKIP,
	// and the gate fails when either is absent.
	requireContains(t, "first sh block (provisioned-host gate)", blocks[0],
		`command -v google-chrome`,
		`test -x "$(command -v google-chrome)"`,
		`command -v certutil`,
		`test -x "$(command -v certutil)"`,
		"google-chrome --version",
		"certutil -h",
		"SKIP: google-chrome",
		"SKIP: certutil",
	)

	// Positive: the plan still runs the browser tests it exists to prove,
	// on the system PATH, and gates on all three PASS lines.
	requireContains(t, "testplan sh blocks", code,
		`-run '^TestBrowserPlaysAudioOverTLSSidecar$'`,
		"TestBrowserPlaysAudioOverTLSSidecar|TestBrowserCAImportIsLinuxOnly|TestTLSSidecarTrustBoundary",
		`^--- PASS: TestBrowserPlaysAudioOverTLSSidecar`,
		`^--- PASS: TestBrowserCAImportIsLinuxOnly`,
		`^--- PASS: TestTLSSidecarTrustBoundary`,
	)

	// Positive: a suite-owned profile home is derived from $HOME, created
	// under $HOME.
	if !regexp.MustCompile(`(?m)^BROWSER_PROFILE_HOME=.*\$HOME`).MatchString(code) {
		t.Errorf("no BROWSER_PROFILE_HOME assignment derived from $HOME in sh blocks")
	}
	if !strings.Contains(code, `mktemp -d "$HOME/`) {
		t.Errorf(`no mktemp -d "$HOME/...` + `" profile home in sh blocks`)
	}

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
