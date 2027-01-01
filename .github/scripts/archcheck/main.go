// Command archcheck checks file size and provider-specific code in Chorus.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// maxGoLines is the ceiling for a new handwritten Go file, including tests.
const maxGoLines = 1000

// main compares the proposed changes with their target commit.
func main() {
	base := flag.String("base", "origin/main", "Git revision receiving the proposed changes")
	flag.Parse()
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := checkRepo(*base); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("Chorus architecture checks passed")
}

// checkRepo checks tracked Go files and local additions from the repository root.
func checkRepo(base string) error {
	revision, err := gitOutput("rev-parse", "--verify", "--end-of-options", base+"^{commit}")
	if err != nil {
		return fmt.Errorf("resolve comparison commit %q: %w", base, err)
	}
	commit := strings.TrimSpace(string(revision))
	names, err := gitOutput("ls-files", "--cached", "--others", "--exclude-standard", "--deduplicate", "-z", "--", "*.go")
	if err != nil {
		return err
	}
	var findings []error
	for _, name := range strings.Split(string(names), "\x00") {
		if name == "" || skipDirectory(name) {
			continue
		}
		raw, err := os.ReadFile(filepath.FromSlash(name))
		if errors.Is(err, os.ErrNotExist) {
			// The index can still list a file removed in the working directory.
			continue
		}
		if err != nil {
			findings = append(findings, err)
			continue
		}
		if err := checkFile(name, raw, func() ([]byte, error) {
			return fileAt(commit, name)
		}); err != nil {
			findings = append(findings, err)
		}
	}
	return errors.Join(findings...)
}

// checkFile skips recognized generated sources and checks the two independent
// rules for a handwritten file. Only a file over the limit needs its old text.
func checkFile(name string, raw []byte, readBase func() ([]byte, error)) error {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, name, raw, parser.ParseComments)
	if err != nil {
		return err
	}
	if ast.IsGenerated(file) {
		return nil
	}
	var budgetErr error
	lines := countLines(raw)
	if lines > maxGoLines {
		before, err := readBase()
		beforeLines := countLines(before)
		switch {
		case err != nil:
			budgetErr = fmt.Errorf("%s: read the base file to check its line limit: %w", name, err)
		case bytes.Equal(raw, before), lines < beforeLines:
			// An existing oversized file may stay untouched or get smaller.
		case beforeLines > maxGoLines:
			budgetErr = fmt.Errorf("%s: reduce this file below its previous %d lines (now %d)", name, beforeLines, lines)
		default:
			budgetErr = fmt.Errorf("%s: %d lines exceeds the handwritten Go limit of %d", name, lines, maxGoLines)
		}
	}
	return errors.Join(budgetErr, checkProviderCode(name, fset, file))
}

// skipDirectory excludes generated Go trees and vendored dependencies.
func skipDirectory(name string) bool {
	return strings.HasPrefix(name, "gen/") || slices.Contains(strings.Split(name, "/"), "vendor")
}

// countLines counts a final line even if it lacks a newline.
func countLines(raw []byte) int {
	lines := bytes.Count(raw, []byte{'\n'})
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		lines++
	}
	return lines
}

// fileAt reads the same path at the target revision. A new path has no prior
// file to inherit a larger budget from.
func fileAt(commit, name string) ([]byte, error) {
	entry, err := gitOutput("--literal-pathspecs", "ls-tree", "-z", commit, "--", name)
	if err != nil || len(entry) == 0 {
		return nil, err
	}
	return gitOutput("show", commit+":"+name)
}

// gitOutput runs a read-only Git query without opening a terminal prompt.
func gitOutput(args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	output, err := cmd.Output()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, bytes.TrimSpace(exitErr.Stderr))
	}
	return output, err
}
