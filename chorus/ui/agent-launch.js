// Open the local Herdr agent chooser from the currently selected Chorus channel.
(() => {
  "use strict";

  let current;
  let button;
  let dialog;
  let title;
  let body;
  let retry;

  // Mount on Add agent beside the Agents heading without replacing its state.
  function mount(control) {
    button = control;
    button.addEventListener("click", () => void choose(current, button));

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

  // Return people who cancel the team choice to the action that opened it,
  // Add agent or on a phone the More menu that offered it. When that control
  // is hidden or disabled, because the window crossed the narrow breakpoint,
  // the channel stopped offering Add agent, or Add agent waits for a chosen
  // tab to open, focus goes to the next one the person can use: Add agent,
  // More, then the channel's message box. More counts only on a phone, the
  // one width where it holds Add agent; wider, it lists only Close channel.
  // Focus moves after the page finishes the update that closed the choice,
  // without scrolling the page. A dismissed attempt still reports a failure
  // (fail) but no confirmation.
  function dismiss() {
    const selectingTeam = dialog.matches(":modal");
    dialog.close();
    current.attempt = null;
    if (!selectingTeam) return;
    const { invoker } = current;
    queueMicrotask(() => {
      const more = document.getElementById("more-button");
      const phone = window.matchMedia("(max-width: 767px)").matches;
      // Browsers name the visibility option either way; each ignores the other.
      const usable = control => control && !control.disabled && (control !== more || phone) &&
        control.checkVisibility({ visibilityProperty: true, checkVisibilityCSS: true });
      [invoker, button, more, document.getElementById("send-text")].find(usable)?.focus({ preventScroll: true });
    });
  }

  // live reports whether attempt still owns the dialog: its channel is still
  // the one being read, and the person has neither dismissed it nor started
  // another attempt.
  function live(target, attempt) {
    return target === current && target.attempt === attempt;
  }

  // fail shows an attempt's failure while its channel is still being read,
  // even after the person dismissed the attempt, so nobody waits in Herdr for
  // a chooser that is not coming. A dismissed attempt's notice leaves focus
  // where the person moved it.
  function fail(target, attempt, message, canRetry = false) {
    if (target !== current) return;
    const dismissed = target.attempt !== attempt;
    const focused = document.activeElement;
    show(target, message, [], canRetry);
    if (dismissed) focused?.focus({ preventScroll: true });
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
    if (dialog.open) dismiss();
    button.hidden = route === null;
    button.disabled = false;
    const label = channel ? `Add agent to ${channel}` : "Add agent";
    button.setAttribute("aria-label", label);
    button.title = label;
    current = { route, channel, reads: new AbortController() };
  }

  // readTeams uses the selected channel and explains how to recover from its lookup failures.
  async function readTeams(target, attempt) {
    const response = await fetch(`${target.route}/herdr-teams`, {
      headers: { Accept: "application/json" },
      signal: target.reads.signal,
    }).catch(() => null);
    if (!response) {
      fail(target, attempt, "Could not reach Chorus to check local Herdr teams.", true);
      return null;
    }
    if (response.status === 403) {
      fail(target, attempt, "Open the local Chorus dashboard at localhost, then choose Add agent again.");
      return null;
    }
    if (response.status === 404 || response.status === 409) {
      fail(target, attempt, "This channel changed or closed. Choose Add agent from an open channel.");
      return null;
    }
    const result = response.ok ? await response.json().catch(() => null) : null;
    if (!result) {
      fail(target, attempt, "Chorus could not check local Herdr teams.", true);
    }
    return result;
  }

  // Choose only from tabs the server verified for this channel. invoker is
  // the control that asked, for focus to return to; Retry keeps the first one.
  async function choose(target, invoker) {
    if (!target?.route || button.disabled) return;
    if (invoker) target.invoker = invoker;
    const attempt = {};
    target.attempt = attempt;
    button.disabled = true;
    retry.disabled = true;
    try {
      const result = await readTeams(target, attempt);
      if (!result || !live(target, attempt)) return;
      if (result.teams.length === 1) {
        await openChooser(target, attempt, result.teams[0].id, result.generation);
        return;
      }
      if (!result.teams.length) {
        fail(target, attempt, "Open a subscribed team in Herdr, then retry.", true);
        return;
      }
      const choices = [];
      for (const team of result.teams) {
        const item = document.createElement("button");
        item.type = "button";
        item.className = "agent-launch-button agent-launch-target";
        const name = document.createElement("span");
        name.className = "agent-launch-target-name";
        name.textContent = team.tab_name.trim() || "Untitled tab";
        // The new pane opens beside this teammate, even when the tab has no title.
        const detail = document.createElement("span");
        detail.className = "agent-launch-target-context";
        detail.textContent = [ `Next to @${team.member}`, team.space, team.folder ].filter(Boolean).join(" · ");
        item.append(name, detail);
        item.addEventListener("click", async () => {
          if (button.disabled || !live(target, attempt)) return;
          button.disabled = true;
          body.querySelectorAll("button").forEach(control => { control.disabled = true; });
          try {
            await openChooser(target, attempt, team.id, result.generation);
          } catch (error) {
            fail(target, attempt, error.message);
          } finally {
            if (target === current) button.disabled = false;
          }
        });
        choices.push(item);
      }
      show(target, "Choose the Herdr tab for this agent.", choices);
    } catch (error) {
      fail(target, attempt, error.message);
    } finally {
      if (target === current) {
        button.disabled = false;
        retry.disabled = false;
        if (live(target, attempt) && !retry.hidden) retry.focus();
      }
    }
  }

  // The chooser opens in Herdr. Only a separate native confirmation starts an
  // agent, so the request is never cancelled; once the person dismissed the
  // attempt, the chooser opening in Herdr is its only confirmation.
  async function openChooser(target, attempt, team, generation) {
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
    if (live(target, attempt)) show(target, "Continue in Herdr to start the agent. It will appear in Chorus after it joins the channel.");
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

  // open starts Add agent from another control, such as the phone's More menu.
  window.ChorusAgentLaunch = { render, open: invoker => void choose(current, invoker) };
})();
