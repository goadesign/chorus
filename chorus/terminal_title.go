// This file updates the presentation of a verified local terminal after an
// agent receives a name. The desktop has no authority over the registration.
package chorus

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// TerminalTitles updates one pane found through the desktop's local layout.
// An absent or ambiguous pane returns an empty string.
type TerminalTitles interface {
	PaneForTerminal(ctx context.Context, terminal string) (string, error)
	SetPaneTitle(ctx context.Context, pane, title string) error
}

// WithTerminalTitles enables best-effort title updates on a committed name
// change. Without a verified terminal, Chorus leaves the title alone.
func WithTerminalTitles(titles TerminalTitles) Option {
	return func(s *Service) { s.terminalTitles = titles }
}

// refreshTerminalTitle updates only the pane still attached to the verified
// program. The participant lease serializes title dispatches across replicas.
// The caller supplies the process captured before the name was committed.
func (s *Service) refreshTerminalTitle(ctx context.Context, sw *swarmHandle, key, name, terminal, owner string) {
	if s.terminalTitles == nil || s.terminalBindings == nil || terminal == "" || owner == "" {
		return
	}
	ctx, span := s.tracer.Start(ctx, "chorus.hc.name_title")
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	pane, err := s.terminalTitles.PaneForTerminal(ctx, terminal)
	if err != nil || pane == "" {
		finishSpan(span, err)
		return
	}
	currentOwner, matched, err := s.terminalBindings.OwnerIdentity(ctx, terminal, sw.name, key)
	if err != nil || !matched || currentOwner != owner {
		finishSpan(span, err)
		return
	}
	model, _ := sw.state.Get(modelMapKey(key))
	err = s.terminalTitles.SetPaneTitle(ctx, pane, nameTitle(name, model))
	finishSpan(span, err)
}

// nameTitle presents the assigned spelling in words, with the reported model
// beside it. Products without a known short title keep their reported model.
func nameTitle(name, model string) string {
	words := strings.FieldsFunc(name, func(r rune) bool { return r == '-' || r == '_' })
	for i, word := range words {
		r, size := utf8.DecodeRuneInString(word)
		words[i] = string(unicode.ToUpper(r)) + word[size:]
	}
	return strings.Join(words, " ") + " · " + modelTitle(model)
}

// solTitle matches the exact model designation for the short Sol title.
var solTitle = regexp.MustCompile(`^gpt-([0-9]+\.[0-9]+)-sol$`)

// modelTitle uses a short label only when the reported model specifies both
// the Sol variant and its exact version.
func modelTitle(model string) string {
	if label := solTitle.FindStringSubmatch(strings.ToLower(model)); len(label) == 2 {
		return "Sol " + label[1]
	}
	return model
}
