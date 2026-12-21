// This file saves the answers of exact dashboard replies that a release
// without saved answers published. Those replies are still in the askers'
// inboxes but have no saved answer, so their questions would come back once
// the replies are trimmed or the inboxes expire. It serves the one upgrade
// from releases that never saved answers.
//
// One pass, saveSwarmEarlierAnswers, converts a swarm before this process
// serves it, at two points. New runs it on every swarm that a binding or a
// retained channel closure names, so a reply that expires before anyone opens
// its swarm keeps its answer. Service.swarm runs it when this process first
// opens a swarm, which covers a swarm that nothing names until a later join
// or post reopens it, for the replies still retained then.
//
// The next release deletes this file, its calls in New and Service.swarm with
// their GoDoc paragraphs, the README's "Upgrading from v1.17.0 or Earlier",
// the upgrade tests in dashboard_answers_test.go and export_test.go, and
// TestHealthzAndPing's case for New on an unreachable Redis, since New then
// reads no Redis.
package chorus

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"goa.design/pulse/rmap"
)

type (
	// questionAnswers is what one person's saved answers hold for one question.
	questionAnswers struct {
		// published reports that one of them names a published reply.
		published bool
		// unpublished holds the distinct saved values whose reply is not
		// published yet.
		unpublished []string
	}

	// answerChanges is what one inbox's pass changes in one person's saved
	// answers: it removes the unpublished values, then adds one answer for each
	// question that had no published one.
	answerChanges struct {
		// remove holds the unpublished values that the added answers replace.
		remove []string
		// add holds the encoded answers, one per question.
		add []string
	}
)

// earlierAnswersLeaseWait bounds how long saveInboxEarlierAnswers waits for
// an inbox's send lease. A server that stopped while holding the lease loses
// it after publishLeaseTTL, and a running server holds it for one send, so a
// longer wait means another server keeps the lease: a server of the previous
// release still running, which the upgrade must stop first. Only the wait is
// bounded: reading a large inbox under the lease takes as long as it takes.
// Tests shorten it.
var earlierAnswersLeaseWait = 2 * publishLeaseTTL

// saveEarlierAnswers runs saveSwarmEarlierAnswers, before New returns, on
// every swarm whose history the dashboard can show without a new join: the
// swarms named in the binding hash, whether or not anyone uses them now, and
// those with a retained channel closure. Each swarm is opened for its pass
// and closed after it, so a swarm nobody uses stays closed. A swarm that fails
// does not stop the others, and the error names each one that failed.
// Running it again saves nothing new, so a start that failed is completed by
// the next one.
func (s *Service) saveEarlierAnswers(ctx context.Context) (err error) {
	ctx, span := s.tracer.Start(ctx, "chorus.save_earlier_answers")
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	names, err := s.rdb.HVals(ctx, agentSwarmHashKey).Result()
	if err != nil {
		return fmt.Errorf("list swarm bindings: %w", err)
	}
	closed, err := s.retainedCloseSwarms(ctx, "")
	if err != nil {
		return err
	}
	names = append(names, closed...)
	slices.Sort(names)
	names = slices.Compact(names)
	span.SetAttributes(attribute.Int("chorus.swarms", len(names)))
	var failed []error
	for _, name := range names {
		sw, err := openSwarm(
			ctx, s.rdb, name, s.swarmTTL, s.streamMaxLen, s.onlineWindow, s.clock, s.releaseTerminal,
			s.verifyBoundProcess, s.ownerIdentity,
		)
		if err != nil {
			failed = append(failed, fmt.Errorf("open swarm %q: %w", name, err))
			continue
		}
		err = s.saveSwarmEarlierAnswers(ctx, sw)
		sw.close()
		if err != nil {
			failed = append(failed, fmt.Errorf("swarm %q: %w", name, err))
		}
	}
	return errors.Join(failed...)
}

// saveSwarmEarlierAnswers converts the swarm sw, which no request uses yet:
// it runs saveInboxEarlierAnswers on each inbox that has published a message,
// in name order, and joins their errors. The answers it saves reach sw's copy
// of the swarm state only when their update messages arrive. New and
// Service.swarm call it.
func (s *Service) saveSwarmEarlierAnswers(ctx context.Context, sw *swarmHandle) (err error) {
	ctx, span := s.tracer.Start(ctx, "chorus.save_swarm_earlier_answers",
		trace.WithAttributes(attribute.String("chorus.swarm", sw.name)))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	var targets []string
	for _, key := range sw.state.Keys() {
		if target, ok := strings.CutPrefix(key, prefixHead); ok && strings.HasPrefix(target, "@") {
			targets = append(targets, target)
		}
	}
	slices.Sort(targets)
	questions := map[string]map[messagePosition]struct{}{}
	var saved int
	var failed []error
	for _, target := range targets {
		n, err := sw.saveInboxEarlierAnswers(ctx, target, questions)
		saved += n
		if err != nil {
			failed = append(failed, err)
		}
	}
	span.SetAttributes(
		attribute.Int("chorus.inboxes", len(targets)),
		attribute.Int("chorus.answers_saved", saved),
	)
	return errors.Join(failed...)
}

