// This file keeps coding-client details in adapters and named fixtures.
package main

import (
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

var (
	// acronymBoundary splits client identifiers such as CODEXThread into words.
	acronymBoundary = regexp.MustCompile(`([A-Z])([A-Z][a-z])`)
	// camelBoundary splits ordinary camel case without treating decodeXML as Codex.
	camelBoundary = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	// gptModelName recognizes standalone model IDs and display names.
	gptModelName = regexp.MustCompile(`^gpt-[0-9][a-z0-9]*([.-][a-z0-9]+)*( [a-z0-9]+)?$`)
)

// checkProviderCode reports client-specific identifiers and string literals
// outside the implementation files that own those details. Schema and
// architecture documents can describe the available clients.
func checkProviderCode(name string, fset *token.FileSet, file *ast.File) error {
	if !strings.HasPrefix(name, "chorus/") && !strings.HasPrefix(name, "cmd/chorus/") &&
		!strings.HasPrefix(name, "internal/") {
		return nil
	}
	if providerOwnedFile(name) {
		return nil
	}

	var findings []error
	reported := make(map[int]bool)
	ast.Inspect(file, func(node ast.Node) bool {
		var value string
		switch n := node.(type) {
		case *ast.Ident:
			value = n.Name
		case *ast.BasicLit:
			if n.Kind == token.STRING {
				value, _ = strconv.Unquote(n.Value)
			}
		}
		if provider := providerReference(value); provider != "" {
			pos := fset.Position(node.Pos())
			if !reported[pos.Line] {
				reported[pos.Line] = true
				findings = append(findings, fmt.Errorf("%s: keep %s details in the owning adapter or fixture", pos, provider))
			}
		}
		return true
	})
	return errors.Join(findings...)
}

// providerOwnedFile identifies the adapter packages, CLI setup, and named
// integration fixtures that intentionally exercise specific coding clients.
// The line-budget check still applies to all of these files.
func providerOwnedFile(name string) bool {
	switch {
	case strings.HasPrefix(name, "chorus/internal/caller/"),
		strings.HasPrefix(name, "chorus/hcdriver/"),
		strings.HasPrefix(name, "cmd/chorus/internal/wake/"),
		strings.HasPrefix(name, "internal/watchhint/"):
		return true
	}
	switch name {
	case "cmd/chorus/antigravity_setup.go", "cmd/chorus/demo_data.go",
		"cmd/chorus/herdr_agent_launch.go", "cmd/chorus/herdr_titles.go", "cmd/chorus/setup.go", "cmd/chorus/team.go",
		"cmd/chorus/terminal_claim.go", "cmd/chorus/watch_codex.go":
		return true
	case "chorus/codex_origin_test.go", "chorus/departure_request_test.go",
		"chorus/directed_wake_test.go", "chorus/launcher_test.go",
		"chorus/native_watch_hint_test.go", "chorus/registration_commit_test.go",
		"chorus/swarm_directory_test.go", "chorus/terminal_read_test.go",
		"chorus/terminal_title_test.go",
		"chorus/view_test.go", "chorus/wake_offer_test.go", "chorus/watch_shutdown_test.go",
		"cmd/chorus/antigravity_setup_test.go", "cmd/chorus/daemon_owner_test.go",
		"cmd/chorus/daemon_test.go", "cmd/chorus/demo_test.go", "cmd/chorus/hc_driver_test.go",
		"cmd/chorus/herdr_agent_launch_test.go", "cmd/chorus/herdr_helper_wire_test.go",
		"cmd/chorus/main_test.go", "cmd/chorus/setup_test.go", "cmd/chorus/stdio_test.go",
		"cmd/chorus/team_test.go", "cmd/chorus/terminal_claim_test.go",
		"cmd/chorus/watch_codex_test.go", "cmd/chorus/watch_lease_test.go":
		return true
	}
	return false
}

// providerReference recognizes distinctive provider terms. A pagination or
// unread cursor has the same spelling as the client, so only unambiguous
// Cursor configuration and executable names qualify.
func providerReference(value string) string {
	lower := strings.ToLower(value)
	if lower == ".cursor" || strings.Contains(lower, ".cursor/") || strings.Contains(lower, "cursor-agent") ||
		strings.HasPrefix(value, "CURSOR_") {
		return "Cursor"
	}
	if gptModelName.MatchString(lower) {
		return "GPT model"
	}
	for _, marker := range []string{"hc_terminal_id", "herdr-app", "herdr_app_home"} {
		if strings.Contains(lower, marker) {
			return "Herdr"
		}
	}
	words := acronymBoundary.ReplaceAllString(value, "${1} ${2}")
	words = camelBoundary.ReplaceAllString(words, "${1} ${2}")
	for _, word := range strings.FieldsFunc(words, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	}) {
		switch strings.ToLower(word) {
		case "antigravity", "claude", "codex", "copilot", "gemini", "windsurf", "vscode":
			return strings.ToLower(word)
		}
	}
	return ""
}
