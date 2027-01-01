// This file compares a local watch with the saved terminal and process.
package caller

import "context"

// ProcessMatch describes whether a watch's process belongs to the saved terminal.
type ProcessMatch int

const (
	// ProcessOutsideOwner reports that the watch process does not descend
	// from the registered terminal program, such as when Codex runs commands
	// inside its shared background server or a different session.
	ProcessOutsideOwner ProcessMatch = iota
	// ProcessDifferentTerminal reports that the watch process descends
	// from the registered terminal program through a separate controlling
	// terminal, such as a command started with tty:true.
	ProcessDifferentTerminal
	// ProcessMatched reports that the watch process stably descends from
	// the registered terminal program without crossing another controlling
	// terminal.
	ProcessMatched
)

// VerifyWatchTerminal checks whether a native watch belongs to the saved Herdr
// terminal. When a terminal header is absent, the saved terminal is supplied
// only while the local watch descends from the saved program. When a matching
// terminal header and a process claim are both present, ancestry is still
// verified so an inherited terminal address cannot hide a detached runner.
func VerifyWatchTerminal(
	ctx context.Context, terminal, owner string,
	matches func(process, owner string) ProcessMatch,
) (context.Context, ProcessMatch) {
	if terminal == "" {
		return ctx, ProcessMatched
	}
	address := Terminal(ctx)
	caller := WatchProcess(ctx)
	if address != "" {
		if address != terminal {
			return ctx, ProcessOutsideOwner
		}
		if caller != "" && owner != "" && matches != nil {
			if match := matches(caller, owner); match != ProcessMatched {
				return ctx, match
			}
		}
		return ctx, ProcessMatched
	}
	if caller == "" || owner == "" || matches == nil {
		return ctx, ProcessOutsideOwner
	}
	match := matches(caller, owner)
	if match != ProcessMatched {
		return ctx, match
	}
	return context.WithValue(ctx, terminalContextKey{}, terminal), ProcessMatched
}
