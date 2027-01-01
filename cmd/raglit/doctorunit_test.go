package main

import (
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/iodesystems/raglit"
)

// A unit written before the flags went POSIX: doctor finds the single-dash
// flags and renders the unit install would write, keeping exec and environment.
func TestDoctorFindsAStaleUnit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "systemd", "user")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := "[Service]\nExecStartPre=/opt/r daemon -check -addr 127.0.0.1:7420,.76 -embed\n" +
		"ExecStart=\"/opt/a b/raglit\" daemon -addr 127.0.0.1:7420,.76 -embed --note \"50%% \\\"x\\\"\"\n" +
		"Environment=RAGLIT_NO_AUTOBUILD=1\n"
	if err := os.WriteFile(filepath.Join(dir, "raglit.service"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	c, ok, err := checkUnit("raglit")
	if !ok || err != nil {
		t.Fatalf("checkUnit: ok=%v err=%v", ok, err)
	}
	if len(c.reasons) == 0 || !strings.Contains(c.reasons[0], "single-dash") {
		t.Errorf("reasons = %q, want the single-dash flags named", c.reasons)
	}
	want := renderUnit("/opt/a b/raglit", []string{"--addr", "127.0.0.1:7420,.76", "--embed", "--note", `50% "x"`},
		[]string{"RAGLIT_NO_AUTOBUILD=1"})
	if c.want != want {
		t.Errorf("rewrite =\n%s\nwant\n%s", c.want, want)
	}

	// The rewrite is stable: a unit install wrote checks clean.
	if err := os.WriteFile(c.path, []byte(c.want), 0o644); err != nil {
		t.Fatal(err)
	}
	if c, _, _ := checkUnit("raglit"); len(c.reasons) != 0 {
		t.Errorf("a freshly rendered unit is stale: %q", c.reasons)
	}
}

// RAGLIT_NO_AUTOSTART is the probe guard: a suppressed invocation must error
// instead of spawning, but a live daemon is still usable, selfUpdate must not
// build, and the rendered unit carries the guard on ExecStartPre only.
func TestNoAutostartGuardErrorsAndExecStartPreCarriesIt(t *testing.T) {
	t.Setenv("RAGLIT_NO_AUTOSTART", "1")
	homeOf := func() raglit.Home { return raglit.Home(t.TempDir()) }

	// The spawn itself is refused, naming the guard — not a generic failure.
	if err := startDaemonDetached("127.0.0.1:1"); err == nil || !strings.Contains(err.Error(), "RAGLIT_NO_AUTOSTART") {
		t.Errorf("startDaemonDetached = %v, want an error naming RAGLIT_NO_AUTOSTART", err)
	}

	// findDaemon reaches the same guard after probing a dead loopback, and
	// ensureDaemon propagates it instead of starting anything.
	if _, err := findDaemon("http://127.0.0.1:1", homeOf); err == nil || !strings.Contains(err.Error(), "RAGLIT_NO_AUTOSTART") {
		t.Errorf("findDaemon = %v, want an error naming RAGLIT_NO_AUTOSTART", err)
	}
	if _, err := ensureDaemon("http://127.0.0.1:1", homeOf); err == nil || !strings.Contains(err.Error(), "RAGLIT_NO_AUTOSTART") {
		t.Errorf("ensureDaemon = %v, want an error naming RAGLIT_NO_AUTOSTART", err)
	}

	// Suppressing spawning is not suppressing use: a live daemon is still
	// returned, with no spawn attempted.
	srv := healthServer(t)
	defer srv.Close()
	if got, err := findDaemon(srv.URL, homeOf); err != nil || got != srv.URL {
		t.Errorf("findDaemon(live) = %q, %v; want %q, nil", got, err, srv.URL)
	}
	if got, err := ensureDaemon(srv.URL, homeOf); err != nil || got != srv.URL {
		t.Errorf("ensureDaemon(live) = %q, %v; want %q, nil", got, err, srv.URL)
	}

	// A probe must not build: the guard disables the one-shot self-update,
	// and clearing it (with the other guards clear) re-enables it.
	old := srcDir
	t.Cleanup(func() { srcDir = old })
	srcDir = "/somewhere"
	t.Setenv("RAGLIT_CHILD", "")
	t.Setenv("RAGLIT_AUTOBUILD_DONE", "")
	t.Setenv("RAGLIT_NO_AUTOBUILD", "")
	if selfUpdateEnabled() {
		t.Error("RAGLIT_NO_AUTOSTART did not suppress selfUpdateEnabled")
	}
	t.Setenv("RAGLIT_NO_AUTOSTART", "")
	if !selfUpdateEnabled() {
		t.Error("clearing RAGLIT_NO_AUTOSTART did not re-enable selfUpdateEnabled")
	}

	// renderUnit puts the guard on ExecStartPre only: as a systemd env-prefix
	// on that command, never on ExecStart and never as a unit Environment.
	unit := renderUnit("/opt/raglit", []string{"--addr", "127.0.0.1:7420"}, []string{"RAGLIT_NO_AUTOBUILD=1"})
	var pre, start string
	for _, l := range strings.Split(unit, "\n") {
		if strings.HasPrefix(l, "ExecStartPre=") {
			pre = l
		}
		if strings.HasPrefix(l, "ExecStart=") {
			start = l
		}
	}
	if want := "ExecStartPre=RAGLIT_NO_AUTOSTART=1 /opt/raglit daemon --check --addr 127.0.0.1:7420"; pre != want {
		t.Errorf("ExecStartPre = %q, want %q", pre, want)
	}
	if want := "ExecStart=/opt/raglit daemon --addr 127.0.0.1:7420"; start != want {
		t.Errorf("ExecStart = %q, want %q (guard must not leak into ExecStart)", start, want)
	}
	if n := strings.Count(unit, "RAGLIT_NO_AUTOSTART"); n != 1 {
		t.Errorf("unit carries RAGLIT_NO_AUTOSTART %d times, want exactly 1 (ExecStartPre only)", n)
	}
	if strings.Contains(unit, "Environment=RAGLIT_NO_AUTOSTART") {
		t.Errorf("guard exported as a unit Environment:\n%s", unit)
	}
}

func TestSplitUnitWordsUndoesQuoteUnit(t *testing.T) {
	in := []string{"/opt/a b/raglit", "daemon", "--x", `a"b\c`, "100%", "plain"}
	var q []string
	for _, w := range in {
		q = append(q, quoteUnit(w))
	}
	got, err := splitUnitWords(strings.Join(q, " "))
	if err != nil || !reflect.DeepEqual(got, in) {
		t.Errorf("splitUnitWords = %q, %v; want %q", got, err, in)
	}
}

// TestDoctorEnvOnlyKeyWarning is the composition test for the env-only-key
// warning: a current unit is written under a TempDir HOME, checkUnit reads
// its Environment= lines back, and both the pure analysis and the text-path
// doctorUnit print are asserted. The warning fires only when the key is
// non-empty in this process, absent or empty in the unit, and rescued by
// neither an inline api_key nor a readable non-empty api_key_file — and
// only for a set role, and only when a unit was read at all.
func TestDoctorEnvOnlyKeyWarning(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("checkUnit only reads a systemd unit on Linux")
	}
	const envName = "RAGLIT_TEST_DOCTOR_KEY"
	strPtr := func(s string) *string { return &s }
	cases := []struct {
		name       string
		role       string // role the provider is set on; "" means unset
		model      string
		provider   raglit.Provider
		doctorEnv  *string // nil: unset in the doctor process
		unitEnvs   []string
		noUnit     bool
		wantWarn   bool
		keyContent string // contents for a provider APIKeyFile of "@keyfile"
	}{
		{
			name: "envOnlyWarns", role: "embed", model: "embed-model",
			provider:  raglit.Provider{BaseURL: "https://example.test/v1", APIKeyEnv: envName},
			doctorEnv: strPtr("env-secret"), unitEnvs: []string{"OTHER=1"}, wantWarn: true,
		},
		{
			name: "visionEnvOnlyWarnsNamingVision", role: "vision", model: "vision-model",
			provider:  raglit.Provider{BaseURL: "https://example.test/v1", APIKeyEnv: envName},
			doctorEnv: strPtr("env-secret"), unitEnvs: nil, wantWarn: true,
		},
		{
			name: "audioEnvOnlyWarnsNamingAudio", role: "audio", model: "audio-model",
			provider:  raglit.Provider{BaseURL: "https://example.test/v1", APIKeyEnv: envName},
			doctorEnv: strPtr("env-secret"), unitEnvs: nil, wantWarn: true,
		},
		{
			name: "unitExportsKey", role: "embed", model: "embed-model",
			provider:  raglit.Provider{BaseURL: "https://example.test/v1", APIKeyEnv: envName},
			doctorEnv: strPtr("env-secret"), unitEnvs: []string{envName + "=unit-secret"},
		},
		{
			name: "unitExportsEmptyValueWarns", role: "embed", model: "embed-model",
			provider:  raglit.Provider{BaseURL: "https://example.test/v1", APIKeyEnv: envName},
			doctorEnv: strPtr("env-secret"), unitEnvs: []string{envName + "="}, wantWarn: true,
		},
		{
			name: "inlineKey", role: "embed", model: "embed-model",
			provider:  raglit.Provider{BaseURL: "https://example.test/v1", APIKey: "inline", APIKeyEnv: envName},
			doctorEnv: strPtr("env-secret"), unitEnvs: nil,
		},
		{
			name: "keyFileRescues", role: "embed", model: "embed-model",
			provider:  raglit.Provider{BaseURL: "https://example.test/v1", APIKeyEnv: envName, APIKeyFile: "@keyfile"},
			doctorEnv: strPtr("env-secret"), unitEnvs: nil, keyContent: "file-secret\n",
		},
		{
			name: "emptyKeyFileWarns", role: "embed", model: "embed-model",
			provider:  raglit.Provider{BaseURL: "https://example.test/v1", APIKeyEnv: envName, APIKeyFile: "@keyfile"},
			doctorEnv: strPtr("env-secret"), unitEnvs: nil, keyContent: "  \n", wantWarn: true,
		},
		{
			name: "missingKeyFileWarns", role: "embed", model: "embed-model",
			provider:  raglit.Provider{BaseURL: "https://example.test/v1", APIKeyEnv: envName, APIKeyFile: "@missing"},
			doctorEnv: strPtr("env-secret"), unitEnvs: nil, wantWarn: true,
		},
		{
			name: "unsetInDoctor", role: "embed", model: "embed-model",
			provider:  raglit.Provider{BaseURL: "https://example.test/v1", APIKeyEnv: envName},
			doctorEnv: nil, unitEnvs: nil,
		},
		{
			name: "unsetRole", role: "embed", model: "",
			provider:  raglit.Provider{BaseURL: "https://example.test/v1", APIKeyEnv: envName},
			doctorEnv: strPtr("env-secret"), unitEnvs: nil,
		},
		{
			name: "noUnitInstalled", role: "embed", model: "embed-model",
			provider:  raglit.Provider{BaseURL: "https://example.test/v1", APIKeyEnv: envName},
			doctorEnv: strPtr("env-secret"), noUnit: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			if tc.doctorEnv == nil {
				old, had := os.LookupEnv(envName)
				if err := os.Unsetenv(envName); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if had {
						os.Setenv(envName, old)
					} else {
						os.Unsetenv(envName)
					}
				})
			} else {
				t.Setenv(envName, *tc.doctorEnv)
			}
			provider := tc.provider
			switch provider.APIKeyFile {
			case "@keyfile":
				f := filepath.Join(t.TempDir(), "key")
				if err := os.WriteFile(f, []byte(tc.keyContent), 0o600); err != nil {
					t.Fatal(err)
				}
				provider.APIKeyFile = f
			case "@missing":
				provider.APIKeyFile = filepath.Join(t.TempDir(), "absent-key")
			}
			cfg := raglit.Config{Providers: map[string]raglit.Provider{"prov": provider}}
			switch tc.role {
			case "embed":
				cfg.EmbedProvider, cfg.EmbedModel = "prov", tc.model
			case "vision":
				cfg.VisionProvider, cfg.VisionModel = "prov", tc.model
			case "audio":
				cfg.AudioProvider, cfg.AudioModel = "prov", tc.model
			}

			if !tc.noUnit {
				dir := filepath.Join(home, ".config", "systemd", "user")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				unit := renderUnit("/opt/raglit", []string{"--addr", "127.0.0.1:7420"}, tc.unitEnvs)
				if err := os.WriteFile(filepath.Join(dir, "raglit.service"), []byte(unit), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			c, ok, err := checkUnit("raglit")
			if tc.noUnit {
				if ok || err != nil {
					t.Fatalf("checkUnit with no unit: ok=%v err=%v, want ok=false err=nil", ok, err)
				}
			} else {
				if !ok || err != nil {
					t.Fatalf("checkUnit: ok=%v err=%v", ok, err)
				}
				if !reflect.DeepEqual(c.envs, tc.unitEnvs) {
					t.Fatalf("checkUnit envs = %q, want %q", c.envs, tc.unitEnvs)
				}
				got := envOnlyKeyWarnings(cfg, c.envs)
				if tc.wantWarn {
					if len(got) != 1 {
						t.Fatalf("envOnlyKeyWarnings = %q, want one warning", got)
					}
					for _, want := range []string{tc.role, envName, "api_key_file", "raglit service install --env " + envName + "="} {
						if !strings.Contains(got[0], want) {
							t.Errorf("warning %q does not name %q", got[0], want)
						}
					}
				} else if len(got) != 0 {
					t.Errorf("envOnlyKeyWarnings = %q, want no warning", got)
				}
			}

			// The text path: doctorUnit prints the warning exactly when the
			// pure analysis says so, and prints nothing at all with no unit.
			oldStdout := os.Stdout
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			os.Stdout = w
			doctorUnit(cfg, false)
			w.Close()
			os.Stdout = oldStdout
			out, _ := io.ReadAll(r)
			if tc.wantWarn && !strings.Contains(string(out), "api_key_file") {
				t.Errorf("doctorUnit output %q has no env-only-key warning", out)
			}
			if !tc.wantWarn && strings.Contains(string(out), "api_key_file") {
				t.Errorf("doctorUnit output %q has an env-only-key warning, want none", out)
			}
		})
	}
}
