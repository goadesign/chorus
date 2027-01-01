// This file gives recovery steps when a conversation cannot use a registration.
package caller

import (
	"errors"
	"fmt"
)

// ErrInvalidState marks a request whose caller cannot act on the registration.
var ErrInvalidState = errors.New("invalid caller state")

// errOriginChanged identifies a request that does not belong to the registered thread.
var errOriginChanged = errors.New("this Chorus registration belongs to a different thread or terminal")

// Refused leaves the current registration unchanged and names a safe
// recovery without exposing either thread ID.
func Refused(handle string) error {
	return fmt.Errorf("%w: %w for %q; resume the owning Codex conversation or join with a different Chorus handle in a separate terminal",
		ErrInvalidState, errOriginChanged, handle)
}

// LaunchRequired explains that a dashboard registration belongs to the
// original program as well as the conversation that joined there.
func LaunchRequired(handle string) error {
	return fmt.Errorf("%w: %w for %q. Return to the original conversation in the same running program or ask the user to start a new agent with Add agent",
		ErrInvalidState, errOriginChanged, handle)
}

// RejoinAfterStop explains when a caller can recover an independent registration
// without assuming that the registered program is still running.
func RejoinAfterStop(handle string) error {
	return fmt.Errorf("%w: %w. If the original program stopped, call Chorus join with agent %q to keep its inbox. "+
		"If it is running, return to the original conversation or join under another name in a separate terminal.",
		ErrInvalidState, errOriginChanged, handle)
}

// TerminalAlreadyJoined explains how to resume the earlier conversation or
// start a separate agent without changing the live terminal's registration.
func TerminalAlreadyJoined(handle string) error {
	return fmt.Errorf("%w: this terminal already runs @%s. Resume the owning Codex conversation or use Add agent to open a new terminal",
		ErrInvalidState, handle)
}

// JoinRequired tells a conversation how to take over a plain
// registration before it tries to read, send or leave again.
func JoinRequired(handle string) error {
	return fmt.Errorf("%w: %w; call Chorus join from this Codex conversation with agent %q before retrying",
		ErrInvalidState, errOriginChanged, handle)
}

// DifferentTerminal tells the owning conversation to rerun the watch
// without allocating a separate controlling terminal.
func DifferentTerminal(handle string) error {
	return fmt.Errorf("%w: %w for %q; if this command used a separate terminal, "+
		"rerun the same command in this Codex conversation with tty omitted or set to false",
		ErrInvalidState, errOriginChanged, handle)
}

// OutsideTerminal explains that the watch ran outside the registered
// Herdr terminal process (for example, inside Codex's shared background server)
// and gives the exact --no-daemon resume recovery alongside the plain-watch fallback.
func OutsideTerminal(handle, threadID string) error {
	return fmt.Errorf("%w: %w for %q; this command ran outside the registered Herdr terminal "+
		"(for example, in Codex's shared background server). "+
		"Restart this conversation with `codex --no-daemon resume %s` and call Chorus join again, "+
		"or keep this turn active on one plain watch",
		ErrInvalidState, errOriginChanged, handle, threadID)
}

// UnverifiedOwner tells the agent how to recover when its registered
// terminal did not supply a verifiable process.
func UnverifiedOwner(handle string) error {
	return fmt.Errorf("%w: Chorus could not verify the registered process for %q. "+
		"Join again from the same Codex conversation on the original Herdr terminal, "+
		"then call read and rearm one native watch. "+
		"If verification is still unavailable, keep this turn active on one plain watch",
		ErrInvalidState, handle)
}
