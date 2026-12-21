// Package watchhint tells Chorus callers how to listen for unread messages.
package watchhint

const (
	// KeepWatching tells a reader to keep its watch without guessing its options.
	KeepWatching = "Keep one watch running. Restart it if needed. " + watchDuty

	// watchDuty describes what to do while a watch is running and after a signal.
	watchDuty = "While on team duty, work on ready tasks. When idle, wait on the same watch in bounded intervals. If it is still running, wait again. On a signal, call `read` without `from` to include direct messages, then restart one watch."
)

// Instruction tells the agent how to run its plain watch and respond to a
// signal. The command includes any options to retain.
func Instruction(command string) string {
	return "Keep one watch running. Run `" + command +
		"` as a background command if you need to start or restart the watch. " + watchDuty
}

// CodexIdle gives an opted-in local Codex thread its end-of-turn command.
// Automatic wake remains the person's choice, and plain watch can still signal
// within the running turn.
func CodexIdle(agent string) string {
	return "Keep one watch running. For the opted-in Codex idle handoff, use `chorus watch -codex " + agent +
		"` as a background command without a terminal: omit tty or set tty:false. For ordinary listening, use `chorus watch " + agent + "`. " + watchDuty
}
