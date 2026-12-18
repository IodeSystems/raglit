// Command t is raglit's committed test entry point.
//
//	t list   print every test name in the repository, one per line, qualified
//	         by its package import path — and run none of them
//	t run    run the whole suite; one result line per test on stdout
//
// It exists so a run can be OBSERVED. `list` answers "what would run" without
// running it, which is the half a dry check needs; `run` answers "what ran and
// what did each do", one line per test, rather than a single pass/fail for the
// whole tree.
//
// Both verbs are thin wrappers over `go test` and nothing else: they inherit the
// parent environment untouched, so GOWORK, GOFLAGS, the module proxy and any
// DSN a test reads are whatever the caller set. There are no defaults here to
// invent.
package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

const usage = `usage: t <verb>

  list   print every test name in the repository, one per line, and run none
  run    run the whole suite, printing one result line per test
`

func main() {
	verb := "run" // a bare `t` is a run: the entry point's default is the suite
	if len(os.Args) > 1 {
		verb = os.Args[1]
	}
	var err error
	switch verb {
	case "list":
		err = list()
	case "run":
		err = run()
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "t:", err)
		os.Exit(1)
	}
}

// list prints one qualified test name per line and runs nothing.
//
// `go test -list` does not execute a test, so the only way to know WHICH package
// a name belongs to is the `ok <pkgpath>` summary line that follows it. A bare
// name with no summary line behind it is output this parser does not understand,
// and guessing a package for it would be worse than stopping: the name goes to
// stderr and the exit is non-zero.
func list() error {
	cmd := exec.Command("go", "test", "-list", ".*", "./...")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		// A list that failed must fail loudly; an empty list would read as
		// "this repository has no tests".
		return fmt.Errorf("go test -list: %w", err)
	}

	var lines []string
	var pending []string
	sc := bufio.NewScanner(&out)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 {
			continue
		}
		switch f[0] {
		case "ok":
			if len(f) < 2 {
				return fmt.Errorf("go test -list: summary line without a package: %q", strings.Join(f, " "))
			}
			for _, name := range pending {
				lines = append(lines, f[1]+"."+name)
			}
			pending = pending[:0]
		case "?":
			// `? <pkg> [no test files]`: nothing was listed, so nothing is owed.
			if len(pending) != 0 {
				return fmt.Errorf("go test -list: names with no summary line: %q", strings.Join(pending, " "))
			}
		default:
			pending = append(pending, f[0])
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("go test -list: reading output: %w", err)
	}
	if len(pending) != 0 {
		return fmt.Errorf("go test -list: names with no summary line: %q", strings.Join(pending, " "))
	}

	w := bufio.NewWriter(os.Stdout)
	for _, l := range lines {
		fmt.Fprintln(w, l)
	}
	return w.Flush()
}

// run runs the whole suite, one package at a time, and prints one result line
// per test: `<pkgpath>.<TestName> <pass|fail|skip>`.
//
// Per package, not one `./...` run. A single run over all packages interleaves
// their output and its `--- PASS` lines carry no package path, so the names
// cannot be qualified afterwards; running package by package is what makes the
// qualification a fact rather than a guess.
//
// The raw verbose output goes to stderr, where a reader expects build and test
// noise. stdout stays exactly one line per test and nothing else, so it can be
// counted or diffed.
func run() error {
	pkgs, err := goList()
	if err != nil {
		return err
	}
	failed := false
	for _, pkg := range pkgs {
		bad, err := runPackage(pkg)
		if err != nil {
			return fmt.Errorf("%s: %w", pkg, err)
		}
		if bad {
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
	return nil
}

// goList is the package set the suite covers: every package under the module.
func goList() ([]string, error) {
	cmd := exec.Command("go", "list", "./...")
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("go list: %w: %s", err, strings.TrimSpace(errb.String()))
	}
	var pkgs []string
	for _, l := range strings.Split(out.String(), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			pkgs = append(pkgs, l)
		}
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("go list ./... named no packages")
	}
	return pkgs, nil
}

// resultRe matches a per-test result line, subtests indented and all.
var resultRe = regexp.MustCompile(`^\s*--- (PASS|FAIL|SKIP): (\S+)`)

// runPackage runs one package's tests verbosely and reports whether anything
// failed. It never returns the outcome as an error: a failing test is a result,
// not a breakdown of the entry point.
func runPackage(pkg string) (bool, error) {
	cmd := exec.Command("go", "test", "-v", pkg)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, err
	}
	if err := cmd.Start(); err != nil {
		return false, err
	}

	failed := false
	w := bufio.NewWriter(os.Stdout)
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		fmt.Fprintln(os.Stderr, line) // raw verbose output, verbatim
		if m := resultRe.FindStringSubmatch(line); m != nil {
			if m[1] == "FAIL" {
				failed = true
			}
			fmt.Fprintf(w, "%s.%s %s\n", pkg, m[2], strings.ToLower(m[1]))
		}
	}
	if err := sc.Err(); err != nil && err != io.EOF {
		_ = w.Flush()
		return false, fmt.Errorf("reading go test -v output: %w", err)
	}
	if err := w.Flush(); err != nil {
		return false, err
	}
	if err := cmd.Wait(); err != nil {
		// A build failure or a panic exits non-zero without a `--- FAIL` line
		// for every test in it. The exit status is the suite's answer.
		return true, nil
	}
	return failed, nil
}
