// This file saves which direct questions a person answered with an exact
// reply from the dashboard. The reply is stored in the asker's inbox, which a
// busy agent fills faster than the person's own inbox, so the reply can be
// trimmed while the question is still retained. Each saved answer names the
// question and the number of its reply in the asker's inbox. Every send to
// that inbox stores its message, then matches the saved answers to the
// replies its head write is about to publish, and then publishes. So a
// question counts as answered exactly when a reply to it is published while
// the inbox still holds it, it keeps one answer however many replies follow,
// and it stays answered after the reply is trimmed.
package chorus

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/trace"

	genview "github.com/goadesign/chorus/gen/view"
)

// dashboardAnswer is one saved exact reply from a person to a question in
// their own inbox.
type dashboardAnswer struct {
	// question is the answered entry of the person's own inbox.
	question messagePosition
	// inbox is the asker's inbox ("@handle"), which stores the reply.
	inbox string
	// replySeq is the reply's number in inbox.
	replySeq int
}

// prefixAnsweredQuestions identifies each person's saved answers in the swarm
// map. Each key holds a list of values written by dashboardAnswer.encode.
const prefixAnsweredQuestions = "answered-questions:"

// appendAnsweredQuestions lists the viewer's answered questions among
// messages, the published messages of the viewer's own inbox in generation. A
// saved answer counts once its reply is published, that is once the head of
// the asker's inbox reaches the reply's number. Inbox heads and numbers last as
// long as the swarm, so the answer still counts after the reply is trimmed. A
// saved answer whose question left the inbox, or belongs to an earlier
// generation of it, is not listed.
func appendAnsweredQuestions(
	ctx context.Context, attention *genview.DashboardAttention, snap map[string]string,
	generation string, messages []storedMessage,
) {
	answered := map[string]struct{}{}
	for _, answer := range savedAnswers(ctx, snap[answeredQuestionsKey(attention.Viewer)]) {
		if answer.question.Generation == generation && parseSeq(snap[headMapKey(answer.inbox)]) >= answer.replySeq {
			answered[answer.question.Anchor] = struct{}{}
		}
	}
	for _, message := range messages {
		if _, ok := answered[message.entryID]; ok {
			attention.AnsweredQuestions = append(attention.AnsweredQuestions, &genview.MessagePosition{
				Generation: generation, Anchor: message.entryID,
			})
		}
	}
}

// answeredQuestionsKey keeps one person's answers private to that person.
func answeredQuestionsKey(person string) string {
	return prefixAnsweredQuestions + person
}

// savedAnswers decodes raw, the saved list of one person's answers. A value
// that cannot be decoded answers nothing, and the span of ctx records it.
func savedAnswers(ctx context.Context, raw string) []dashboardAnswer {
	if raw == "" {
		return nil
	}
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		trace.SpanFromContext(ctx).RecordError(fmt.Errorf("decode saved answers: %w", err))
		return nil
	}
	answers := make([]dashboardAnswer, 0, len(values))
	for _, value := range values {
		answer, err := parseDashboardAnswer(value)
		if err != nil {
			trace.SpanFromContext(ctx).RecordError(err)
			continue
		}
		answers = append(answers, answer)
	}
	return answers
}

// parseDashboardAnswer reads one value written by dashboardAnswer.encode.
func parseDashboardAnswer(value string) (dashboardAnswer, error) {
	fields := strings.Fields(value)
	if len(fields) != 4 {
		return dashboardAnswer{}, fmt.Errorf("saved answer %q has %d fields, want 4", value, len(fields))
	}
	seq, err := strconv.Atoi(fields[3])
	if err != nil {
		return dashboardAnswer{}, fmt.Errorf("saved answer %q: reply number: %w", value, err)
	}
	return dashboardAnswer{
		question: messagePosition{Generation: fields[0], Anchor: fields[1]},
		inbox:    fields[2],
		replySeq: seq,
	}, nil
}

// encode returns the saved form of the answer. Generations, entry IDs and
// handles contain no spaces.
func (a dashboardAnswer) encode() string {
	return fmt.Sprintf("%s %s %s %d", a.question.Generation, a.question.Anchor, a.inbox, a.replySeq)
}

