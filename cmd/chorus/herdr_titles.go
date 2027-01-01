// This file presents agent names in the local Herdr desktop.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
)

// herdrTitles uses the desktop's layout and explicit pane command. It does
// not assume that the pane currently in focus belongs to the agent.
type herdrTitles struct{ command string }

// localHerdrTitles needs only the desktop CLI, independent of the installed
// dashboard launcher. A daemon without the desktop has no title writer.
func localHerdrTitles() *herdrTitles {
	command, err := exec.LookPath("herdr-app")
	if err != nil {
		return nil
	}
	return &herdrTitles{command: command}
}

// PaneForTerminal returns the one local pane displaying the core terminal.
// Missing panes and terminals displayed in more than one pane are ambiguous.
func (h *herdrTitles) PaneForTerminal(ctx context.Context, terminal string) (string, error) {
	raw, err := exec.CommandContext(ctx, h.command, "ls").Output()
	if err != nil {
		return "", fmt.Errorf("read the Herdr pane layout: %w", err)
	}
	var layout herdrLayout
	if err := json.Unmarshal(raw, &layout); err != nil {
		return "", fmt.Errorf("decode the Herdr pane layout: %w", err)
	}
	var found string
	for _, space := range layout.Spaces {
		if space.Machine != nil {
			continue
		}
		for _, tab := range space.Tabs {
			for _, pane := range tab.Terminals {
				if pane.Address != terminal || pane.Pane == "" {
					continue
				}
				if found != "" {
					return "", nil
				}
				found = pane.Pane
			}
		}
	}
	return found, nil
}

// SetPaneTitle names only the selected pane. The desktop may reject a pane
// that closed since Chorus read its layout.
func (h *herdrTitles) SetPaneTitle(ctx context.Context, pane, title string) error {
	args, err := json.Marshal(struct {
		Pane string `json:"pane"`
		Name string `json:"name"`
	}{Pane: pane, Name: title})
	if err != nil {
		return err
	}
	if err := exec.CommandContext(ctx, h.command, "do", "pane.rename", string(args)).Run(); err != nil {
		return fmt.Errorf("set the Herdr pane title: %w", err)
	}
	return nil
}
