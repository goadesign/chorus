// Catch me up sends an explicit request to one agent in one channel while
// leaving the normal composer and channel reply flow in place. One click asks
// a channel's lead; a choice comes first only when there is something to choose.
// The asking tab remembers each channel's current request and reads its status
// from the published view until the recipient's threaded reply answers it.
(() => {
  "use strict";

  const { displayName } = window.ChorusStream;

  const prompt = [
    "Catch me up in plain English, assuming no context. Check the plan and the latest evidence for this channel. " +
      "Name the specific change we want, why it matters and how we’ll know it worked.",
    "**We are here** — Give the last verified result and the next hurdle. " +
      "If I need to decide something now, ask and recommend a choice.",
    "Number the main outcomes through the finish. Mark each **Done**, **Underway**, **Blocked** or **Next**. " +
      "Give one short line each. Say what’s proven for the current work and what remains. " +
      "Show parallel work separately. Quantify important gaps where known. Say what clears each blocker.",
    "Aim for 150 words. Skip internal IDs, jargon and activity logs. Flag uncertainty. " +
      "Never guess percentages or when I last visited. Reply directly to this message.",
  ].join("\n\n");

  // A registered alias addresses one exact participant. For earlier handles,
  // exclude spellings shared by several members and the all-members tag.
  function addressableAgents(view, channel) {
    const counts = new Map();
    for (const { handle } of channel.positions) {
      const folded = handle.toLowerCase();
      counts.set(folded, (counts.get(folded) ?? 0) + 1);
    }
    return view.agents.filter(agent => {
      const folded = agent.handle.toLowerCase();
      return agent.model !== "human" && agent.model !== "service" &&
        agent.channels.includes(channel.name) && folded !== "all" && (agent.name || counts.get(folded) === 1);
    });
  }

  // leadOf returns the channel's lead when the pin names exactly one
  // addressable agent, and null otherwise.
  function leadOf(view, channel) {
    return addressableAgents(view, channel).find(agent => agent.handle === channel.pin?.lead) ?? null;
  }

  // UNREAD_AFTER_MS is how long a request waits unread before the status
  // says so. An agent's one-shot watch exits as it delivers the request, so
  // every recipient has no watch for a moment, and an agent told to read
  // first finishes its current step; the server allows the same two minutes
  // before it calls an agent "notified, not read". The tab times the wait on
  // its own clock, from when it posted the request, because the server's
  // clock can differ from the browser's.
  const UNREAD_AFTER_MS = 2 * 60 * 1000;

  // requestKey names this tab's record of one channel's current request.
  // Other tabs, browsers and devices see the plain channel stream.
  function requestKey(swarm, viewer, channel) {
    return `chorus_catch_up:${swarm}:${viewer}:${channel}`;
  }

  // readRequest loads {generation, seq, recipient, askedAtMs} saved from a
  // confirmed post, or null when tab storage cannot supply it.
  function readRequest(key) {
    try {
      return JSON.parse(sessionStorage.getItem(key));
    } catch {
      return null;
    }
  }

  // saveRequest changes only what the tab remembers. Storage can be full or
  // denied even after Chorus has accepted the post.
  function saveRequest(key, request) {
    try {
      if (request) sessionStorage.setItem(key, JSON.stringify(request));
      else sessionStorage.removeItem(key);
    } catch {
      // The confirmed post is still in the channel.
    }
  }

  // requestEnded tests whether the channel replaced the request's stream or
  // trimmed the request. A stream that has never opened proves neither.
  function requestEnded(channel, request) {
    if (channel.generation === undefined) return false;
    const oldest = channel.messages[0]?.seq ?? channel.head_seq + 1;
    return channel.generation !== request.generation || oldest > request.seq;
  }

  // settleRequests uses a newly fetched view. The view still on screen when
  // a post completes can belong to an earlier stream with the same name.
  function settleRequests(view, viewer) {
    if (!viewer) return;
    for (const channel of view.channels) {
      const key = requestKey(view.swarm, viewer, channel.name);
      const request = readRequest(key);
      if (request && requestEnded(channel, request)) saveRequest(key, null);
    }
  }

  // currentRequest describes only the request in the stream this view shows.
  function currentRequest(swarm, viewer, channel) {
    const request = readRequest(requestKey(swarm, viewer, channel.name));
    return request && channel.generation !== undefined && !requestEnded(channel, request) ? request : null;
  }

  // requestStatus reads where a request stands from published facts alone.
  // Only the recipient's reply threaded to the request, in its stream
  // generation, answers it; another agent's reply or an unthreaded answer
  // leaves it waiting. advisory names why the recipient may not see it,
  // from facts about this request and where its recipient is now: "left"
  // (gone from the channel), "no_watch" (dormant, or not watching Chorus
  // while the request has waited unread for two minutes) or "unread"
  // (watching, and two minutes on still not read). The server's
  // "notified, not read" stays out: it covers any message the agent left
  // unread, on any channel or in its inbox, not this request. Each view, and
  // each poll that ends unchanged, recomputes the advisory against the clock.
  function requestStatus(view, channel, request) {
    const { seq, generation, recipient } = request;
    const answered = channel.messages.some(message => message.reply_to === seq &&
      message.sender === recipient && message.position.generation === generation);
    if (answered) return { answered: true, recipient };
    const agent = view.agents.find(candidate => candidate.handle === recipient);
    const position = channel.positions.find(member => member.handle === recipient);
    const departed = view.departed.find(member => member.handle === recipient);
    const read = (position?.read_seq ?? 0) >= seq;
    const sentAtMs = channel.messages.find(message => message.seq === seq)?.sent_at_ms ?? 0;
    const overdue = !read && Date.now() - request.askedAtMs >= UNREAD_AFTER_MS;
    return {
      answered: false,
      recipient,
      name: displayName(view, recipient),
      read,
      sentAtMs,
      advisory: !position || departed?.gone === "left" ? "left"
        : departed || (overdue && !agent?.watching_on_this_server) ? "no_watch"
          : overdue ? "unread" : "",
      terminal: Boolean(agent?.terminal_available),
    };
  }

  // requestsIn maps each channel's current request in this tab, by its
  // stream key ("#orders:42"), to its status, so the stream can show the
  // request as one line, with the status beneath it until the recipient's
  // reply answers it. A request the tab asked before it stays as posted.
  // The answer leaves the line as the reader had it, so the reply arrives
  // under one quiet line instead of the full prompt springing open.
  function requestsIn(view, swarm, viewer) {
    const requests = new Map();
    if (!view || view.swarm !== swarm || !viewer) return requests;
    for (const channel of view.channels) {
      if (channel.lifecycle?.kind === "closing" || channel.lifecycle?.kind === "archived") continue;
      const request = currentRequest(swarm, viewer, channel);
      const status = request && requestStatus(view, channel, request);
      if (status) requests.set(`${channel.name}:${request.seq}`, status);
    }
    return requests;
  }

  // mount wires the header button to the current dashboard view and to the
  // same human publisher the composer uses. One click asks a channel's lead
  // at once; without a lead, or with several channels in All conversations,
  // the button opens a short choice first. While the channel's current
  // request waits for its answer, the button opens a menu instead of posting.
  // A send outlives the choice: onPosted brings the request to the reader or
  // announces it, and onFailed reports a failure the closed panel can no
  // longer show.
  function mount({ context, publish, notePlace, onPosted, onFailed, onShowRequest, onOpenLatest, el, avatar, localTime }) {
    const action = document.getElementById("catch-up-action");
    const trigger = document.getElementById("btn-catch-up");
    const panel = document.getElementById("catch-up-panel");
    const options = document.getElementById("catch-up-options");
    const feedback = document.getElementById("catch-up-feedback");
    const sent = document.getElementById("catch-up-sent");
    const posting = "Posting your request…";
    let selection = null;
    let sending = false;
    let shownTrigger = "";
    let oneClick = false;
    let choicesView = null;

    // The All view can offer every real channel. An open channel only offers itself.
    function channelsFor({ view, swarm, scope }) {
      if (view?.swarm !== swarm) return [];
      return view.channels.filter((channel) => channel.lifecycle?.kind !== "closing" &&
        channel.lifecycle?.kind !== "archived" && (scope === "conversations" || channel.name === scope));
    }

    // waitingIn returns the channel's current request in this tab, with its
    // status, while it waits for its answer, and null otherwise.
    function waitingIn({ view, swarm, viewer }, channel) {
      const request = viewer ? currentRequest(swarm, viewer, channel) : null;
      const status = request && requestStatus(view, channel, request);
      return status && !status.answered ? { ...status, seq: request.seq, generation: request.generation } : null;
    }

    // plan says what one click does: ask the only channel's lead, choose a
    // channel or a recipient first, or open the menu of a request still
    // waiting for its answer.
    function plan(current) {
      const channels = channelsFor(current);
      const channel = channels.length === 1 ? channels[0] : null;
      return {
        channels,
        channel,
        lead: channel ? leadOf(current.view, channel) : null,
        waiting: channel ? waitingIn(current, channel) : null,
      };
    }

    // The button discloses the choices unless one click asks at once; an
    // open panel, such as after a failed ask, is disclosed either way.
    function syncDisclosure() {
      // Keep keyboard focus available while the closed action waits for its post.
      if (sending && panel.hidden) trigger.setAttribute("aria-disabled", "true");
      else trigger.removeAttribute("aria-disabled");
      if (oneClick && panel.hidden) {
        trigger.removeAttribute("aria-expanded");
        trigger.removeAttribute("aria-controls");
      } else {
        trigger.setAttribute("aria-controls", panel.id);
        trigger.setAttribute("aria-expanded", String(!panel.hidden));
      }
    }

    function close(restoreFocus) {
      selection = null;
      choicesView = null;
      panel.hidden = true;
      if (sending) sent.textContent = posting;
      update();
      if (restoreFocus) trigger.focus({ preventScroll: true });
    }

    function open(message = "") {
      panel.hidden = false;
      syncDisclosure();
      showChoices(message);
    }

    // The button names whom one click asks, so a click without a choice is
    // never a surprise. While a request waits it says so and offers options.
    // Its content changes only when that answer changes.
    function drawTrigger(view, { channels, channel, lead, waiting }) {
      const pending = sending && panel.hidden;
      const leadName = lead ? displayName(view, lead.handle) : "";
      const key = pending ? "posting" : waiting ? `waiting:${channel.name}:${waiting.seq}:${waiting.name}:${leadName}`
        : lead ? `lead:${channel.name}:${leadName}` : channel ? `who:${channel.name}` : "which";
      if (key === shownTrigger) return;
      shownTrigger = key;
      oneClick = Boolean(lead) && !waiting;
      const label = pending ? posting : waiting ? `Catch me up. Your request to @${waiting.name} is waiting. Show options`
        : lead ? `Catch me up: ask @${leadName}, the lead of ${channel.name}, for a plain summary`
          : channel ? `Catch me up: choose who to ask in ${channel.name}` : "Catch me up: choose a channel";
      trigger.setAttribute("aria-label", label);
      trigger.title = pending ? posting : waiting ? `Your request to @${waiting.name} is waiting`
        : lead ? `Ask @${leadName}, the lead of ${channel.name}`
          : channel ? `Choose who to ask in ${channel.name}` : "Choose a channel";
      trigger.replaceChildren(...(lead && !pending ? [avatar(lead)] : []), pending ? "Posting…" : "Catch me up",
        ...(!pending && (channels.length > 1 || waiting) ? [el("span", { className: "catch-up-chevron", "aria-hidden": "true" }, "⌄")] : []));
    }

    // Live updates only close a panel whose conversation changed. A person
    // about to press Ask must still see the same recipient they first saw.
    function update() {
      const current = context();
      const next = plan(current);
      action.hidden = next.channels.length === 0;
      if (!action.hidden) drawTrigger(current.view, next);
      if (selection && (action.hidden || selection.swarm !== current.swarm || selection.scope !== current.scope)) {
        close(false);
        return;
      }
      if (!sending && !panel.hidden && choicesView && current.view !== choicesView) {
        const previous = choicesView;
        choicesView = current.view;
        const members = [...(current.view?.agents || []), ...(current.view?.departed || [])];
        if (members.some(({ handle }) => displayName(previous, handle) !== displayName(current.view, handle))) {
          const focused = Array.from(options.querySelectorAll("button")).indexOf(document.activeElement);
          showChoices(feedback.textContent, focused);
        }
      }
      syncDisclosure();
    }

    // showChoices draws the open panel's current step: the menu of a waiting
    // request, the channels of All conversations, or whom to ask in one
    // channel (its lead, or anyone after "Ask someone else").
    function showChoices(message = "", focusIndex = 0) {
      const current = context();
      choicesView = current.view;
      const channels = channelsFor(current);
      const channel = channels.find(({ name }) => name === selection.channel);
      const waiting = selection.menu && channel ? waitingIn(current, channel) : null;
      feedback.textContent = message;
      if (waiting) {
        // "Ask again" goes to the lead the button now names when the lead
        // changed, and otherwise to the recipient the person asked.
        const lead = leadOf(current.view, channel);
        const again = lead && lead.handle !== waiting.recipient
          ? { handle: lead.handle, label: `Ask @${displayName(current.view, lead.handle)}, the lead now`, suggested: true }
          : { handle: waiting.recipient, label: `Ask @${waiting.name} again`, suggested: Boolean(lead) };
        const since = waiting.sentAtMs ? [" since ", localTime(waiting.sentAtMs)] : [];
        options.replaceChildren(
          el("p", { className: "catch-up-waiting" }, `Waiting for @${waiting.name}’s reply`, ...since),
          el("button", { type: "button", className: "nav-item catch-up-menu-item", onClick: () => {
            close(false);
            onShowRequest(current.swarm, { target: channel.name, seq: waiting.seq, generation: waiting.generation });
          } }, "Show my request"),
          el("button", { type: "button", className: "nav-item catch-up-menu-item", onClick: () =>
            ask(channel.name, again.handle, again.suggested) }, again.label),
          el("button", { type: "button", className: "nav-item catch-up-menu-item", onClick: () => {
            selection.menu = false;
            selection.anyone = true;
            showChoices();
          } }, "Ask someone else"));
      } else if (!channel) {
        // Each channel says whom it would ask. A channel with a lead asks at
        // once; the handle shown is the one the dispatch recheck expects. A
        // channel whose request still waits opens that request's menu.
        options.replaceChildren(el("p", {}, "Catch me up on which channel?"), ...channels.map((candidate) => {
          const waiting = waitingIn(current, candidate);
          if (waiting) {
            return el("button", {
              type: "button",
              className: "nav-item catch-up-channel",
              "aria-label": `${candidate.name}: your request to @${waiting.name} is waiting`,
              onClick: () => {
                selection.channel = candidate.name;
                selection.menu = true;
                showChoices();
              },
            }, candidate.name, el("small", {}, `Waiting for @${waiting.name}’s reply`));
          }
          const lead = leadOf(current.view, candidate);
          const leadName = lead ? displayName(current.view, lead.handle) : "";
          return el("button", {
            type: "button",
            className: "nav-item catch-up-channel",
            "aria-label": lead ? `${candidate.name}: ask @${leadName}, the lead` : `${candidate.name}: no lead, choose who to ask`,
            onClick: () => {
              selection.channel = candidate.name;
              if (lead) void ask(candidate.name, lead.handle, true);
              else showChoices();
            },
          }, candidate.name, el("small", {}, lead ? `@${leadName}, lead` : "No lead: you choose who"));
        }));
      } else {
        const agents = addressableAgents(current.view, channel);
        const lead = selection.anyone ? null : leadOf(current.view, channel);
        const choices = lead ? [lead] : agents;
        const label = lead ? `Ask the lead of ${channel.name}` : `Who should catch you up on ${channel.name}?`;
        // An agent without a watch on this server reads the request later. Say
        // so once when every choice shares that, and per choice otherwise.
        const delayedAll = choices.length > 0 && choices.every(agent => !agent.watching_on_this_server);
        options.replaceChildren(el("p", {}, choices.length ? label : `No agent is available in ${channel.name}.`),
          ...(delayedAll ? [el("p", {}, "Replies may be delayed.")] : []),
          ...choices.map(agent => el("button", { type: "button", className: "btn-tonal catch-up-ask", onClick: () =>
            ask(channel.name, agent.handle, Boolean(lead)) },
          `Ask @${displayName(current.view, agent.handle)}`,
          delayedAll || agent.watching_on_this_server ? null : el("small", {}, "Reply may be delayed"))),
          ...(channels.length > 1 ? [el("button", { type: "button", className: "nav-item", onClick: () => {
            selection.channel = "";
            showChoices();
          } }, "Change channel")] : []));
      }
      if (focusIndex >= 0) {
        (options.querySelectorAll("button")[focusIndex] ?? trigger).focus({ preventScroll: true });
      }
    }

    // showUnconfirmed explains a post whose outcome is unknown. It offers the
    // channel's latest messages and no way to ask again, since the request
    // may have been stored.
    function showUnconfirmed(swarm, name) {
      choicesView = null;
      panel.hidden = false;
      syncDisclosure();
      feedback.textContent = "Couldn’t confirm delivery. Check the channel before asking again.";
      options.replaceChildren(el("button", { type: "button", className: "nav-item catch-up-latest", onClick: () => {
        close(false);
        onOpenLatest(swarm, name);
      } }, "Show latest messages"));
      options.querySelector("button").focus({ preventScroll: true });
    }

    // Recheck the exact visible choice at dispatch. A different pin or a
    // departed recipient cannot redirect a previously displayed Ask button.
    // A post the server accepted becomes the channel's current request.
    async function ask(name, handle, suggested) {
      if (sending) return;
      const shown = selection;
      const current = context();
      const channel = channelsFor(current).find(candidate => candidate.name === name);
      if (!shown || shown.swarm !== current.swarm || shown.scope !== current.scope) return;
      const recipient = channel && addressableAgents(current.view, channel).find(agent => agent.handle === handle);
      if (!recipient || (suggested && channel.pin?.lead !== handle)) {
        selection.menu = false;
        open("The channel or recipient changed. Choose who to ask again.");
        return;
      }
      if (!current.live) {
        selection.menu = false;
        open("Reconnect to Chorus before asking.");
        return;
      }
      const place = notePlace();
      sending = true;
      choicesView = null;
      update();
      if (options.contains(document.activeElement)) trigger.focus({ preventScroll: true });
      options.replaceChildren();
      feedback.textContent = posting;
      sent.textContent = panel.hidden ? posting : "";
      let posted;
      try {
        posted = await publish(shown.swarm, name, `@${displayName(current.view, recipient.handle)} ${prompt}`);
      } catch (error) {
        sending = false;
        sent.textContent = "";
        const active = document.activeElement;
        if (selection !== shown || (active && active !== document.body && !action.contains(active))) {
          if (selection === shown) close(false);
          onFailed(shown.swarm, name, handle);
        } else if (error.name === "DeliveryUnconfirmed") {
          showUnconfirmed(shown.swarm, name);
        } else {
          selection.menu = false;
          open(error.message);
        }
        update();
        return;
      }
      // Chorus accepted the request: it is final. Nothing below reopens the
      // choices or offers to ask again.
      sending = false;
      sent.textContent = "";
      const { sender, target, seq, generation } = posted;
      saveRequest(requestKey(shown.swarm, sender, target), { generation, seq, recipient: handle, askedAtMs: Date.now() });
      // Dismissing the menu lets the send finish but ends its automatic reveal.
      const revealFrom = selection === shown ? place : undefined;
      if (revealFrom) close(action.contains(document.activeElement));
      else update();
      onPosted(shown.swarm, { target, seq, generation }, revealFrom, () => { sent.textContent = `Request posted in ${name}.`; });
    }

    trigger.addEventListener("click", () => {
      if (!panel.hidden) {
        close(true);
        return;
      }
      const current = context();
      const { channels, channel, lead, waiting } = plan(current);
      if (sending || channels.length === 0) return;
      selection = { swarm: current.swarm, scope: current.scope, channel: channel?.name ?? "",
        menu: Boolean(waiting), anyone: false };
      if (lead && !waiting) void ask(channel.name, lead.handle, true);
      else open();
    });
    action.addEventListener("keydown", event => {
      if (event.key !== "Escape" || !selection) return;
      event.preventDefault();
      event.stopPropagation();
      close(true);
    });
    document.addEventListener("click", event => {
      // A choice can replace the clicked button before the event bubbles here.
      if (selection && !event.composedPath().includes(action)) close(false);
    });
    return { update };
  }

  window.ChorusCatchUp = { leadOf, mount, requestsIn, settleRequests };
})();
