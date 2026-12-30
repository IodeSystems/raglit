package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A module under an allowed license passes and keeps its NOTICE; copyleft and
// unrecognised text fail.
func TestGoModule(t *testing.T) {
	mod := func(files map[string]string) string {
		d := t.TempDir()
		for n, body := range files {
			if err := os.WriteFile(filepath.Join(d, n), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}
	p, probs := goModule("ex/ok", "v1", mod(map[string]string{
		"LICENSE": "Apache License, Version 2.0, January 2004",
		"NOTICE":  "Copyright Example",
	}))
	if len(probs) != 0 || p.License != "Apache-2.0" || len(p.Texts) != 2 {
		t.Fatalf("allowed module: %+v %v", p, probs)
	}
	for name, body := range map[string]string{
		"gpl":     "GNU GENERAL PUBLIC LICENSE Version 3",
		"unknown": "All rights reserved.",
	} {
		if _, probs := goModule("ex/"+name, "v1", mod(map[string]string{"LICENSE": body})); len(probs) != 1 {
			t.Errorf("%s: problems %v, want one", name, probs)
		}
	}
	if _, probs := goModule("ex/none", "v1", mod(nil)); len(probs) != 1 || !strings.Contains(probs[0], "no license file") {
		t.Errorf("no license file: %v", probs)
	}
}

// extraNotices carries poly-lsp-mcp's THIRD_PARTY_NOTICES through the same
// classify + allow-list path as a license file: an MIT extra file is carried,
// a copyleft or unrecognised one is a problem, and modules with no entry are
// untouched even if they ship such a file.
func TestGoModuleExtraNotices(t *testing.T) {
	const poly = "github.com/iodesystems/poly-lsp-mcp"
	mod := func(files map[string]string) string {
		d := t.TempDir()
		for n, body := range files {
			if err := os.WriteFile(filepath.Join(d, n), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}
	mit := "Permission is hereby granted, free of charge, to any person"
	license := "MIT License\n\nCopyright (c) poly-lsp-mcp authors\n\n" + mit

	p, probs := goModule(poly, "v0.5.4", mod(map[string]string{
		"LICENSE": license,
		"THIRD_PARTY_NOTICES": "Copyright (c) Grammar Author, Go grammar\n\n" +
			"Permission is hereby granted, free of charge, to any person",
	}))
	if len(probs) != 0 {
		t.Fatalf("MIT extra file: problems %v", probs)
	}
	if p.License != "MIT" || len(p.Texts) != 2 {
		t.Fatalf("MIT extra file: %+v, want license MIT and 2 texts", p)
	}
	if p.Texts[1].File != "THIRD_PARTY_NOTICES" || !strings.Contains(p.Texts[1].Body, "Copyright (c) Grammar Author") {
		t.Fatalf("MIT extra file: second text = %+v, want THIRD_PARTY_NOTICES with grammar copyright", p.Texts[1])
	}

	for name, body := range map[string]string{
		"gpl":     "GNU GENERAL PUBLIC LICENSE Version 3",
		"unknown": "All rights reserved.",
	} {
		p, probs := goModule(poly, "v1", mod(map[string]string{
			"LICENSE":             license,
			"THIRD_PARTY_NOTICES": body,
		}))
		if len(probs) != 1 || !strings.Contains(probs[0], "THIRD_PARTY_NOTICES") {
			t.Errorf("%s extra file: problems %v, want one naming THIRD_PARTY_NOTICES", name, probs)
		}
		if p.License != "MIT" {
			t.Errorf("%s extra file: license %q, want MIT (extra text must not set it)", name, p.License)
		}
	}

	// No entry: a THIRD_PARTY_NOTICES file is not read at all, so even a
	// copyleft one in another module is neither carried nor a problem.
	p, probs = goModule("ex/other", "v1", mod(map[string]string{
		"LICENSE":             license,
		"THIRD_PARTY_NOTICES": "GNU GENERAL PUBLIC LICENSE Version 3",
	}))
	if len(probs) != 0 || len(p.Texts) != 1 {
		t.Fatalf("module without entry: %+v %v, want only its LICENSE", p, probs)
	}

	// An entry naming a missing file fails rather than silently dropping it.
	if _, probs := goModule(poly, "v1", mod(map[string]string{"LICENSE": license})); len(probs) != 1 || !strings.Contains(probs[0], "THIRD_PARTY_NOTICES") {
		t.Errorf("missing extra file: problems %v, want one naming THIRD_PARTY_NOTICES", probs)
	}
}

// A nested license under a different license is classified and reported
// by its relative path, and rendered under that heading, while the
// top-level license still sets the module's license and a nested NOTICE
// is still bypassed.
func TestGoModuleNestedLicenseFiles(t *testing.T) {
	mod := func(files map[string]string) string {
		d := t.TempDir()
		for n, body := range files {
			p := filepath.Join(d, n)
			if dir := filepath.Dir(p); dir != d {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}
	mit := "Permission is hereby granted, free of charge, to any person"

	p, probs := goModule("ex/nested", "v1", mod(map[string]string{
		"LICENSE":              mit,
		"vendor/foo/LICENSE":   "GNU GENERAL PUBLIC LICENSE Version 3",
		"vendor/foo/NOTICE":    "GNU GENERAL PUBLIC LICENSE Version 3",
		"vendor/foo/README.md": "GNU GENERAL PUBLIC LICENSE Version 3",
	}))
	if len(probs) != 1 || !strings.Contains(probs[0], "vendor/foo/LICENSE") ||
		!strings.Contains(probs[0], "GPL") || !strings.Contains(probs[0], "not on the allow-list") {
		t.Fatalf("nested GPL: problems %v, want one naming vendor/foo/LICENSE and GPL", probs)
	}
	if p.License != "MIT" {
		t.Fatalf("nested GPL: license %q, want MIT from the top-level file", p.License)
	}
	if len(p.Texts) != 3 {
		t.Fatalf("nested GPL: texts %+v, want top LICENSE plus nested LICENSE and NOTICE", p.Texts)
	}
	if p.Texts[0].File != "LICENSE" || p.Texts[1].File != "vendor/foo/LICENSE" || p.Texts[2].File != "vendor/foo/NOTICE" {
		t.Fatalf("nested GPL: text files = %q, %q, %q, want LICENSE, vendor/foo/LICENSE, vendor/foo/NOTICE",
			p.Texts[0].File, p.Texts[1].File, p.Texts[2].File)
	}
	rendered := string(render([]pkg{p}))
	if !strings.Contains(rendered, "### vendor/foo/LICENSE") || !strings.Contains(rendered, "### LICENSE") {
		t.Fatalf("rendered notices missing relative-path heading:\n%s", rendered)
	}

	// A subdirectory sorting before LICENSE (A/ < LICENSE byte-wise)
	// must still not set the module's license: top-level files classify
	// first, so the nested GPL is a problem naming A/LICENSE but
	// p.License stays MIT. WalkDir alone descends into A/ before visiting
	// the top-level LICENSE, so this fails without top-level-first
	// ordering.
	p, probs = goModule("ex/nested-first", "v1", mod(map[string]string{
		"LICENSE":   mit,
		"A/LICENSE": "GNU GENERAL PUBLIC LICENSE Version 3",
	}))
	if len(probs) != 1 || !strings.Contains(probs[0], "A/LICENSE") ||
		!strings.Contains(probs[0], "GPL") || !strings.Contains(probs[0], "not on the allow-list") {
		t.Fatalf("nested-first GPL: problems %v, want one naming A/LICENSE and GPL", probs)
	}
	if p.License != "MIT" {
		t.Fatalf("nested-first GPL: license %q, want MIT from the top-level file", p.License)
	}
	if len(p.Texts) != 2 || p.Texts[0].File != "LICENSE" || p.Texts[1].File != "A/LICENSE" {
		t.Fatalf("nested-first GPL: texts %+v, want LICENSE first, then A/LICENSE", p.Texts)
	}

	// The npm collector uses the same relative-path walk: nested license
	// and NOTICE files are collected, other files are not.
	texts, _, err := collectLicenseTexts(mod(map[string]string{
		"LICENSE":        mit,
		"lib/LICENSE.md": "Apache License, Version 2.0",
		"lib/NOTICE":     "Copyright Example",
		"lib/index.js":   "Permission is hereby granted, free of charge",
	}))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, txt := range texts {
		got = append(got, txt.File)
	}
	want := []string{"LICENSE", "lib/LICENSE.md", "lib/NOTICE"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("collectLicenseTexts files = %v, want %v", got, want)
	}
}

func TestNPMAllowed(t *testing.T) {
	for expr, want := range map[string]bool{
		"MIT": true, "(MIT OR GPL-3.0)": true, "MIT AND BSD-3-Clause": true,
		"GPL-3.0": false, "MIT AND GPL-3.0": false, "": false, "SEE LICENSE IN LICENSE": false,
	} {
		if got := npmAllowed(expr); got != want {
			t.Errorf("npmAllowed(%q) = %v, want %v", expr, got, want)
		}
	}
}
