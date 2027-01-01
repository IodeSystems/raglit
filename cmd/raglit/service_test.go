package main

import (
	"os"
	"strings"
	"testing"
)

// daemonKeyNotePhrases are the claims both daemon-key texts must make: the
// two key paths reaching a systemd unit, the doctor warning, and the legacy
// key distinction. Phrased without markdown emphasis so they match the raw
// service help and the README once backticks are stripped.
var daemonKeyNotePhrases = []string{
	"does not inherit shell environment",
	"via a provider api_key_file",
	"via the unit environment with --env VAR=… (rendered as Environment= in the unit)",
	"raglit doctor flags an env-only key",
	"top-level api_key in config.json is inline and reaches the daemon",
	"shell-only $RAGLIT_LLM_KEY covers CLI flags only",
}

// normalizeNoteText makes wrapped prose comparable: backticks (markdown in
// the README, absent in the raw help) and line breaks carry no meaning here.
func normalizeNoteText(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "`", "")), " ")
}

// missingDaemonKeyNotePhrases returns the daemon-key claims absent from
// text, in phrase order. A text with no note at all misses every phrase.
func missingDaemonKeyNotePhrases(text string) []string {
	flat := normalizeNoteText(text)
	var missing []string
	for _, want := range daemonKeyNotePhrases {
		if !strings.Contains(flat, want) {
			missing = append(missing, want)
		}
	}
	return missing
}

func checkDaemonKeyNote(t *testing.T, label, text string) {
	t.Helper()
	if strings.TrimSpace(text) == "" {
		t.Fatalf("%s: empty text", label)
	}
	for _, want := range missingDaemonKeyNotePhrases(text) {
		t.Errorf("%s: daemon-key note lacks %q\ntext:\n%s", label, want, normalizeNoteText(text))
	}
}

// readmeDaemonModeSection returns only the README's "## Daemon mode" section,
// so a note elsewhere in the file cannot satisfy this test.
func readmeDaemonModeSection(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	text := string(data)
	start := strings.Index(text, "## Daemon mode\n")
	if start < 0 {
		t.Fatal("README.md has no '## Daemon mode' section")
	}
	rest := text[start+len("## Daemon mode\n"):]
	if end := strings.Index(rest, "\n## "); end >= 0 {
		rest = rest[:end]
	}
	return rest
}

// TestDaemonKeyNoteInReadmeAndServiceHelp proves both published surfaces —
// the README Daemon mode section and `raglit service` help — state the two
// key paths reaching the unit and the legacy key distinction.
func TestDaemonKeyNoteInReadmeAndServiceHelp(t *testing.T) {
	checkDaemonKeyNote(t, "README Daemon mode", readmeDaemonModeSection(t))
	checkDaemonKeyNote(t, "raglit service help", captureStderr(t, serviceUsage))
	// Absence case: a text with no daemon-key note must miss every phrase,
	// so deleting the note from a surface fails the checks above.
	for _, absent := range []string{"", "raglit service install --enable"} {
		if missing := missingDaemonKeyNotePhrases(absent); len(missing) != len(daemonKeyNotePhrases) {
			t.Errorf("note-free text %q: missing %d of %d phrases, want all %d", absent, len(missing), len(daemonKeyNotePhrases), len(daemonKeyNotePhrases))
		}
	}
}