// saveInboxEarlierAnswers saves, under inbox's send lease, an answer for each
// question that a published exact reply retained in inbox answers, when the
// question is still retained in the replier's own inbox and has no published
// answer. Replies are read in number order, so the earliest retained
// published reply is the one saved, and later replies to the same question
// add nothing. A saved answer whose reply is not published yet, left by a
// send cut short, gives way to it: a published reply already answers.
//
// It reads the inbox's head and its repliers' saved answers straight from
// Redis, and only when the inbox holds an exact reply. Each replier's changes
// are written together, removals first. When a write fails, the caller serves
// nothing from the swarm, so no request sees the gap, and the next pass saves
// the answers again. questions caches each replier's retained questions for
// the swarm's pass. It returns the number of answers saved.
func (s *swarmHandle) saveInboxEarlierAnswers(
	ctx context.Context, inbox string, questions map[string]map[messagePosition]struct{},
) (saved int, err error) {
	// The lease's own context derives from the one it is acquired with, so
	// the wait is ended by a timer that stops once the lease is held.
	waitCtx, endWait := context.WithCancel(ctx)
	defer endWait()
	expired := time.AfterFunc(earlierAnswersLeaseWait, endWait)
	ctx, release, err := s.acquireTargetLease(waitCtx, inbox)
	if !expired.Stop() {
		if err == nil {
			release()
		}
		return 0, fmt.Errorf("%s: another server kept its send lease for %s; stop servers of the previous release",
			inbox, earlierAnswersLeaseWait)
	}
	if err != nil {
		return 0, fmt.Errorf("%s: %w", inbox, err)
	}
	defer release()
	events, _, err := s.snapshotTarget(ctx, inbox)
	if err != nil {
		return 0, err
	}
	var replies []messageEvent
	fields := []string{headMapKey(inbox)}
	for _, entry := range events {
		reply, ok := decodeStoredEntry(ctx, entry, inbox)
		if !ok || reply.Reply == nil {
			continue
		}
		replies = append(replies, reply)
		if key := answeredQuestionsKey(reply.Sender); !slices.Contains(fields, key) {
			fields = append(fields, key)
		}
	}
	if len(replies) == 0 {
		return 0, nil
	}
	// Under the lease only this pass publishes in inbox, and every reply to
	// the questions it answers is in inbox, so these values hold while it
	// runs.
	state, err := rmap.ReadFields(ctx, swarmStateMapName(s.name), s.rdb, fields...)
	if err != nil {
		return 0, fmt.Errorf("read the head and saved answers of %s: %w", inbox, err)
	}
	head := parseSeq(state[headMapKey(inbox)])
	answers := map[string]map[messagePosition]questionAnswers{}
	changes := map[string]*answerChanges{}
	for _, reply := range replies {
		if reply.Seq > head {
			continue
		}
		index, ok := answers[reply.Sender]
		if !ok {
			index = indexAnswers(ctx, state[answeredQuestionsKey(reply.Sender)], inbox, head)
			answers[reply.Sender] = index
		}
		question := reply.Reply.Position
		if index[question].published {
			continue
		}
		retained, err := s.retainedQuestions(ctx, questions, reply.Sender)
		if err != nil {
			return 0, err
		}
		if _, ok := retained[question]; !ok {
			continue
		}
		change, ok := changes[reply.Sender]
		if !ok {
			change = &answerChanges{}
			changes[reply.Sender] = change
		}
		change.remove = append(change.remove, index[question].unpublished...)
		answer := dashboardAnswer{question: question, inbox: inbox, replySeq: reply.Seq}
		change.add = append(change.add, answer.encode())
		index[question] = questionAnswers{published: true}
	}
	for _, person := range slices.Sorted(maps.Keys(changes)) {
		change, key := changes[person], answeredQuestionsKey(person)
		if len(change.remove) > 0 {
			if _, _, err := s.state.RemoveValues(ctx, key, change.remove...); err != nil {
				return saved, fmt.Errorf("remove unpublished answers of %s in %s: %w", person, inbox, err)
			}
		}
		if _, err := s.state.AppendValues(ctx, key, change.add...); err != nil {
			return saved, fmt.Errorf("save the answers of %s in %s: %w", person, inbox, err)
		}
		saved += len(change.add)
	}
	return saved, nil
}

// indexAnswers indexes by question the answers that raw, a person's saved
// answers as Redis holds them, keeps for replies in inbox, whose head is
// head. Every reply to a question goes to its asker's inbox, so an answer
// naming another inbox is for a question no reply in inbox answers. A value
// that cannot be read is left for pruneDashboardAnswers.
func indexAnswers(ctx context.Context, raw, inbox string, head int) map[messagePosition]questionAnswers {
	answers := savedAnswers(ctx, raw)
	index := make(map[messagePosition]questionAnswers, len(answers))
	for _, answer := range answers {
		if answer.inbox != inbox {
			continue
		}
		found := index[answer.question]
		if answer.replySeq <= head {
			found.published = true
		} else if value := answer.encode(); !slices.Contains(found.unpublished, value) {
			found.unpublished = append(found.unpublished, value)
		}
		index[answer.question] = found
	}
	return index
}

// retainedQuestions returns the positions of the messages person's own inbox
// retains in its current generation, reading the inbox once per swarm pass
// into questions. An answer to any other question is never listed, so none is
// saved for it.
func (s *swarmHandle) retainedQuestions(
	ctx context.Context, questions map[string]map[messagePosition]struct{}, person string,
) (map[messagePosition]struct{}, error) {
	if retained, ok := questions[person]; ok {
		return retained, nil
	}
	events, generation, err := s.snapshotTarget(ctx, "@"+person)
	if err != nil {
		return nil, err
	}
	retained := make(map[messagePosition]struct{}, len(events))
	for _, entry := range events {
		retained[messagePosition{Generation: generation, Anchor: entry.ID()}] = struct{}{}
	}
	questions[person] = retained
	return retained, nil
}
