// Open the local Herdr agent chooser from the currently selected Chorus channel.
(() => {
  "use strict";

  let current;
  let button;
  let dialog;
  let title;
  let body;
  let retry;

  // Mount on the plus beside the Agents heading without replacing its state.
  function mount(control) {
    button = control;
    button.addEventListener("click", () => void choose(current));

    dialog = document.createElement("dialog");
    dialog.className = "agent-launch-dialog";
    dialog.setAttribute("aria-labelledby", "agent-launch-title");
    // Let the modal handle Escape before the page can dismiss a drawer beneath it.
    dialog.addEventListener("keydown", event => {
      if (dialog.matches(":modal")) event.stopPropagation();
    });
    dialog.addEventListener("cancel", event => {
      event.preventDefault();
      dismiss();
    });
    title = document.createElement("h2");
    title.id = "agent-launch-title";
    body = document.createElement("div");
    body.className = "agent-launch-content";
    const actions = document.createElement("div");
    actions.className = "agent-launch-actions";
    retry = document.createElement("button");
    retry.type = "button";
    retry.className = "agent-launch-button agent-launch-retry";
    retry.textContent = "Retry";
    retry.hidden = true;
    retry.addEventListener("click", () => void choose(current));
    const close = document.createElement("button");
    close.type = "button";
    close.className = "agent-launch-button";
    close.textContent = "Close";
    close.addEventListener("click", dismiss);
    actions.append(retry, close);
    dialog.append(title, body, actions);
    document.body.append(dialog);
  }

  // Return people who cancel the team choice to the action that opened it.
  function dismiss() {
    const selectingTeam = dialog.matches(":modal");
    dialog.close();
    if (selectingTeam) button.focus();
  }

  // render keeps pending choices from one channel out of another.
  function render(swarm, channel) {
    if (!button) {
      const control = document.getElementById("add-channel-agent");
      if (!control) return;
      mount(control);
    }
    const route = channel && swarm
      ? `/swarms/${encodeURIComponent(swarm)}/channels/${encodeURIComponent(channel.slice(1))}`
      : null;
    if (current?.route === route) return;
    current?.reads.abort();
    if (dialog.open) dialog.close();
    button.hidden = route === null;
    button.disabled = false;
    const label = channel ? `Add agent to ${channel}` : "Add agent";
    button.setAttribute("aria-label", label);
    button.title = label;
    current = { route, channel, reads: new AbortController() };
  }

  // readTeams consults the local desktop, using the route captured by render.
  async function readTeams(target) {
    const response = await fetch(`${target.route}/herdr-teams`, {
      headers: { Accept: "application/json" },
      signal: target.reads.signal,
    });
    if (!response.ok) throw new Error(`Herdr teams: HTTP ${response.status}`);
    return response.json();
  }

  // Choose only from tabs the server verified for this channel.
  async function choose(target) {
    if (!target?.route || button.disabled) return;
    button.disabled = true;
    retry.disabled = true;
    try {
      const result = await readTeams(target).catch(() => {
        if (target === current) show(target, "Could not check local Herdr teams. Open Herdr, then retry.", [], true);
        return null;
      });
      if (!result || target !== current) return;
      if (result.teams.length === 1) {
        await openChooser(target, result.teams[0].id, result.generation);
        return;
      }
      if (!result.teams.length) {
        show(target, "Open a subscribed team in Herdr, then retry.", [], true);
        return;
      }
      // Different tabs can share a title, space and checkout. In that case
      // show the subscribed teammate whose terminal identifies each choice.
      const labelCounts = new Map();
      const teams = result.teams.map(team => {
        const title = team.tab_name.trim();
        const context = team.space ? `${team.space} · ${team.folder}` : team.folder;
        const label = JSON.stringify([title, context]);
        labelCounts.set(label, (labelCounts.get(label) ?? 0) + 1);
        return { team, title, context, label };
      });
      const choices = [];
      for (const { team, title, context, label } of teams) {
        const item = document.createElement("button");
        item.type = "button";
        item.className = "agent-launch-button agent-launch-target";
        const name = document.createElement("span");
        name.className = "agent-launch-target-name";
        name.textContent = title || `Tab with @${team.member}`;
        if (title && labelCounts.get(label) > 1) name.textContent = `${title} · @${team.member}`;
        const detail = document.createElement("span");
        detail.className = "agent-launch-target-context";
        detail.textContent = context;
        item.append(name, detail);
        item.addEventListener("click", async () => {
          if (button.disabled || target !== current) return;
          button.disabled = true;
          body.querySelectorAll("button").forEach(control => { control.disabled = true; });
          try {
            await openChooser(target, team.id, result.generation);
          } catch (error) {
            if (target === current) show(target, error.message);
          } finally {
            if (target === current) button.disabled = false;
          }
        });
        choices.push(item);
      }
      show(target, "Choose the Herdr tab for this agent.", choices);
    } catch (error) {
      if (target === current) show(target, error.message);
    } finally {
      if (target === current) {
        button.disabled = false;
        retry.disabled = false;
        if (!retry.hidden) retry.focus();
      }
    }
  }

  // The chooser opens in Herdr. Only a separate native confirmation starts an agent.
  async function openChooser(target, team, generation) {
    const response = await fetch(`${target.route}/agent-chooser`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ team, generation }),
    });
    if (response.status === 404 || response.status === 409) {
      throw new Error("The selected channel or Herdr team changed. Close this message and choose Add agent again.");
    }
    if (!response.ok) {
      throw new Error("Chorus could not confirm that the chooser opened. Check Herdr before trying again.");
    }
    if (target === current) show(target, "Continue in Herdr to start the agent. It will appear in Chorus after it joins the channel.");
  }

  // Dismissing this dialog has no effect on chat or the native chooser.
  function show(target, message, choices = [], canRetry = false) {
    title.textContent = `Add agent to ${target.channel}`;
    const text = document.createElement("p");
    text.textContent = message;
    const selectingTeam = choices.length > 0;
    if (!selectingTeam) text.setAttribute("role", "status");
    if (dialog.open) dialog.close();
    dialog.classList.toggle("agent-launch-notice", !selectingTeam);
    retry.hidden = !canRetry;
    body.replaceChildren(text, ...choices);
    if (selectingTeam) dialog.showModal();
    else dialog.show();
  }

  window.ChorusAgentLaunch = { render };
})();
