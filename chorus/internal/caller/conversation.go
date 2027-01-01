// This file checks conversation identity and reports its recovery steps.
package caller

import (
	"context"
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
	return fmt.Errorf("%w: %w for %q; resume the owning Codex conversation or join with a different Chorus handle",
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
	return fmt.Errorf("%w: %w for %q; call Chorus join from this Codex conversation before retrying",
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

// CheckThread accepts an ordinary caller without metadata. A local thread
// must match the saved thread. Opting into native wake requires the same
// thread on every call.
func CheckThread(ctx context.Context, handle, registeredThread string, nativeWake bool) error {
	thread := Thread(ctx)
	if nativeWake {
		if thread == "" || thread != registeredThread {
			return Refused(handle)
		}
	} else if thread != "" && thread != registeredThread {
		return JoinRequired(handle)
	}
	return nil
}
