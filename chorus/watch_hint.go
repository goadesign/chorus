// This file renders listening instructions for the calling agent.
package chorus

import (
	"context"
	"strings"

	"github.com/goadesign/chorus/chorus/internal/caller"
	genchorus "github.com/goadesign/chorus/gen/chorus"
	"github.com/goadesign/chorus/internal/watchhint"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// withWatchHint appends the supplied reminder when the caller has a watch.
// If the lease is absent it gives the start command, including the idle
// command for an opted-in local thread. A failed lease check leaves the
// result intact and adds a warning before any reminder.
func (s *swarmHandle) withWatchHint(
	ctx context.Context, agent, output, reminder string,
) *genchorus.TextResult {
	leases, err := s.watchLeases(ctx, []string{agent})
	if err != nil {
		warning := watchStatusUnavailable(ctx, err)
		if !strings.Contains(output, warning) {
			output += "\n" + warning
		}
		if reminder != "" {
			reminder = "Check for an existing watch. " + reminder
		}
	} else if leases[agent] == 0 {
		name := agent
		if names, err := namesOf(ctx, s.rdb, agent); err == nil {
			name = names.Current
		} else {
			span := trace.SpanFromContext(ctx)
			span.RecordError(err)
			span.SetStatus(codes.Error, "read the current name for the watch command")
			output += "\n! Current agent name unavailable. The joined name still works for watch."
		}
		if thread := caller.Thread(ctx); thread != "" {
			raw, _ := s.state.Get(agentMapKey(agent))
			record, valid := parseAgentRecord(raw)
			if valid && !record.ended() && record.Origin != nil &&
				record.Origin.NativeWake && record.Origin.ThreadID == thread {
				return textResult(output + "\n! watch: " + watchhint.Idle(name))
			}
		}
		reminder = watchhint.Instruction("chorus watch " + name)
	}
	if reminder != "" {
		output += "\n! watch: " + reminder
	}
	return textResult(output)
}

// watchStatusUnavailable reports an observation failure without discarding a
// successful publication or the messages whose read positions just advanced.
func watchStatusUnavailable(ctx context.Context, err error) string {
	span := trace.SpanFromContext(ctx)
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
	return "! watch status unavailable"
}
