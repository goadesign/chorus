// Start an agent in a verified Herdr tab and follow it in the selected channel.
(() => {
  "use strict";

  let current;
  let form;
  let add;
  let dialog;
  let heading;
  let content;
  let actions;
  let closeButton;
  let notice;
  let noticeText;
  let checkButton;
  let showButton;
  let anotherButton;

  function element(tag, className, words) {
    const node = document.createElement(tag);
    node.className = className;
    if (words) node.textContent = words;
    return node;
  }

  function button(words, onClick, style = "") {
    const node = element("button", ("agent-launch-button " + style).trim(), words);
    node.type = "button";
    node.addEventListener("click", onClick);
    return node;
  }

  function mount(control) {
    add = control;
    add.addEventListener("click", () => open(add));
    dialog = element("dialog", "agent-launch-dialog");
    dialog.setAttribute("aria-labelledby", "agent-launch-title");
    dialog.addEventListener("keydown", event => event.stopPropagation());
    dialog.addEventListener("cancel", event => {
      event.preventDefault();
      closeForm(true);
    });
    heading = element("h2", "", "");
    heading.id = "agent-launch-title";
    content = element("div", "agent-launch-content");
    actions = element("div", "agent-launch-actions");
    closeButton = button("Cancel", () => closeForm(true));
    dialog.append(heading, content, actions);

    notice = element("aside", "agent-launch-notice");
    notice.setAttribute("aria-label", "Agent launch");
    noticeText = element("p", "agent-launch-status");
    noticeText.setAttribute("role", "status");
    checkButton = button("Check status", () => reconcile(current), "agent-launch-check");
    showButton = button("Open in Herdr", () => showInHerdr(current), "agent-launch-show agent-launch-primary");
    anotherButton = button("Add another agent", addAnother, "agent-launch-another");
    const dismiss = button("Dismiss", () => {
      current.dismissed = true;
      renderNotice();
      returnFocus(add);
    });
    const noticeActions = element("div", "agent-launch-actions");
    noticeActions.append(showButton, checkButton);
    const alternatives = element("div", "agent-launch-actions agent-launch-alternatives");
    alternatives.append(anotherButton, dismiss);
    notice.append(noticeText, noticeActions, alternatives);
    notice.hidden = true;
    document.body.append(dialog);
    document.getElementById("stage-header").append(notice);
  }

  // Focus follows the visible control that still offers Add agent.
  function returnFocus(invoker) {
    queueMicrotask(() => {
      const more = document.getElementById("more-button");
      const phone = window.matchMedia("(max-width: 767px)").matches;
      const usable = control => control && !control.disabled && (control !== more || phone) &&
        control.checkVisibility({ visibilityProperty: true, checkVisibilityCSS: true });
      [invoker, add, more, document.getElementById("send-text")].find(usable)?.focus({ preventScroll: true });
    });
  }

  function closeForm(refocus) {
    if (!form) return;
    const { invoker, target } = form;
    form = null;
    dialog.close();
    if (refocus) returnFocus(invoker);
    if (target === current) renderNotice();
  }

  function storageKey(target) {
    return "chorus:agent-start:" + target.route;
  }

  function readPending(target) {
    try {
      const saved = JSON.parse(sessionStorage.getItem(storageKey(target)));
      if (saved?.attempt && saved.generation && saved.team && saved.place) {
        return { ...saved, phase: "uncertain" };
      }
    } catch {
      // Start reports a storage error before sending if the tab cannot remember it.
    }
    return null;
  }

  function clearPending(target, record) {
    if (readPending(target)?.attempt === record.attempt) sessionStorage.removeItem(storageKey(target));
    if (target.pending?.attempt === record.attempt) target.pending = null;
    if (current?.route === target.route && current.pending?.attempt === record.attempt) current.pending = null;
  }

  function render(swarm, channel, generation, agents) {
    if (!add) {
      const control = document.getElementById("add-channel-agent");
      if (!control) return;
      mount(control);
    }
    const route = channel && swarm
      ? "/swarms/" + encodeURIComponent(swarm) + "/channels/" + encodeURIComponent(channel.slice(1))
      : null;
    const changed = current?.route !== route || (generation && current.generation && generation !== current.generation);
    if (changed) {
      closeForm(true);
      add.hidden = route === null;
      const label = channel ? "Add agent to " + channel : "Add agent";
      add.setAttribute("aria-label", label);
      add.title = label;
      current = { route, channel, generation, pending: null, present: new Set() };
      if (route) current.pending = readPending(current);
    } else if (generation) {
      current.generation = generation;
    }
    current.present = new Set(agents.filter(agent => agent.channels.includes(channel)).map(agent => agent.handle));
    const record = current.pending;
    if (record && generation && generation !== record.generation) {
      clearPending(current, record);
      current.message = "The channel changed. Check the " + record.place + " in Herdr for the previous start.";
    } else if (changed && record && !settleJoin(current)) {
      void reconcile(current);
    } else {
      followJoin(current);
    }
    renderNotice();
  }

  // settleJoin stops following a start once its named agent is in the channel.
  function settleJoin(target) {
    const record = target.pending;
    if (!record?.handle || !target.present.has(record.handle)) return false;
    clearPending(target, record);
    target.message = "@" + record.handle + " joined " + target.channel + ".";
    if (form?.target === target) closeForm(true);
    return true;
  }

  // followJoin watches the channel for the started agent. Chorus names it
  // only once Start is accepted, so after a lost reply the page cannot tell
  // which arrival it is: each agent that was not here at the last check asks
  // for the start's status once.
  function followJoin(target) {
    const record = target.pending;
    if (!record || settleJoin(target) || record.handle || record.phase === "sending") return;
    if ([...target.present].some(handle => !record.seen?.has(handle))) void reconcile(target);
  }

  function renderNotice() {
    const record = current?.pending;
    const phase = record?.phase;
    const focused = document.activeElement;
    let message = current?.message;
    if (phase === "sending") message = "Starting an agent in the " + record.place + ".";
    else if (phase === "running") {
      message = "Opened in the " + record.place + ". @" + record.handle + " hasn’t joined " + current.channel + " yet.";
      if (record.mayAskApproval) message += " Check its terminal for setup prompts.";
    } else if (phase === "uncertain") {
      message = "Could not confirm the start. Check the " + record.place + " in Herdr: the agent may still open there.";
    }
    if (record?.notice) message = record.notice;
    notice.hidden = Boolean(form || !message || current.dismissed);
    if (noticeText.textContent !== (message ?? "")) noticeText.textContent = message ?? "";
    checkButton.hidden = phase !== "uncertain" && phase !== "running";
    checkButton.setAttribute("aria-disabled", String(Boolean(record?.checking || record?.showing)));
    showButton.hidden = phase !== "running";
    showButton.setAttribute("aria-disabled", String(Boolean(record?.showing || record?.checking)));
    anotherButton.hidden = checkButton.hidden;
    anotherButton.setAttribute("aria-disabled", checkButton.getAttribute("aria-disabled"));
    if ([checkButton, showButton, anotherButton].some(control => control.hidden && focused === control)) {
      if (!notice.hidden && !checkButton.hidden) checkButton.focus({ preventScroll: true });
      else returnFocus(add);
    }
  }

  function open(invoker) {
    if (!current?.route || form) return;
    current.dismissed = false;
    if (current.pending) {
      renderNotice();
      const action = showButton.hidden ? checkButton : showButton;
      if (!action.hidden) action.focus({ preventScroll: true });
      return;
    }
    current.message = undefined;
    const draft = { target: current, invoker, skipPrompts: true };
    form = draft;
    heading.textContent = "Add agent to " + current.channel;
    const lookup = listTeams(draft);
    dialog.showModal();
    closeButton.focus({ preventScroll: true });
    renderNotice();
    return lookup;
  }

  // addAnother lets the person, after checking Herdr, stop following a start
  // that is uncertain or running and choose a new agent. The first start may
  // still open or join: this tab only forgets it, and the new attempt starts
  // nothing until the person confirms a choice. A start still being sent has
  // no reply yet, so it is never set aside.
  function addAnother() {
    const record = current?.pending;
    if (!record || record.phase === "sending" || record.checking || record.showing) return;
    clearPending(current, record);
    open(add);
  }

  function show(nodes, ...controls) {
    content.replaceChildren(...nodes);
    closeButton.textContent = "Cancel";
    actions.replaceChildren(closeButton, ...controls);
  }

  function status(words) {
    const text = element("p", "agent-launch-status", words);
    text.setAttribute("role", "status");
    return text;
  }

  function error(words, retry) {
    const check = retry && button("Check again", retry, "agent-launch-retry");
    show([status(words)], ...(check ? [check] : []));
    (check || closeButton).focus({ preventScroll: true });
  }

  async function request(path, payload) {
    try {
      const response = await fetch(path, payload === undefined ? {
        headers: { Accept: "application/json" },
      } : {
        method: "POST",
        headers: { Accept: "application/json", "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      const body = response.status === 204 ? null : await response.json().catch(() => null);
      return { ok: response.ok, status: response.status, body };
    } catch {
      return { ok: false, status: 0, body: null };
    }
  }

  async function listTeams(draft) {
    show([status("Finding Herdr tabs…")]);
    const response = await request(draft.target.route + "/herdr-teams");
    if (form !== draft) return;
    if (response.status === 403) {
      error("Open the local Chorus dashboard at localhost, then choose Add agent again.");
      return;
    }
    if (response.status === 404 || response.status === 409) {
      error("This channel changed or closed. Choose Add agent from an open channel.");
      return;
    }
    if (!response.ok || !response.body) {
      error(response.status === 0 ? "Could not reach Chorus to check local Herdr teams." :
        "Chorus could not check local Herdr teams.", () => listTeams(draft));
      return;
    }
    if (draft.target.generation && response.body.generation !== draft.target.generation) {
      error("This channel changed. Reopen Add agent after Chorus updates the channel.");
      return;
    }
    draft.generation = response.body.generation;
    draft.teams = response.body.teams;
    if (draft.teams.length === 0) error("Open a subscribed team in Herdr, then check again.", () => listTeams(draft));
    else if (draft.teams.length === 1) await discover(draft, draft.teams[0]);
    else chooseTeam(draft);
  }

  function tabName(team) {
    return team.tab_name.trim() || "Untitled tab";
  }

  function needsSpace(team, teams) {
    return teams.some(other => other !== team && tabName(other) === tabName(team) &&
      other.folder === team.folder && other.member === team.member);
  }

  function tabDetails(team, teams) {
    return ["Next to @" + team.member, needsSpace(team, teams) ? team.space : "", team.folder].filter(Boolean).join(" · ");
  }

  function tabPlace(team, teams) {
    return tabName(team) + " tab" + (needsSpace(team, teams) && team.space ? " (" + team.space + " space)" : "");
  }

  function chooseTeam(draft) {
    const choices = draft.teams.map(team => {
      const option = button("", () => discover(draft, team), "agent-launch-target");
      option.append(element("span", "agent-launch-target-name", tabName(team)),
        element("span", "agent-launch-target-context", tabDetails(team, draft.teams)));
      return option;
    });
    show([element("p", "", "Choose the Herdr tab for this agent."), ...choices]);
    choices[0].focus({ preventScroll: true });
  }

  async function discover(draft, team) {
    const place = tabPlace(team, draft.teams);
    const destination = element("div", "agent-launch-destination");
    destination.append(element("strong", "", tabName(team)), element("span", "", tabDetails(team, draft.teams)));
    show([destination, status("Checking available clients…")]);
    closeButton.focus({ preventScroll: true });
    const scope = { generation: draft.generation, team: team.id };
    const response = await request(draft.target.route + "/agent-start-options", scope);
    if (form !== draft) return;
    if (!response.ok || !response.body) {
      if (response.status === 404 || response.status === 409) {
        error("The " + place + " or channel changed. Check which Herdr tabs are available.", () => listTeams(draft));
      } else {
        error("Could not check clients in the " + place + ". Check Herdr and the local Chorus launcher.", () => discover(draft, team));
      }
      return;
    }
    configure(draft, team, destination, response.body, scope);
  }

  function unavailableText(entry) {
    if (entry.problem.kind === "setup") {
      return entry.name + ": run " + entry.problem.value.command + ", then reopen Add agent.";
    }
    const reason = entry.problem.value;
    if (reason === "configuration_conflict") {
      return "Antigravity: check its global Chorus connection in Antigravity’s MCP settings, then reopen Add agent.";
    }
    if (reason === "workspace_configuration_conflict") {
      return "Antigravity: check the competing Chorus entry or unreadable MCP configuration in this checkout, then reopen Add agent.";
    }
    if (reason === "connection_required") return entry.name + ": run chorus setup --global, then reopen Add agent.";
    if (reason === "programs_invalid") return entry.name + ": fix the Herdr programs.json file, then check again.";
    return entry.name + ": check its configured run command in Herdr, then check again.";
  }

  function configure(draft, team, destination, options, scope) {
    const change = draft.teams.length > 1 ? button("Change tab", () => chooseTeam(draft)) : null;
    if (change) destination.append(change);
    const problem = status("");
    const unavailable = options.unavailable.map(entry => element("p", "agent-launch-unavailable", unavailableText(entry)));
    if (options.clients.length === 0) {
      const retry = button("Check again", () => discover(draft, team), "agent-launch-retry");
      show([destination, status("No clients are ready in the " + tabPlace(team, draft.teams) + "."), ...unavailable], retry);
      retry.focus({ preventScroll: true });
      return;
    }
    const fields = element("fieldset", "agent-launch-fields");
    const picker = element("div", "agent-launch-choices");
    const catalogNote = element("p", "agent-launch-catalog-note");
    const permission = element("label", "agent-launch-permission");
    const checkbox = element("input", "");
    checkbox.type = "checkbox";
    const effect = element("span", "agent-launch-permission-effect");
    permission.append(checkbox, element("span", "", "Skip permission prompts"), effect);
    checkbox.addEventListener("change", () => {
      draft.skipPrompts = checkbox.checked;
      effect.hidden = !checkbox.checked;
    });
    fields.append(picker, catalogNote, permission);
    let choice;
    let client;
    const previous = draft.choice;
    const verified = previous && options.clients.find(entry => entry.client === previous.family);
    const restore = verified && { ...previous, client: verified.option };
    let initial = true;
    const start = button("Start agent", () => {
      if (form !== draft || draft.target.pending || !choice || start.disabled) return;
      return startAgent(draft, team, options, scope, choice, client, { start, fields, problem, destination });
    }, "agent-launch-start agent-launch-primary");
    show([destination, fields, problem, ...unavailable], start);
    window.ChorusAgentModelPicker.mount(picker, options.clients.map(entry => ({
      id: entry.option,
      label: entry.name,
      models: entry.models.map(model => ({
        id: model.id, label: model.name, efforts: model.efforts,
        initialEffort: entry.client === "antigravity"
          ? model.efforts.find(level => model.id.endsWith("-" + level)) ?? null
          : null,
      })),
      defaultEfforts: entry.default_model.efforts,
      customModel: entry.custom_model,
    })), (selected, option, custom) => {
      choice = selected;
      client = options.clients.find(entry => entry.option === option);
      draft.choice = selected && { family: client.client, model: selected.model, effort: selected.effort, custom };
      if (initial && previous && (previous.family !== client.client || previous.model !== selected?.model)) {
        problem.textContent = "Your previous client or model is unavailable in the " + tabPlace(team, draft.teams) + ".";
      } else if (initial && previous?.effort && previous.effort !== selected?.effort) {
        problem.textContent = "Your previous effort is unavailable for this model.";
      } else {
        problem.textContent = "";
      }
      initial = false;
      const available = client.permission_bypass.available;
      permission.hidden = !available;
      checkbox.checked = available && draft.skipPrompts;
      effect.hidden = !checkbox.checked;
      effect.textContent = client.permission_bypass.effect;
      catalogNote.hidden = client.model_list !== "failed";
      if (!catalogNote.hidden) catalogNote.textContent = "Could not list " + client.name + " models. You can still use its default.";
      start.disabled = !selected;
    }, restore);
    picker.querySelector(".agent-model-trigger").focus({ preventScroll: true });
  }

  function startPath(target, record) {
    return target.route + "/agent-starts/" + encodeURIComponent(record.attempt);
  }

  function choiceValue(kind, value) {
    return value === null ? { kind: "client_default", value: {} } : { kind, value };
  }

  async function startAgent(draft, team, options, scope, choice, client, ui) {
    const { target } = draft;
    const { start, fields, problem, destination } = ui;
    const identity = {
      ...scope, attempt: options.attempt, place: tabPlace(team, draft.teams),
      mayAskApproval: client.may_ask_approval,
    };
    try {
      // Commit the identity before dispatch. Reload may read it, but never sends Start.
      sessionStorage.setItem(storageKey(target), JSON.stringify(identity));
    } catch {
      problem.textContent = "Chorus could not remember this start in this browser tab. Allow session storage and try again.";
      return;
    }
    const record = { ...identity, phase: "sending" };
    target.pending = record;
    start.disabled = true;
    fields.disabled = true;
    const change = destination.querySelector("button");
    if (change) change.disabled = true;
    start.textContent = "Starting…";
    closeButton.textContent = "Close";
    problem.textContent = "Starting an agent in the " + record.place + ".";
    closeButton.focus({ preventScroll: true });

    const response = await request(startPath(target, record), {
      ...scope, client_option: choice.client, model: choiceValue("exact", choice.model), effort: choiceValue("level", choice.effort),
      bypass_permissions: client.permission_bypass.available && draft.skipPrompts,
    });
    const here = current.route === target.route && current.pending?.attempt === record.attempt;
    // A typed refusal is returned only by the copy that consumed the offer.
    // An interrupted or unrecognized response can still have started the agent.
    const refusal = response.body?.name;
    const destinationChanged = (response.status === 409 && refusal === "conflict") ||
      (response.status === 404 && refusal === "not_found");
    // Chorus checks a request's form before it runs anything, so a 400 also
    // proves nothing started.
    const malformed = response.status === 400;
    const refused = destinationChanged || malformed ||
      (response.status === 409 && ["option_changed", "offer_used", "busy"].includes(refusal)) ||
      (response.status === 503 && refusal === "unavailable");
    if (refused) {
      clearPending(target, record);
      if (!here) return;
      const retry = destinationChanged ? () => listTeams(draft) : () => discover(draft, team);
      const message = destinationChanged ? "The " + record.place + " or channel changed. Check which Herdr tabs are available." :
        refusal === "busy" ? "Another launch is in progress. Check the " + record.place + " again when it finishes." :
        refusal === "offer_used" ? "Another Add agent dialog was used first. Check the " + record.place + " again before starting." :
        refusal === "unavailable" ? "Could not start an agent in the " + record.place + ". Check Herdr and the local Chorus launcher." :
        malformed ? "Chorus could not accept this choice, so nothing was started in the " + record.place + ". Check the choice and try again." :
        "Client settings changed in the " + record.place + ". Check again before starting.";
      if (form !== draft) {
        current.message = message + " Reopen Add agent to check again.";
        renderNotice();
      } else {
        error(message, retry);
      }
      return;
    }
    if (!here) return;
    const phase = applyLaunchStatus(current, current.pending, response);
    if (form === draft) closeForm(true);
    renderNotice();
    if (phase === "uncertain") await reconcile(current);
  }

  function applyLaunchStatus(target, record, response) {
    const state = response.ok ? response.body?.state : null;
    const proven = state?.value?.terminal && state.value.handle ? state.value : null;
    if (proven && record.handle !== proven.handle) {
      record.handle = proven.handle;
      const { generation, team, attempt, handle, place, mayAskApproval } = record;
      try {
        sessionStorage.setItem(storageKey(target), JSON.stringify({ generation, team, attempt, handle, place, mayAskApproval }));
      } catch {
        // The saved attempt is enough: a reload reads the name from its status.
      }
    }
    // The agent can join before this reply, with no later roster change.
    if (settleJoin(target)) return "joined";
    if (proven && state.kind === "ended") {
      clearPending(target, record);
      target.message = "The agent’s terminal in the " + record.place + " ended before Chorus saw it join.";
      return "ended";
    }
    record.phase = proven && state.kind === "running" ? "running" : "uncertain";
    return record.phase;
  }

  async function reconcile(target) {
    const record = target?.pending;
    if (!record || record.phase === "sending" || record.checking || record.showing) return;
    const phase = record.phase;
    record.checking = true;
    record.seen = target.present;
    record.notice = undefined;
    renderNotice();
    const query = new URLSearchParams({ generation: record.generation, team: record.team });
    const response = await request(startPath(target, record) + "?" + query);
    record.checking = false;
    if (target !== current || target.pending !== record || record.phase !== phase) {
      if (target === current) renderNotice();
      return;
    }
    applyLaunchStatus(target, record, response);
    followJoin(target);
    renderNotice();
  }

  async function showInHerdr(target) {
    const record = target?.pending;
    if (record?.phase !== "running" || record.showing || record.checking) return;
    record.showing = true;
    record.notice = undefined;
    renderNotice();
    const response = await request(startPath(target, record) + "/show", { generation: record.generation, team: record.team });
    record.showing = false;
    if (target !== current || target.pending !== record) return;
    if (!response.ok) {
      record.phase = "uncertain";
      record.notice = "Could not open the agent’s terminal. Check the " + record.place + " in Herdr.";
    }
    renderNotice();
  }

  window.ChorusAgentLaunch = { render, open };
})();