// saveUnpublishedAnswers makes the saved answers that name inbox match what
// the next head write of inbox publishes: every retained message numbered
// after the head, up to stored, the message this send has just stored. The
// caller holds inbox's lease, has synced the swarm state, and moves the head
// to stored.Seq next. Running after the append matters: the append can trim
// an earlier unpublished reply, and it renews the stream's lifetime, so the
// entries read here are the ones that head write publishes.
//
// A send cut short after storing leaves its message unpublished, and the next
// send publishes it. When numbers before stored are unpublished, the retained
// entries are read once. A saved answer whose unpublished reply is no longer
// retained, because the stream expired or lost its generation or the reply was
// trimmed, is removed from whichever person's list holds it: that reply is
// never published, so it never answers. Each retained unpublished reply, in
// number order, is saved when its sender has no answer to that question yet,
// so a later reply takes over from a vanished one and a question keeps one
// answer. Answers numbered at or below the head were published and stay.
func (s *swarmHandle) saveUnpublishedAnswers(ctx context.Context, inbox string, stored messageEvent) error {
	published, _ := s.state.Get(headMapKey(inbox))
	head := parseSeq(published)
	unpublished := []messageEvent{stored}
	// lists holds each person's saved answers as Redis returned them after a
	// write in this pass, ahead of this server's copy of the swarm state.
	lists := map[string][]string{}
	if stored.Seq > head+1 {
		events, _, err := s.snapshotTarget(ctx, inbox)
		if err != nil {
			return err
		}
		var earlier []messageEvent
		retained := map[int]struct{}{}
		for _, entry := range events {
			message, ok := decodeStoredEntry(ctx, entry, inbox)
			if ok && message.Seq > head && message.Seq < stored.Seq {
				retained[message.Seq] = struct{}{}
				earlier = append(earlier, message)
			}
		}
		unpublished = append(earlier, stored)
		if lists, err = s.removeVanishedAnswers(ctx, inbox, head, retained); err != nil {
			return err
		}
	}
	for _, reply := range unpublished {
		if reply.Reply == nil {
			continue
		}
		key := answeredQuestionsKey(reply.Sender)
		values, ok := lists[key]
		if !ok {
			values, _ = s.state.GetValues(key)
		}
		if answersQuestion(values, reply.Reply.Position) {
			continue
		}
		answer := dashboardAnswer{question: reply.Reply.Position, inbox: inbox, replySeq: reply.Seq}
		values, err := s.state.AppendValues(ctx, key, answer.encode())
		if err != nil {
			return fmt.Errorf("save the answer of %s in %s: %w", reply.Sender, inbox, err)
		}
		lists[key] = values
	}
	return nil
}

// removeVanishedAnswers removes from every person's saved answers those that
// name an unpublished reply of inbox, numbered after head, whose number is not
// in retained. It returns each list it changed as Redis now holds it, since
// this server's copy of the swarm state learns of the removal only later.
func (s *swarmHandle) removeVanishedAnswers(
	ctx context.Context, inbox string, head int, retained map[int]struct{},
) (map[string][]string, error) {
	lists := map[string][]string{}
	for _, key := range s.state.Keys() {
		if !strings.HasPrefix(key, prefixAnsweredQuestions) {
			continue
		}
		values, _ := s.state.GetValues(key)
		var vanished []string
		for _, value := range values {
			// pruneDashboardAnswers records and removes a value it cannot read.
			answer, err := parseDashboardAnswer(value)
			if err != nil || answer.inbox != inbox || answer.replySeq <= head {
				continue
			}
			if _, ok := retained[answer.replySeq]; !ok {
				vanished = append(vanished, value)
			}
		}
		if len(vanished) == 0 {
			continue
		}
		remaining, _, err := s.state.RemoveValues(ctx, key, vanished...)
		if err != nil {
			return nil, fmt.Errorf("remove the answers of vanished replies in %s: %w", inbox, err)
		}
		lists[key] = remaining
	}
	return lists, nil
}

// answersQuestion reports whether values, one person's saved answers, already
// answer question.
func answersQuestion(values []string, question messagePosition) bool {
	for _, value := range values {
		if answer, err := parseDashboardAnswer(value); err == nil && answer.question == question {
			return true
		}
	}
	return false
}

// pruneDashboardAnswers removes person's saved answers whose question has left
// their own inbox, or belongs to an earlier generation of it: such an answer is
// never listed again, and a question that left an inbox never returns to it, so
// no lease is needed. The dashboard runs it before each answer, so the list
// holds one answer for each question that was still retained at the person's
// latest answer.
func (s *swarmHandle) pruneDashboardAnswers(ctx context.Context, person string) error {
	key := answeredQuestionsKey(person)
	values, _ := s.state.GetValues(key)
	if len(values) == 0 {
		return nil
	}
	events, generation, err := s.snapshotTarget(ctx, "@"+person)
	if err != nil {
		return err
	}
	retained := make(map[string]struct{}, len(events))
	for _, entry := range events {
		retained[entry.ID()] = struct{}{}
	}
	var stale []string
	for _, value := range values {
		answer, err := parseDashboardAnswer(value)
		if err != nil {
			trace.SpanFromContext(ctx).RecordError(err)
		} else if _, ok := retained[answer.question.Anchor]; ok && answer.question.Generation == generation {
			continue
		}
		stale = append(stale, value)
	}
	if len(stale) == 0 {
		return nil
	}
	if _, _, err := s.state.RemoveValues(ctx, key, stale...); err != nil {
		return fmt.Errorf("remove ended answers of %s: %w", person, err)
	}
	return nil
}
