package raglit

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The root package is the engine, and a daemon that embeds it must not drag the
// HTTP, auth and MCP stack along. This fails when one of them enters its import
// closure — most likely through a subpackage that grew an HTTP dependency.
// TestReleaseWorkflowRunsVetAndTestGOWORKOff guards the CI release path
// promise: the release workflow's "Vet and test" step must run the declared
// check and the full suite with GOWORK=off, so the released dependency set
// (go.mod/go.sum) is tested, not a local go.work workspace whose versions
// may differ. The workflow is asserted structurally (line scan) because the
// repo deliberately carries no YAML dependency; the step block is located by
// its name and its env/run bodies parsed.
func TestReleaseWorkflowRunsVetAndTestGOWORKOff(t *testing.T) {
	data, err := os.ReadFile(".github/workflows/release.yml")
	if err != nil {
		t.Fatalf("read release workflow: %v", err)
	}
	lines := strings.Split(string(data), "\n")

	// Locate the "Vet and test" step's "- name:" line.
	start, stepIndent := -1, 0
	for i, ln := range lines {
		trimmed := strings.TrimLeft(ln, " ")
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "- name: Vet and test") {
			start, stepIndent = i, len(ln)-len(trimmed)
			break
		}
	}
	if start < 0 {
		t.Fatal(`release.yml has no "Vet and test" step (the test job lost it?)`)
	}

	// Collect the step body: lines more indented than the step's own line.
	var block []string
	for i := start + 1; i < len(lines); i++ {
		trimmed := strings.TrimLeft(lines[i], " ")
		if trimmed == "" {
			continue
		}
		if len(lines[i])-len(trimmed) <= stepIndent {
			break
		}
		block = append(block, lines[i])
	}

	var envVars, runLines []string
	inEnv, inRun, envIndent := false, false, 0
	for _, ln := range block {
		trimmed := strings.TrimLeft(ln, " ")
		indent := len(ln) - len(trimmed)
		switch {
		case trimmed == "env:":
			inEnv, inRun, envIndent = true, false, indent
		case strings.HasPrefix(trimmed, "run:"):
			inRun, inEnv, _ = true, false, indent
		case inEnv && indent > envIndent:
			envVars = append(envVars, trimmed)
		case inRun:
			runLines = append(runLines, trimmed)
		}
	}

	var hasGOWORKOff bool
	for _, e := range envVars {
		if e == `GOWORK: "off"` {
			hasGOWORKOff = true
		}
	}
	if !hasGOWORKOff {
		t.Errorf(`"Vet and test" step env lacks GOWORK: "off": the suite would run against a go.work workspace, not the released dependency set (env seen: %v)`, envVars)
	}
	joined := strings.Join(runLines, "\n")
	if !strings.Contains(joined, "go vet ./...") {
		t.Errorf(`"Vet and test" step no longer runs "go vet ./..." (run seen: %q)`, joined)
	}
	if !strings.Contains(joined, "go test") {
		t.Errorf(`"Vet and test" step no longer runs "go test" (run seen: %q)`, joined)
	}
}

func TestRootDepsHaveNoServerStack(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not on PATH")
	}
	// GOWORK=off: a parent go.work must not change how packages resolve.
	cmd := exec.Command(goBin, "list", "-deps", ".")
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.Output()
	if err != nil {
		// A failed list must fail the guard, not switch it off.
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			t.Fatalf("go list -deps: %v\n%s", err, ee.Stderr)
		}
		t.Fatalf("go list -deps: %v", err)
	}
	// Module path prefixes, not substrings: go-humanize is not huma.
	banned := []string{
		"github.com/danielgtaylor/huma",
		"github.com/go-chi/chi",
		"github.com/coreos/go-oidc",
		"github.com/zitadel/oidc",
		"golang.org/x/oauth2",
		"github.com/modelcontextprotocol",
		"github.com/mark3labs/mcp-go",
		"github.com/iodesystems/raglit/cmd",
		"github.com/iodesystems/raglit/attest/service",
		// The code segmenter's parser: only raglitd's adapter imports it
		// (cmd/raglit/codesegment.go). The root has the interface.
		"github.com/iodesystems/poly-lsp-mcp",
		"github.com/odvcencio/gotreesitter",
		"github.com/smacker/go-tree-sitter",
	}
	for _, pkg := range strings.Fields(string(out)) {
		for _, b := range banned {
			if pkg == b || strings.HasPrefix(pkg, b+"/") {
				t.Errorf("root package imports %s (via the banned %s)", pkg, b)
			}
		}
		if strings.Contains(pkg, "/mcp") || strings.Contains(pkg, "oidc") {
			t.Errorf("root package imports %s", pkg)
		}
	}
}
