// This file saves a person's explicit choice to stop seeing a question in the
// dashboard's question list while keeping the message available for replies.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	genview "github.com/goadesign/chorus/gen/view"
)

// prefixQuestionDismissals identifies viewer-specific fields in the swarm map.
const prefixQuestionDismissals = "dismissed-questions:"

// DismissQuestions saves only the addressed entries named by the local viewer.
// Retries can repeat an earlier batch safely, including after part of it saved.
func (v *viewService) DismissQuestions(ctx context.Context, p *genview.DismissQuestionsPayload) error {
	ctx, span := startToolSpan(ctx, v.svc.tracer, "dashboard.dismiss_questions", p.Swarm, p.Viewer)
	err := v.dismissQuestions(ctx, p.Swarm, p.Viewer, p.Questions)
	finishSpan(span, err)
	switch {
	case errors.Is(err, errInvalidViewer):
		return genview.MakeInvalidViewer(err)
	case errors.Is(err, errInvalidPosition):
		return genview.MakeInvalidPosition(err)
	default:
		return err
	}
}

// dismissQuestions keeps batches ordered and guards the viewer's handle while
// each original conversation verifies and saves its own entries.
func (v *viewService) dismissQuestions(
	ctx context.Context, swarm, viewer string, questions []*genview.QuestionPosition,
) error {
	if strings.EqualFold(viewer, "all") {
		return errInvalidViewer
	}
	bySource := make(map[string][]*genview.MessagePosition)
	for _, question := range questions {
		if strings.HasPrefix(question.Source, "@") && question.Source != "@"+viewer {
			return errInvalidPosition
		}
		bySource[question.Source] = append(bySource[question.Source], question.Position)
	}
	sw, err := v.openBoundSwarm(ctx, swarm)
	if err != nil || sw == nil {
		return err
	}
	ctx, release, err := acquireHandleLease(ctx, sw.rdb, viewer)
	if err != nil {
		return err
	}
	defer release()
	if err := sw.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync swarm before dismissing questions: %w", err)
	}
	snap := sw.state.Map()
	bindings, err := sw.rosterBindings(ctx, snap)
	if err != nil {
		return err
	}
	claimed, err := sw.dashboardViewerClaimed(ctx, snap, viewer, sw.clock(), bindings)
	if err != nil {
		return err
	}
	if claimed {
		return errInvalidViewer
	}
	for _, source := range slices.Sorted(maps.Keys(bySource)) {
		if err := sw.saveQuestionDismissals(ctx, viewer, source, bySource[source]); err != nil {
			return err
		}
	}
	return nil
}

// saveQuestionDismissals retains the viewer's saved choices only for entries
// still in this stream generation. It adds only the exact published messages
// addressed to the viewer. The source lease orders writes with stream changes.
func (sw *swarmHandle) saveQuestionDismissals(
	ctx context.Context, viewer, source string, positions []*genview.MessagePosition,
) error {
	ctx, release, err := sw.acquireTargetLease(ctx, source)
	if err != nil {
		return err
	}
	defer release()
	if err := sw.state.Sync(ctx); err != nil {
		return fmt.Errorf("sync question source %s: %w", source, err)
	}
	events, generation, err := sw.snapshotTarget(ctx, source)
	if err != nil || len(events) == 0 {
		return err
	}
	requested := make(map[string]struct{}, len(positions))
	for _, position := range positions {
		if position.Generation == generation {
			requested[position.Anchor] = struct{}{}
		}
	}
	if len(requested) == 0 {
		return nil
	}

	key := questionDismissalsKey(viewer, source)
	raw, _ := sw.state.Get(key)
	saved := dashboardEntrySet(raw, generation)
	retained := make(map[string]struct{}, len(saved))
	headRaw, _ := sw.state.Get(headMapKey(source))
	head := parseSeq(headRaw)
	channel := strings.HasPrefix(source, "#")
	pinSeq := 0
	if channel {
		pin, _ := sw.state.Get(pinMapKey(source))
		if current, ok := readChannelPin(pin); ok {
			pinSeq = current.Seq
		}
	}
	for _, entry := range events {
		id := entry.ID()
		if _, dismissed := saved[id]; dismissed {
			retained[id] = struct{}{}
			continue
		}
		if _, selected := requested[id]; !selected {
			continue
		}
		message, ok := decodeStoredEntry(ctx, entry, source)
		if !ok || message.Seq <= 0 || message.Seq > head {
			continue
		}
		addressed := channel && channelAddressesViewer(message, viewer, pinSeq) ||
			!channel && !message.writtenByChorus() && message.Sender != viewer
		if !addressed {
			return errInvalidPosition
		}
		retained[id] = struct{}{}
	}
	if maps.Equal(retained, saved) {
		return nil
	}
	value := generation + ":" + strings.Join(slices.Sorted(maps.Keys(retained)), " ")
	if _, err := sw.state.SetAndWait(ctx, key, value); err != nil {
		return fmt.Errorf("save dismissed questions for %s: %w", source, err)
	}
	return nil
}

// appendQuestionDismissals projects saved choices only for messages already in
// the viewer's snapshot, which holds only published messages. Callers supply
// the original inbox for associated DMs.
func appendQuestionDismissals(
	attention *genview.DashboardAttention, snap map[string]string, source, generation string,
	messages []storedMessage,
) {
	saved := dashboardEntrySet(snap[questionDismissalsKey(attention.Viewer, source)], generation)
	if len(saved) == 0 {
		return
	}
	for _, message := range messages {
		if _, dismissed := saved[message.entryID]; dismissed {
			attention.DismissedQuestions = append(attention.DismissedQuestions, &genview.QuestionPosition{
				Source: source,
				Position: &genview.MessagePosition{
					Generation: generation, Anchor: message.entryID,
				},
			})
		}
	}
}

// questionDismissalsKey keeps choices private to one viewer and ends in the
// original source so channel removal retires all of that channel's choices.
func questionDismissalsKey(viewer, source string) string {
	return prefixQuestionDismissals + viewer + ":" + source
}
