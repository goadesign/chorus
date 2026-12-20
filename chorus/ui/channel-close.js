// Close an extra channel from the dashboard and follow its agents as they
// leave. Where the message box sits, a closing channel says how many agents it
// waits for and offers Cancel closing; an archived channel says it is
// read-only.
(() => {
  "use strict";

  // context is the channel being read, as app.js last rendered it (render).
  let context = null;
  // dialog asks the person to confirm Close channel ("confirm"), or lists the
  // agents a closing channel waits for so one can be removed ("agents").
  let dialog;
  let mode = "";
  // session counts each showing of the dialog, so a saved close ends only the
  // confirmation that asked for it (decide).
  let session = 0;
  let title;
  let body;
  let errorLine;
  let confirm;
  let dismissButton;
  // focusTargets maps each focus key the dialog drew to its control, so a
  // redraw returns focus to the same action.
  let focusTargets = new Map();
  // invoker is the control that opened the dialog, for focus to return to.
  let invoker = null;
  // removing is the removal waiting for the person's yes, as the list showed
  // it: { handle, registration, request }. A later session of the agent or
  // a later close request is a different decision, never this one.
  let removing = null;
  // sent is the decision whose request runs, one at a time: { kind, swarm,
  // channel } with, for a cancel, the close request, and for a Remove, the
  // close request, agent handle and registration (applies). Controls stay
  // focusable while it runs, marked aria-disabled, because a disabled button
  // would drop focus.
  let sent = null;
  // notice replaces the message box in a channel that stopped taking posts.
  let notice;
  let status;
  let detail;
  let showAgents;
  let cancelClosing;
  let outcomeLine;
  // outcome is what became of a decision after its dialog closed, kept until
  // another channel opens: { decision, text } for a refusal, shown while the
  // decision applies, or { decision, overtaken: true } for a cancel that
  // arrived after the close moved on.
  let outcome = null;

  // render shows the phase of ctx.channel, the channel being read, or nothing
  // when none is. ctx carries what app.js knows about it:
  //   swarm     the project
  //   viewer    the person's handle, which Chorus checks on every decision
  //   channel   the channel from the view, with its lifecycle, or null
  //   agents    handles of the agents subscribed to it
  //   present   handles of the agents present in the project now
  //   draft     draft() reports whether the message box holds unsent text
  //             for it, read when the confirmation draws
  //   questions how many questions for the person wait in it
  //   accept    accept(channel, lifecycle, from) records the phase Chorus
  //             saved for a decision made while the view showed from, or
  //             with a null lifecycle only reloads the view
  function render(ctx) {
    if (!dialog) mount();
    const switched = context?.channel?.name !== ctx.channel?.name || context?.swarm !== ctx.swarm;
    context = ctx;
    if (switched) {
      outcome = null;
      if (dialog.open) dismiss();
    }
    renderNotice();
    if (dialog.open) renderDialog();
  }

  // offered reports whether Close channel is offered for the channel being
  // read: an open channel that Chorus says can close. The channel with the
  // project's own name never can.
  function offered() {
    const lifecycle = context?.channel?.lifecycle;
    return lifecycle?.kind === "open" && lifecycle.value.can_close;
  }

  // open asks the person to confirm closing the channel being read. from is
  // the control that asked, the More button. Focus starts on Cancel.
  function open(from) {
    if (!offered()) return;
    invoker = from;
    mode = "confirm";
    session++;
    errorLine.textContent = "";
    renderDialog();
    dialog.showModal();
    dismissButton.focus();
  }

  // mount builds the dialog and fills the notice in the message box's place.
  function mount() {
    dialog = document.createElement("dialog");
    dialog.className = "channel-close-dialog";
    dialog.setAttribute("aria-labelledby", "channel-close-title");
    // Escape closes the dialog, not a drawer beneath it.
    dialog.addEventListener("keydown", event => event.stopPropagation());
    dialog.addEventListener("cancel", event => {
      event.preventDefault();
      dismiss();
    });
    title = document.createElement("h2");
    title.id = "channel-close-title";
    body = document.createElement("div");
    body.className = "channel-close-content";
    errorLine = document.createElement("p");
    errorLine.className = "channel-close-error";
    errorLine.setAttribute("role", "alert");
    const buttons = document.createElement("div");
    buttons.className = "channel-close-actions";
    confirm = button("btn-primary btn-sm is-danger", "", () => void closeChannel());
    dismissButton = button("btn-tonal btn-sm", "Cancel", () => dismiss());
    buttons.append(confirm, dismissButton);
    dialog.append(title, body, errorLine, buttons);
    document.body.append(dialog);

    notice = document.getElementById("channel-phase-notice");
    status = document.createElement("p");
    status.className = "channel-phase-status";
    detail = document.createElement("p");
    detail.className = "channel-phase-detail";
    showAgents = button("btn-tonal btn-sm", "Show agents", () => openAgents(showAgents));
    showAgents.setAttribute("aria-haspopup", "dialog");
    cancelClosing = button("btn-tonal btn-sm", "Cancel closing", () => void cancel());
    const actions = document.createElement("div");
    actions.className = "channel-phase-actions";
    actions.append(showAgents, cancelClosing);
    outcomeLine = document.createElement("p");
    outcomeLine.className = "channel-phase-outcome";
    outcomeLine.setAttribute("role", "status");
    notice.append(status, detail, actions, outcomeLine);
  }

  // renderNotice updates the notice in place, so a control keeps its focus
  // while the agents it waits for leave.
  function renderNotice() {
    const channel = context.channel;
    const kind = channel?.lifecycle.kind;
    const hadFocus = notice.contains(document.activeElement);
    notice.hidden = !channel || kind === "open";
    outcomeLine.textContent = outcomeText(channel);
    if (!notice.hidden) {
      if (kind === "closing") {
        const waiting = channel.lifecycle.value.remaining.length;
        status.textContent = `Closing · Waiting for ${count(waiting, "agent")} to leave.`;
        detail.textContent = `Posting is stopped. Cancel closing to keep ${channel.name} open; agents who already left stay out.`;
      } else {
        status.textContent = `Archived ${when(channel.lifecycle.value.archived_at_ms)} · ${channel.name} is read-only.`;
        detail.textContent = "";
      }
      detail.hidden = !detail.textContent;
      showAgents.hidden = kind !== "closing";
      cancelClosing.hidden = kind !== "closing";
      setBusy(showAgents);
      setBusy(cancelClosing);
    }
    // A control that left with its phase hands focus to the message box, when
    // the channel took posts again, or to the channel title, once the page
    // finishes the update that may show the box again.
    if (hadFocus) {
      queueMicrotask(() => {
        const active = document.activeElement;
        if (active && active !== document.body && !(notice.contains(active) && !usable(active))) return;
        [document.getElementById("send-text"), document.getElementById("active-title")]
          .find(usable)?.focus({ preventScroll: true });
      });
    }
  }

  // outcomeText says what became of a decision about the channel being read
  // after its dialog closed. A refusal shows while the decision applies. A
  // cancel that lost to the last agent leaving names the archive, one
  // overtaken by a new close request says so, and one that another person's
  // cancel already settled needs no word.
  function outcomeText(channel) {
    const decision = outcome?.decision;
    if (!channel || !decision) return "";
    if (!outcome.overtaken) return applies(decision) ? outcome.text : "";
    if (decision.swarm !== context.swarm || decision.channel !== channel.name) return "";
    switch (channel.lifecycle.kind) {
      case "archived":
        return `${channel.name} was archived before your cancel reached Chorus.`;
      case "closing":
        return channel.lifecycle.value.request_id === decision.request
          ? `${channel.name} changed before your cancel reached Chorus. It is still closing.`
          : `${channel.name} was closed again before your cancel reached Chorus.`;
      default:
        return "";
    }
  }

  // applies reports whether the channel being read still shows what decision
  // was made against, so a reply's words still describe it: the same project
  // and channel, open for a close, the same close request for a cancel, and
  // for a Remove also the agent in the same session or gone (removalChange).
  // The open dialog and the notice both show a refusal or a failure to reach
  // Chorus only while it applies; once the view moved on, it shows the newer
  // state.
  function applies(decision) {
    const channel = context.channel;
    if (decision.swarm !== context.swarm || decision.channel !== channel?.name) return false;
    const phase = channel.lifecycle;
    switch (decision.kind) {
      case "close":
        return phase.kind === "open";
      case "cancel":
        return phase.kind === "closing" && phase.value.request_id === decision.request;
      default:
        return phase.kind === "closing" && !removalChange(channel, decision);
    }
  }

  // removalChange says what changed in the closing channel since the person
  // chose Remove for the agent a removal names, or "" while the list shows it
  // as it was: the same close request, with the agent in the same session or
  // gone.
  function removalChange(channel, { handle, registration, request }) {
    const { request_id: current, remaining } = channel.lifecycle.value;
    if (current !== request) {
      return `${channel.name} was closed again since you chose Remove. Check the list, then choose Remove again.`;
    }
    const member = remaining.find(entry => entry.handle === handle);
    if (member && member.registration_id !== registration) {
      return `@${handle} started a new session since you chose Remove. Choose Remove again to remove it.`;
    }
    return "";
  }

  // renderDialog draws the open dialog from the current view: the
  // confirmation while the channel is open, or the agents it waits for while
  // it closes. A channel that left that phase meanwhile closes the dialog,
  // and its notice shows where it went; while the person's own decision runs,
  // that decision closes it instead (decide).
  function renderDialog() {
    const channel = context.channel;
    if ((mode === "confirm" && !offered()) || (mode === "agents" && channel?.lifecycle.kind !== "closing")) {
      if (!sent) dismiss();
      return;
    }
    const focused = [...focusTargets].find(([, control]) => control === document.activeElement)?.[0];
    focusTargets = new Map();
    if (mode === "confirm") {
      renderConfirmation(channel);
    } else {
      renderAgents(channel);
    }
    setBusy(confirm);
    // A redraw keeps focus on the same action, on the row's Remove… when its
    // warning went away, or on the dialog's last button when the agent it
    // belonged to left.
    if (focused && !dialog.contains(document.activeElement)) {
      const row = focused.replace(/^(?:keep|confirm-remove):/, "remove:");
      (focusTargets.get(focused) || focusTargets.get(row) || dismissButton).focus();
    }
  }

  // renderConfirmation states the one consequence of closing first, then
  // what stays possible and what the person would lose.
  function renderConfirmation(channel) {
    const agents = context.agents.length;
    title.textContent = agents
      ? `Stop posting in ${channel.name} and ask ${count(agents, "agent")} to finish and leave?`
      : `Archive ${channel.name} now?`;
    confirm.textContent = agents ? "Close channel" : "Archive channel";
    confirm.hidden = false;
    dismissButton.textContent = "Cancel";
    const lines = [agents
      ? "You can cancel until the last agent leaves. Then the channel becomes read-only."
      : "It has no agents, so it becomes read-only at once."];
    lines.push("Its messages stay readable under the usual history limits.");
    if (context.draft()) lines.push("Your unsent message stays in the box to copy, but it can no longer be sent here.");
    if (context.questions === 1) {
      lines.push(`The question waiting for you in ${channel.name} can no longer be answered there.`);
    } else if (context.questions > 1) {
      lines.push(`The ${context.questions} questions waiting for you in ${channel.name} can no longer be answered there.`);
    }
    body.replaceChildren(...lines.map(paragraph));
  }

  // renderAgents lists the agents a closing channel waits for, each with
  // Remove…, the warning once the person chose it, or Removing… once the
  // removal is sent. A warning or a sent removal holds only for the request
  // and registration it showed: when either changes, a line says why the
  // choice must be made again (removalChange), and a refusal of the sent one
  // adds nothing (applies).
  function renderAgents(channel) {
    const { remaining } = channel.lifecycle.value;
    title.textContent = `Agents leaving ${channel.name}`;
    confirm.hidden = true;
    dismissButton.textContent = "Done";
    if (removing) {
      const change = removalChange(channel, removing);
      if (change) errorLine.textContent = change;
      if (change || !remaining.some(member => member.handle === removing.handle)) removing = null;
    }
    if (sent?.kind === "remove") errorLine.textContent = removalChange(channel, sent);
    const list = document.createElement("ul");
    list.className = "channel-close-members";
    list.append(...remaining.map(member => memberRow(channel, member, remaining.length === 1)));
    body.replaceChildren(
      paragraph(`Waiting for ${count(remaining.length, "agent")}. Each leaves when its work is done or handed off.`), list);
  }

  // memberRow shows one agent the channel waits for, with Remove…, with the
  // warning and choice once the person chose Remove…, or as Removing… once
  // the removal is sent. There is no undo, so a sent removal offers no Keep.
  // last says whether it is the only one left.
  function memberRow(channel, member, last) {
    const row = document.createElement("li");
    row.className = "channel-close-member";
    const name = document.createElement("span");
    name.className = "channel-close-member-name";
    name.textContent = `@${member.handle}`;
    row.append(name);
    if (!context.present.has(member.handle)) {
      const away = document.createElement("span");
      away.className = "channel-close-member-state";
      away.textContent = "Unreachable";
      row.append(away);
    }
    if (sent?.kind === "remove" && sent.handle === member.handle && !removalChange(channel, sent)) {
      // Focus rests here while Chorus answers, then on the row's Remove….
      const pending = document.createElement("span");
      pending.className = "channel-close-member-state";
      pending.tabIndex = -1;
      pending.textContent = "Removing…";
      focusTargets.set(`remove:${member.handle}`, pending);
      row.append(pending);
      return row;
    }
    if (removing?.handle !== member.handle) {
      const ask = button("btn-tonal btn-sm", "Remove…", () => {
        if (sent) return;
        removing = { handle: member.handle, registration: member.registration_id, request: channel.lifecycle.value.request_id };
        errorLine.textContent = "";
        renderDialog();
        focusTargets.get(`keep:${member.handle}`)?.focus();
      });
      ask.setAttribute("aria-label", `Remove @${member.handle} from ${channel.name}`);
      setBusy(ask);
      focusTargets.set(`remove:${member.handle}`, ask);
      row.append(ask);
      return row;
    }
    const warning = paragraph(`Remove @${member.handle} from ${channel.name} now? ` +
      "Work it has not finished or handed off stays unfinished. Its other channels stay as they are, " +
      `and its terminal keeps running.${last ? ` It is the last agent, so ${channel.name} becomes read-only.` : ""}`);
    const yes = button("btn-primary btn-sm is-danger", "Remove", () => void remove(removing));
    const keep = button("btn-tonal btn-sm", "Keep", () => {
      removing = null;
      renderDialog();
      focusTargets.get(`remove:${member.handle}`)?.focus();
    });
    focusTargets.set(`confirm-remove:${member.handle}`, yes);
    focusTargets.set(`keep:${member.handle}`, keep);
    const choices = document.createElement("div");
    choices.className = "channel-close-member-actions";
    choices.append(yes, keep);
    const choice = document.createElement("div");
    choice.className = "channel-close-member-confirm";
    choice.setAttribute("role", "group");
    choice.setAttribute("aria-label", `Remove @${member.handle}?`);
    choice.append(warning, choices);
    row.append(choice);
    return row;
  }

  // openAgents lists the agents the closing channel waits for.
  function openAgents(from) {
    invoker = from;
    mode = "agents";
    session++;
    removing = null;
    errorLine.textContent = "";
    renderDialog();
    dialog.showModal();
    (focusTargets.values().next().value || dismissButton).focus();
  }

  // dismiss closes the dialog and returns focus to the first control in
  // preferred, the one that opened it, or, when the page no longer shows
  // those, the notice, More, or the channel title. Focus moves once the page
  // finishes the update that closed the dialog, which can hide More.
  function dismiss(preferred = []) {
    const wasOpen = dialog.open;
    dialog.close();
    mode = "";
    session++;
    removing = null;
    focusTargets = new Map();
    if (!wasOpen) return;
    queueMicrotask(() => {
      [...preferred, invoker, showAgents, document.getElementById("more-button"), document.getElementById("active-title")]
        .find(usable)?.focus({ preventScroll: true });
    });
  }

  // closeChannel asks Chorus to close the channel the confirmation shows, at
  // the revision of the view that drew it; once saved, decide ends the
  // confirmation.
  async function closeChannel() {
    const channel = context.channel;
    await decide({ kind: "close" }, "close", { revision: channel.lifecycle.value.revision }, {
      channel_changed: `${channel.name} changed while this was open. Check and confirm again.`,
      protected_channel: `${channel.name} stays open because it is the project's own channel.`,
    });
  }

  // cancel asks Chorus to stop closing the channel being read. A cancel that
  // arrives after the close moved on is reported against the channel's phase
  // in the next view (outcomeText).
  async function cancel() {
    const { swarm, channel } = context;
    const request = channel.lifecycle.value.request_id;
    const target = { kind: "cancel", request };
    if (await decide(target, `close/${encodeURIComponent(request)}/cancel`, null, {}) === "channel_changed") {
      outcome = { decision: { ...target, swarm, channel: channel.name }, overtaken: true };
    }
  }

  // remove sends the removal the person confirmed, which then shows as
  // Removing… in its row: the agent's handle, with the registration and close
  // request the warning showed, so Chorus refuses it if either changed. When
  // the agent left on its own meanwhile, the refreshed list shows it gone
  // beside the message.
  async function remove({ handle, registration, request }) {
    const channel = context.channel;
    removing = null;
    await decide({ kind: "remove", handle, registration, request }, `close/${encodeURIComponent(request)}/remove`,
      { handle, registration_id: registration }, {
        channel_changed: `@${handle} or ${channel.name} changed before Chorus received this. Check the list again.`,
      });
  }

  // decide sends target, one of the person's decisions about the channel
  // being read ({ kind } and what it names, see sent), and records the phase
  // Chorus saved, the lifecycle member of its reply; a saved close also ends
  // the confirmation that asked for it. For a refusal it reloads the view,
  // shows the reason while the decision applies, in the open dialog or else
  // below the channel's notice, and returns the refusal's name. refusals
  // gives the words for refusals the person can act on; others show Chorus's
  // own message. It returns null otherwise: saved, no answer from Chorus, or
  // another decision still running. Only a saved close looks at which
  // showing of the dialog asked (session), to end that confirmation alone.
  async function decide(target, action, payload, refusals) {
    if (sent) return null;
    const { swarm, viewer, accept, channel } = context;
    const asked = session;
    const from = channel.lifecycle;
    const decision = { ...target, swarm, channel: channel.name };
    const show = (reason) => {
      if (dialog.open && applies(decision)) errorLine.textContent = reason;
      else outcome = { decision, text: reason };
    };
    sent = decision;
    outcome = null;
    errorLine.textContent = "";
    refresh();
    try {
      let response;
      try {
        response = await fetch(
          `/swarms/${encodeURIComponent(swarm)}/channels/${encodeURIComponent(channel.name.slice(1))}/${action}`, {
            method: "POST",
            headers: {
              Accept: "application/json",
              "Chorus-Viewer": viewer,
              ...(payload ? { "Content-Type": "application/json" } : {}),
            },
            body: payload ? JSON.stringify(payload) : undefined,
          });
      } catch {
        show("Chorus did not answer. Check that it is running, then try again.");
        return null;
      }
      if (response.ok) {
        accept(channel.name, (await response.json()).lifecycle, from);
        // Focus rests on Show agents, never on Cancel closing, where a second
        // Enter would undo the close.
        if (mode === "confirm" && session === asked) dismiss([showAgents, document.getElementById("active-title")]);
        return null;
      }
      const refusal = await response.json().catch(() => null);
      const name = refusal?.name || `HTTP ${response.status}`;
      if (refusal?.name !== "channel_changed" || refusals.channel_changed) {
        show(refusals[refusal?.name] || refusal?.message || `Chorus refused the request (HTTP ${response.status}).`);
      }
      accept(channel.name, null, from);
      return name;
    } finally {
      sent = null;
      refresh();
    }
  }

  // refresh redraws the notice and the open dialog for the current context.
  function refresh() {
    renderNotice();
    if (dialog.open) renderDialog();
  }

  // setBusy marks control unavailable while a request runs, keeping it
  // focusable; its click handler waits for the request (decide).
  function setBusy(control) {
    if (sent) control.setAttribute("aria-disabled", "true");
    else control.removeAttribute("aria-disabled");
  }

  // usable reports whether the page shows control and the person can use it.
  function usable(control) {
    // Browsers name the visibility option either way; each ignores the other.
    return Boolean(control) && !control.disabled &&
      control.checkVisibility({ visibilityProperty: true, checkVisibilityCSS: true });
  }

  // button makes a button labelled text that calls onClick.
  function button(className, text, onClick) {
    const control = document.createElement("button");
    control.type = "button";
    control.className = className;
    control.textContent = text;
    control.addEventListener("click", onClick);
    return control;
  }

  // paragraph makes a paragraph of text.
  function paragraph(text) {
    const line = document.createElement("p");
    line.textContent = text;
    return line;
  }

  // count writes n with its noun, "1 agent" or "3 agents".
  function count(n, noun) {
    return `${n} ${noun}${n === 1 ? "" : "s"}`;
  }

  // when writes the date and time a channel was archived, in the person's
  // locale.
  function when(ms) {
    return new Date(ms).toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
  }

  window.ChorusChannelClose = { render, offered, open };
})();
