// Chorus Workspace Controller (State, ETag Long-Polling, Left Rail,
// Attention Routing, Plan Split Pane, and Context-Locked Composer).
(() => {
  "use strict";

  const { activeChannels, compareHandles, computeAttention: rawComputeAttention, questionKey, positionKey, matchesMember, viewShowsDMsTo, memberFilterLabel, mentionsHandle } = window.ChorusStream;
  const { displayName, sentName } = window.ChorusStream;
  // SWARM_HASH_RE validates workspace identifiers in URL location hashes.
  const SWARM_HASH_RE = /^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$/;
  const conversationFilters = { all: "All", channels: "Channels", mine: "My DMs", team: "Team DMs" };
  // TARGET_HASH_RE validates conversation target identifiers in URL location hashes.
  const TARGET_HASH_RE = /^(?:#[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}|@[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}|dm:[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}↔[a-zA-Z0-9][a-zA-Z0-9_-]{0,31})$/;
  // CHAR_COUNTER_THRESHOLD is the Unicode rune count where #char-count becomes visible.
  const CHAR_COUNTER_THRESHOLD = 12000;
  // MAX_MESSAGE_CHARS matches MaxLength(16000) in design/design.go (UTF-8 runes).
  const MAX_MESSAGE_CHARS = 16000;
  // HANDLE_RE validates 1..32-character participant handles.
  const HANDLE_RE = /^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$/;
  // BOTTOM_PIN_THRESHOLD_PX is the scroll distance from the bottom within which
  // #message-stream stays auto-pinned to incoming messages.
  const BOTTOM_PIN_THRESHOLD_PX = 32;

  // smoothBottomScroll tracks an in-flight programmatic smooth scroll to the
  // bottom of #message-stream so intermediate scroll frames do not falsely unpin
  // state.pinnedToBottom or flash #btn-jump-latest, while any upward user scroll
  // cancels the animation lock immediately.
  const smoothBottomScroll = {
    active: false,
    token: 0,
    lastTop: 0,
    targetMax: 0,
    cleanup: null,
  };

  // lastStreamScrollTop records #message-stream's scrollTop after each scroll
  // event or programmatic bottom pin so updateJumpLatestButton unpins only when
  // the reader actually scrolls upward, never when layout grows or the viewport
  // shrinks beneath an unchanged scrollTop (Timeline expand, Plan slide, rewrap).
  let lastStreamScrollTop = 0;
  // composerEdits gives every edit in this tab a newer number, including when
  // someone deletes text and types the same text again during a send.
  let composerEdits = 0;
  // composerDraft binds the shared text box and reply to the conversation last
  // drawn. Navigation may already have changed state.selectedTarget when it saves them.
  const composerDraft = { key: "", edit: 0 };
  // A pending send belongs to its conversation, even after navigating away.
  const sending = new Set();
  // unsavedHandles maps a project to the handle Chorus accepted from this
  // page when the browser refused to save it. The page keeps acting as that
  // handle while it stays open.
  const unsavedHandles = new Map();
  // catchUp is the independent channel action that leaves composer drafts alone.
  let catchUp;
  // requestReveal is a Catch me up request the server accepted, waiting for
  // the view that shows it: {swarm, position, place, announce}. It comes to
  // the reader only if they stayed where place records them; null otherwise.
  let requestReveal = null;
  // returnPlace is where the reader was before a jump brought a message to
  // them (a Catch me up request, or the original a reply quotes), while
  // "Back to where you were" offers it: {place, shownSig}.
  let returnPlace = null;
  // sentPost is a composer message the server accepted, waiting for the view
  // that holds it, to tell a person whose filter or search leaves it out
  // where it went: {swarm, position, to, targetSig}.
  let sentPost = null;
  // hiddenPost is an accepted post the current view does not draw, while the
  // stream's button offers it: a Catch me up request outside the filter,
  // search or window of older messages, or a sent message outside the filter
  // or search. {position, targetSig, returnFocus}.
  let hiddenPost = null;
  // scrollInputs counts the reader's own scrolling of the stream (wheel,
  // touch, scroll keys, scrollbar), so a scroll that new messages or a reveal
  // cause is never taken for the reader moving on.
  let scrollInputs = 0;

  // DeliveryUnconfirmed reports a post whose outcome the dashboard cannot
  // know: the connection failed, or the answer could not be read, so the
  // message may have been stored. Nothing resends it.
  class DeliveryUnconfirmed extends Error {
    constructor() {
      super("Couldn’t confirm delivery. Check the conversation before sending again.");
      this.name = "DeliveryUnconfirmed";
    }
  }
  // mapFollowFrame is the animation frame already asked for to bring the
  // timeline in step with the stream, so a burst of scroll events updates
  // the timeline once per frame; 0 when none is pending.
  let mapFollowFrame = 0;

  // state holds all mutable UI and long-poll state for the active browser tab.
  const state = {
    swarms: [],
    activeSwarm: "",
    view: null,
    pairedDMs: [],
    etag: "",
    connectionState: "connecting", // "live" | "connecting" | "error"
    retryCountdownSec: 0,
    userHandle: "",
    // selectedTarget:
    //   { kind: "channel", name: "#passkeys" }
    //   { kind: "dm", pairKey: "claude↔codex", a: "claude", b: "codex" }
    //   { kind: "workspace" }
    selectedTarget: null,
    // An unbound composer can suggest a recipient. Null records a cleared
    // choice, and a target keeps a selection or draft with its conversation.
    composeDestination: undefined,
    conversationFilter: "all",
    overviewGrouped: false,
    // The member filter belongs to this workspace in the current browser tab.
    memberFilter: "",
    // filterRecipient records what the member filter last did to Send to in
    // All conversations: the filter's handle, the direct message it chose
    // while Send to still shows that choice untouched (else null), and the
    // recipient that choice replaced.
    filterRecipient: null, // null | { handle, target, prior }
    selectedMessage: null, // null | { target, seq }
    planOpen: false,
    terminalHandle: "",
    mapCollapsed: false,
    mobileNavOpen: false,
    archivedChannelsOpen: false,
    departedTeamOpen: false,
    teamConversationsOpen: false,
    earlierDMsOpen: false,
    searchOpen: false,
    searchQuery: "",
    // replyTo is the message the box answers. A question from an agent to the
    // person carries question: true, its stream key, and its full text.
    replyTo: null, // null | { target, seq, sender, human, model, excerpt, question?, key?, text? }
    // handledQuestions holds the keys (see questionKey) of questions the
    // person deferred with Escape or the former "Not now" action in this tab.
    handledQuestions: new Set(),
    // handledQuestionScope is the storage key for the person and workspace loaded in the set.
    handledQuestionScope: "",
    // A confirmation or request owns a fixed set of original question positions.
    questionDismissal: null,
    // acceptedAnswers holds minimal facts ({ target, sender, seq, sentAtMs, ... })
    // for human posts the server accepted while state.view has not yet caught up,
    // without storing extra copies of message text.
    acceptedAnswers: [],
    // acceptedLeaveCalls holds the latest accepted result for each agent
    // session and channel while state.view catches up. Each entry is
    // { registration, channel, generation, request }, where request is null after a
    // withdrawal. The first fresh view replaces these results.
    acceptedLeaveCalls: [],
    awaiting: null, // null | { swarm, handle, sentKey, sentAtMs }
    pinnedToBottom: true,
    hasNewBelow: false,
    lastTailKey: "",
    pollAbort: null,
  };

  // SVG_NS is the XML namespace for inline SVG icons.
  const SVG_NS = "http://www.w3.org/2000/svg";
  // ICON_PATHS maps icon names to 24x24 stroke path definitions.
  const ICON_PATHS = {
    close: ["M18 6 6 18", "m6 6 12 12"],
    reply: ["M9 17 4 12l5-5", "M20 18v-2a4 4 0 0 0-4-4H4"],
    sun: ["M12 3v2", "M12 19v2", "M3 12h2", "M19 12h2", "m5.6 5.6 1.4 1.4", "m17 17 1.4 1.4", "m5.6 18.4 1.4-1.4", "m17 7 1.4-1.4", "M16 12a4 4 0 1 1-8 0 4 4 0 0 1 8 0"],
    moon: ["M20.9 13.3A9 9 0 0 1 10.7 3.1 9 9 0 1 0 20.9 13.3Z"],
    pin: ["M12 17v5", "M9 10.76a2 2 0 0 1-1.11 1.79l-1.78.9A2 2 0 0 0 5 15.24V16a1 1 0 0 0 1 1h12a1 1 0 0 0 1-1v-.76a2 2 0 0 0-1.11-1.79l-1.78-.9A2 2 0 0 1 15 10.76V7a1 1 0 0 1 1-1 1 1 0 0 0 1-1V4a1 1 0 0 0-1-1H8a1 1 0 0 0-1 1v1a1 1 0 0 0 1 1 1 1 0 0 1 1 1z"],
    check: ["M20 6 9 17l-5-5"],
    copy: ["M8 4H6a2 2 0 0 0-2 2v12a2 2 0 0 0 2 2h8a2 2 0 0 0 2-2v-2", "M16 4h2a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2h-6a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2Z"],
    hash: ["M4 9h16", "M4 15h16", "M10 3 8 21", "M16 3l-2 18"],
    chevronRight: ["m9 18 6-6-6-6"],
    direct: ["M20 11a8 8 0 0 1-8 8H9l-5 3 1-6a8 8 0 1 1 15-5Z", "M9 11h6"],
    team: ["M15 9a5 5 0 0 1-5 5H7l-4 2 1-4a6 6 0 1 1 11-3Z", "M17 9a6 6 0 0 1 3 9l1 4-4-2h-3a5 5 0 0 1-5-4"],
    question: ["M12 22a10 10 0 1 0 0-20 10 10 0 0 0 0 20Z", "M9.2 9a2.9 2.9 0 0 1 5.6 1c0 1.9-2.8 2.4-2.8 4", "M12 17.2h.01"],
  };

  // brandIconCache caches embedded brand icons as data: URIs so Cache-Control:
  // no-store on /ui/* never causes blank icon flashes when rebuilding sheets or popovers.
  const brandIconCache = new Map();

  // brandIconUrl returns the cached data: URI for url when preloaded, or url itself.
  function brandIconUrl(url) {
    return brandIconCache.get(url) || url;
  }

  // preloadBrandIcons fetches same-origin provider icons once into brandIconCache.
  async function preloadBrandIcons() {
    if (typeof btoa !== "function") return;
    const assets = [
      ["/ui/brands/claude.svg", "image/svg+xml"],
      ["/ui/brands/openai.svg", "image/svg+xml"],
      ["/ui/brands/gemini.png", "image/png"],
      ["/ui/brands/muse.svg", "image/svg+xml"],
    ];
    let loadedAny = false;
    await Promise.all(assets.map(async ([url, mime]) => {
      try {
        const res = await fetch(url);
        if (!res.ok || typeof res.arrayBuffer !== "function") return;
        const bytes = new Uint8Array(await res.arrayBuffer());
        if (bytes.length === 0) return;
        let binary = "";
        for (let i = 0; i < bytes.length; i++) binary += String.fromCharCode(bytes[i]);
        brandIconCache.set(url, `data:${mime};base64,${btoa(binary)}`);
        loadedAny = true;
      } catch {
        // Keep standard same-origin URL when running in synthetic unit-test harnesses.
      }
    }));
    if (loadedAny && state.view) renderAll();
  }

  // svgIcon builds an aria-hidden 24x24 SVG element for the named icon.
  function svgIcon(name, className = "icon") {
    const svg = document.createElementNS(SVG_NS, "svg");
    svg.setAttribute("viewBox", "0 0 24 24");
    svg.setAttribute("class", className);
    svg.setAttribute("aria-hidden", "true");
    for (const d of ICON_PATHS[name] || ICON_PATHS.close) {
      const p = document.createElementNS(SVG_NS, "path");
      p.setAttribute("d", d);
      svg.appendChild(p);
    }
    return svg;
  }

  // agentColorClass hashes a participant handle deterministically onto one of 8
  // theme-adapted accent classes (or agent-human for human participants).
  function agentColorClass(handle, model) {
    if (model === "human") return "agent-human";
    const h = String(handle || "").toLowerCase();
    let hash = 2166136261;
    for (let i = 0; i < h.length; i++) {
      hash ^= h.charCodeAt(i);
      hash = Math.imul(hash, 16777619);
    }
    return `agent-c${Math.abs(hash) % 8}`;
  }

  // isDarkThemeActive reports whether dark theme is active via override or OS preference.
  function isDarkThemeActive() {
    const attr = document.documentElement.dataset?.theme;
    if (attr === "dark") return true;
    if (attr === "light") return false;
    return Boolean(window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)").matches);
  }

  // declaredModel looks up the participant's declared model from explicit argument,
  // live registration, or retained message/pin history.
  function declaredModel(handle, model) {
    if (model != null && model !== "") return String(model);
    const reg = (state.view?.agents || []).find((a) => a.handle === handle || a.name === handle);
    if (reg?.model) return reg.model;
    let latestMs = -1;
    let latestModel = "";
    for (const ch of state.view?.channels || []) {
      for (const m of ch.messages || []) {
        if (m.sender === handle && m.model && m.sent_at_ms >= latestMs) {
          latestMs = m.sent_at_ms;
          latestModel = m.model;
        }
      }
      if (!latestModel && ch.pin?.sender === handle && ch.pin.model) {
        latestModel = ch.pin.model;
      }
    }
    for (const ib of state.view?.inboxes || []) {
      for (const m of ib.messages || []) {
        if (m.sender === handle && m.model && m.sent_at_ms >= latestMs) {
          latestMs = m.sent_at_ms;
          latestModel = m.model;
        }
      }
    }
    return latestModel;
  }

  // isKnownParticipant reports whether handle appears in live presence or retained messages.
  function isKnownParticipant(handle) {
    if (!handle || !state.view) return false;
    if ((state.view.agents || []).some((a) => a.handle === handle || a.name === handle)) return true;
    if ((state.view.inboxes || []).some((ib) => ib.recipient === handle || (ib.messages || []).some((m) => m.sender === handle))) return true;
    return (state.view.channels || []).some((ch) => (ch.messages || []).some((m) => m.sender === handle));
  }

  // participantKey resolves a displayed name to the key used by the profile
  // and its conversations, including messages sent before a rename.
  function participantKey(name) {
    const handle = String(name || "").replace(/^@/, "");
    const participant = [...(state.view?.agents || []), ...(state.view?.departed || [])]
      .find((agent) => agent.handle === handle || agent.name === handle);
    return participant?.handle || handle;
  }

  // resolveIdentity maps a participant handle and model string onto its provider
  // brand icon from the declared model. Handles never establish a provider.
  function resolveIdentity(handle, model, isHuman = false) {
    const raw = String(handle || "");
    const known = isKnownParticipant(raw);
    if (isHuman) {
      return { handle: raw, label: `@${raw}`, model: "human", provider: "human", iconUrl: null, avatarUrl: null, known };
    }
    const mod = declaredModel(raw, model);
    const m = mod.trim().toLowerCase();
    if (m === "human") {
      return { handle: raw, label: `@${raw}`, model: mod, provider: "human", iconUrl: null, avatarUrl: null, known };
    }
    const cloudPrefix = /^(?:arn:aws(?:-cn|-us-gov)?:bedrock:[a-z0-9-]*:[0-9]*:(?:foundation-model|inference-profile|application-inference-profile|provisioned-model)\/|projects\/[a-z0-9._-]+\/locations\/[a-z0-9._-]+\/publishers\/(?:anthropic|google|openai)\/models\/|(?:anthropic|openai|google|models|vertex_ai)[/.:])?(?:(?:us|eu|ap|apac|global)\.)?(?:(?:anthropic|openai|google)\.)?/;
    const qualifier = /^(?:none|minimal|low|medium|high|xhigh|extra[- ]high|max|ultra|[0-9]+[km](?:\s+context)?|no\s+zdr)$/;
    const stripBracket = (s) => s.replace(/\[[^[\]]+\]$/, "").trim();
    let stripped = stripBracket(m);
    const candidates = [];
    while (true) {
      const paren = /^(.*?)\s*\(([^()]+)\)$/.exec(stripped);
      if (!paren) break;
      const inner = stripBracket(paren[2].trim());
      if (/^[a-z0-9]+[-._:@][a-z0-9._:@-]+$/.test(inner)) {
        candidates.push(inner);
      }
      if (!qualifier.test(inner)) break;
      stripped = stripBracket(paren[1].trim());
    }
    candidates.unshift(stripped);
    for (const candidate of candidates) {
      const leaf = candidate.replace(cloudPrefix, "").replace(/\s+/g, "-");
      if (/^claude(?:$|[-._:@][a-z0-9._:@-]+)$/.test(leaf)) {
        const icon = brandIconUrl("/ui/brands/claude.svg");
        return { handle: raw, label: `@${raw}`, model: mod, provider: "claude", iconUrl: icon, avatarUrl: icon, known };
      }
      if (/^(?:gpt(?:$|[-._:@][a-z0-9._:@-]+)|chatgpt-[a-z0-9._:@-]+|codex(?:$|[-._:@][a-z0-9._:@-]+)|sol(?:$|[-._:@][a-z0-9._:@-]+)|o[134](?:$|-(?:mini|pro|preview|[0-9][a-z0-9._:@-]*)))$/.test(leaf)) {
        const icon = brandIconUrl("/ui/brands/openai.svg");
        return { handle: raw, label: `@${raw}`, model: mod, provider: "openai", iconUrl: icon, avatarUrl: icon, known };
      }
      if (/^gemini(?:$|[-._:@][a-z0-9._:@-]+)$/.test(leaf)) {
        const icon = brandIconUrl("/ui/brands/gemini.png");
        return { handle: raw, label: `@${raw}`, model: mod, provider: "gemini", iconUrl: icon, avatarUrl: icon, known };
      }
      if (/^(?:muse|ember)(?:$|[-._:@][a-z0-9._:@-]+)$/.test(leaf)) {
        const icon = brandIconUrl("/ui/brands/muse.svg");
        return { handle: raw, label: `@${raw}`, model: mod, provider: "muse", iconUrl: icon, avatarUrl: icon, known };
      }
    }
    return { handle: raw, label: `@${raw}`, model: mod, provider: null, iconUrl: null, avatarUrl: null, known };
  }

  // handleBadge builds an inline @handle element with its provider mark when known.
  function handleBadge(handle, model = "", extraClass = "", isHuman = false, name = displayName(state.view, handle)) {
    const raw = String(handle || "");
    const identity = resolveIdentity(raw, model, isHuman);
    const span = document.createElement("span");
    span.className = `handle-with-logo ${extraClass}`.trim();
    span.title = identity.model && identity.model !== "human" ? `@${name} · ${identity.model}` : `@${name}`;
    if (identity.iconUrl) {
      const img = document.createElement("img");
      img.className = `inline-brand-logo provider-${identity.provider}`.trim();
      img.dataset.provider = identity.provider || "";
      img.src = identity.iconUrl;
      img.alt = "";
      img.setAttribute("aria-hidden", "true");
      img.addEventListener("error", () => img.remove());
      span.appendChild(img);
    }
    span.appendChild(document.createTextNode(`@${name}`));
    return span;
  }

  // el builds dashboard elements from attributes, event listeners, and children.
  // Set textContent for labels so the browser inserts them as text directly.
  function el(tag, attrs = {}, ...children) {
    const node = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs)) {
      if (v === null || v === undefined || v === false) continue;
      if (k === "className") {
        node.className = v;
      } else if (k === "textContent") {
        node.textContent = String(v);
      } else if (k === "dataset") {
        for (const [dk, dv] of Object.entries(v)) {
          node.dataset[dk] = dv;
        }
      } else if (k.startsWith("on") && typeof v === "function") {
        node.addEventListener(k.slice(2).toLowerCase(), v);
      } else if (v === true) {
        node.setAttribute(k, "");
      } else {
        node.setAttribute(k, String(v));
      }
    }
    for (const child of children.flat()) {
      if (child === null || child === undefined || child === false) continue;
      if (typeof child === "string" || typeof child === "number") {
        node.appendChild(document.createTextNode(String(child)));
      } else if (typeof child === "object" && child instanceof Node) {
        node.appendChild(child);
      }
    }
    return node;
  }

  // isClaimedByNonHuman excludes names reserved by active or inactive agents
  // and by registered local services. An explicit leave releases the name.
  function isClaimedByNonHuman(view, handle) {
    if (!view || !handle) return false;
    const lower = handle.toLowerCase();
    return (view.agents || []).some((a) => a.handle.toLowerCase() === lower && a.model !== "human")
      || (view.departed || []).some((a) => a.gone === "expired" && a.handle.toLowerCase() === lower);
  }

  // isValidHumanCandidate reports whether handle is syntactically valid, not the
  // reserved @all broadcast token, and not claimed by a non-human participant in view.
  function isValidHumanCandidate(view, handle) {
    return HANDLE_RE.test(handle)
      && handle.toLowerCase() !== "all"
      && !isClaimedByNonHuman(view, handle);
  }

  // handleAppearsInView reports whether handle participates in or is mentioned
  // in view. A participant, sender, or inbox must match handle exactly, because
  // Sam and sam are different people; a mention in text matches in any case,
  // as Chorus delivers it.
  function handleAppearsInView(view, handle) {
    if (!view || !handle) return false;
    if ((view.agents || []).some((a) => a.handle === handle)) return true;
    for (const ch of view.channels || []) {
      for (const m of ch.messages || []) {
        if (m.sender === handle || mentionsHandle(m, handle)) return true;
      }
    }
    for (const ib of view.inboxes || []) {
      if (ib.recipient === handle) return true;
      for (const m of ib.messages || []) {
        if (m.sender === handle || mentionsHandle(m, handle)) return true;
      }
    }
    return false;
  }

  // discoverViewHumanHandle finds the single or most-recent human participant
  // in view. Handles that differ only by case count as two people.
  function discoverViewHumanHandle(view) {
    if (!view) return { count: 0, handle: "" };
    const seen = new Map();
    for (const a of view.agents || []) {
      if (a.model === "human" && isValidHumanCandidate(view, a.handle)) {
        seen.set(a.handle, { handle: a.handle, ts: (a.last_seen_unix || 0) * 1000 });
      }
    }
    for (const ch of view.channels || []) {
      for (const m of ch.messages || []) {
        if (m.human === true && isValidHumanCandidate(view, m.sender)) {
          const prev = seen.get(m.sender);
          if (!prev || (m.sent_at_ms || 0) >= prev.ts) {
            seen.set(m.sender, { handle: m.sender, ts: m.sent_at_ms || 0 });
          }
        }
      }
    }
    for (const ib of view.inboxes || []) {
      for (const m of ib.messages || []) {
        if (m.human === true && isValidHumanCandidate(view, m.sender)) {
          const prev = seen.get(m.sender);
          if (!prev || (m.sent_at_ms || 0) >= prev.ts) {
            seen.set(m.sender, { handle: m.sender, ts: m.sent_at_ms || 0 });
          }
        }
      }
    }
    let best = null;
    for (const entry of seen.values()) {
      if (!best || entry.ts > best.ts) best = entry;
    }
    return { count: seen.size, handle: best ? best.handle : "" };
  }

  // shortHash6 computes a deterministic 6-character base-36 FNV-1a hash of text.
  function shortHash6(text) {
    const raw = String(text || "");
    let h = 2166136261;
    for (let i = 0; i < raw.length; i++) {
      h ^= raw.charCodeAt(i);
      h = Math.imul(h, 16777619);
    }
    return (h >>> 0).toString(36).padStart(6, "0").slice(0, 6);
  }

  // scopedHumanHandle derives a workspace-scoped fallback handle ("you-<swarm>")
  // within 32 characters, hashing >28-character workspace names so shared prefixes
  // never collide.
  function scopedHumanHandle(swarm) {
    const raw = String(swarm || "local");
    const cleaned = raw
      .replace(/[^a-zA-Z0-9_-]+/g, "-")
      .replace(/^-+|-+$/g, "") || "local";
    if (cleaned.length <= 28) {
      return `you-${cleaned}`;
    }
    const prefix = cleaned.slice(0, 21).replace(/-+$/, "") || "local";
    return `you-${prefix}-${shortHash6(raw)}`;
  }

  // suffixedHumanHandle appends "-<index>" within the 32-character handle limit.
  function suffixedHumanHandle(base, index) {
    const suffix = `-${index}`;
    const head = String(base || "you").slice(0, Math.max(1, 32 - suffix.length)).replace(/-+$/, "") || "you";
    return `${head}${suffix}`;
  }

  // resolvePersonHandle derives the local person's handle automatically for
  // (view, swarm) without requiring a handle-picker bar in the UI.
  function resolvePersonHandle(view = state.view, swarm = state.activeSwarm) {
    const clean = (v) => String(v || "").trim().replace(/^@/, "");
    const unsaved = (swarm && unsavedHandles.get(swarm)) || "";
    if (isValidHumanCandidate(view, unsaved)) return unsaved;
    const savedSwarm = swarm ? clean(localStorage.getItem(`chorus_handle:${swarm}`)) : "";
    if (isValidHumanCandidate(view, savedSwarm)) {
      return savedSwarm;
    }
    const savedGlobal = clean(state.userHandle || localStorage.getItem("chorus_handle"));
    const discovered = discoverViewHumanHandle(view);
    if (isValidHumanCandidate(view, savedGlobal)) {
      if (!view || discovered.count !== 1 || handleAppearsInView(view, savedGlobal)) {
        return savedGlobal;
      }
    }
    if (discovered.handle) {
      return discovered.handle;
    }
    const scopedBase = scopedHumanHandle(swarm);
    const fallbacks = [
      "you",
      "person",
      scopedBase,
      ...Array.from({ length: 8 }, (_, i) => suffixedHumanHandle(scopedBase, i + 2)),
    ];
    for (const candidate of fallbacks) {
      if (isValidHumanCandidate(view, candidate)) return candidate;
    }
    return "";
  }

  // currentUserHandle returns the active human handle for composer sending and mentions.
  function currentUserHandle() {
    return resolvePersonHandle(state.view, state.activeSwarm);
  }

  // effectivePersonHandle returns currentUserHandle() when unclaimed by non-human agents.
  function effectivePersonHandle() {
    const h = resolvePersonHandle(state.view, state.activeSwarm);
    return isValidHumanCandidate(state.view, h) ? h : "";
  }

  // buildPairedDMs merges directional @recipient inboxes into bidirectional
  // conversation pairs sorted chronologically.
  function buildPairedDMs(inboxes) {
    const pairMap = new Map();
    const inboxByRecipient = new Map();
    for (const ib of inboxes || []) {
      inboxByRecipient.set(ib.recipient, ib);
    }

    for (const ib of inboxes || []) {
      const recipient = ib.recipient;
      for (const m of ib.messages || []) {
        const sender = m.sender;
        const [a, b] = sender <= recipient ? [sender, recipient] : [recipient, sender];
        const pairKey = `${a}↔${b}`;
        let pair = pairMap.get(pairKey);
        if (!pair) {
          pair = {
            pairKey,
            a,
            b,
            messages: [],
          };
          pairMap.set(pairKey, pair);
        }
        pair.messages.push({
          ...m,
          recipient,
          target: `@${recipient}`,
          coord: `@${recipient}#${m.seq}`,
        });
      }
    }

    const pairs = Array.from(pairMap.values());
    for (const pair of pairs) {
      pair.messages.sort((x, y) => {
        if (x.recipient === y.recipient && x.seq !== y.seq) return x.seq - y.seq;
        if (x.sent_at_ms !== y.sent_at_ms) return x.sent_at_ms - y.sent_at_ms;
        if (x.seq !== y.seq) return x.seq - y.seq;
        return compareHandles(x.recipient, y.recipient);
      });
      pair.inboxA = inboxByRecipient.get(pair.a) || null;
      pair.inboxB = inboxByRecipient.get(pair.b) || null;
    }
    // Every pair contains at least one message. Break timestamp ties by the
    // pair name in numeric handle order so a refresh cannot reshuffle simultaneous posts.
    pairs.sort((x, y) => y.messages.at(-1).sent_at_ms - x.messages.at(-1).sent_at_ms
      || compareHandles(x.pairKey, y.pairKey));
    return pairs;
  }

  // matchesSearch reports whether message matches the active text/sender search query.
  function matchesSearch(target, message, query) {
    if (!query) return true;
    return `${target} @${message.sender} #${message.seq} ${message.text}`
      .toLowerCase()
      .includes(String(query).toLowerCase());
  }

  // readHashState parses validated swarm and target parameters from location.hash.
  function readHashState() {
    const params = new URLSearchParams(window.location.hash.replace(/^#/, ""));
    const rawSwarm = params.get("swarm") || "";
    const rawTarget = params.get("target") || "";
    return {
      swarm: SWARM_HASH_RE.test(rawSwarm) ? rawSwarm : "",
      target: TARGET_HASH_RE.test(rawTarget) || rawTarget === "conversations" ? rawTarget : "",
      filter: Object.hasOwn(conversationFilters, params.get("filter")) ? params.get("filter") : "all",
    };
  }

  // hashForTarget formats a canonical location.hash for swarm and target.
  function hashForTarget(swarm, target, filter = "all") {
    const params = new URLSearchParams();
    if (swarm) params.set("swarm", swarm);
    if (target?.kind === "channel") params.set("target", target.name);
    else if (target?.kind === "dm") params.set("target", `dm:${target.pairKey}`);
    else if (target?.kind === "conversations") {
      params.set("target", "conversations");
      if (filter !== "all") params.set("filter", filter);
    }
    return params.toString() ? `#${params.toString()}` : "";
  }

  // writeHashState synchronizes location.hash with activeSwarm and selectedTarget.
  function writeHashState() {
    const nextHash = hashForTarget(state.activeSwarm, state.selectedTarget, state.conversationFilter);
    if (nextHash && window.location.hash !== nextHash) {
      history.replaceState(null, "", nextHash);
    }
  }

  // pairForHandles returns a canonical sorted DM target descriptor for h1 and h2.
  function pairForHandles(h1, h2) {
    const [a, b] = h1 <= h2 ? [h1, h2] : [h2, h1];
    return { kind: "dm", pairKey: `${a}↔${b}`, a, b };
  }

  // dmPeer returns the other participant's address when handle takes part in
  // the conversation, and "" when it does not. Only the exact spelling takes
  // part: as sam, the peer in Sam ↔ sam is Sam, and Sam ↔ codex is not sam's
  // conversation.
  function dmPeer({ a, b }, handle) {
    if (a === handle) return b;
    if (b === handle) return a;
    return "";
  }

  // isPeerOnlyDM reports whether target is a direct conversation between two
  // other participants, which the person can read but not write to.
  function isPeerOnlyDM(target) {
    return target?.kind === "dm" && !dmPeer(target, currentUserHandle());
  }

  // The overview and its timeline use the same audience for every thread.
  function conversationGroup(target, handle) {
    if (target.kind === "channel") return "channels";
    return dmPeer(target, handle) ? "mine" : "team";
  }

  // hasProjectHome reports whether the project has its home, All
  // conversations: a feed of two or more conversations. With fewer, the feed
  // would repeat the only conversation, so that conversation is the home.
  function hasProjectHome(channels, pairedDMs) {
    return channels.length + pairedDMs.length >= 2;
  }

  // foldedChannel returns the project's only channel while All conversations
  // stands in for it: the sidebar lists no Channels section, the home row
  // carries the channel's alerts, the home header offers its Plan, and Add
  // agent adds to it from All conversations and from direct messages. A
  // first post's channel, not created yet, keeps the list.
  function foldedChannel() {
    const channels = navigationChannels();
    const created = state.view?.channels || [];
    return channels.length === 1 && created.length === 1 && hasProjectHome(channels, state.pairedDMs)
      ? created[0] : null;
  }

  // Direct links always win. A bare project opens its home, All
  // conversations, and otherwise its only conversation. A pending question
  // does not choose the landing: the header's question control opens it.
  function resolveTarget(hashTarget, channels, pairedDMs) {
    if (hashTarget === "conversations" && (channels.length || pairedDMs.length)) {
      state.conversationFilter = readHashState().filter;
      return { kind: "conversations" };
    }
    if (hashTarget?.startsWith("dm:")) {
      const pairKey = hashTarget.slice(3);
      const found = pairedDMs.find((p) => p.pairKey === pairKey);
      if (found) return { kind: "dm", pairKey: found.pairKey, a: found.a, b: found.b };
      const parts = pairKey.split("↔");
      if (parts.length === 2 && parts[0] && parts[1]) {
        return pairForHandles(parts[0], parts[1]);
      }
    }
    if (hashTarget?.startsWith("@")) {
      const peer = hashTarget.slice(1);
      const me = currentUserHandle() || "you";
      return pairForHandles(me, peer);
    }
    if (hashTarget?.startsWith("#") && (channels.some((c) => c.name === hashTarget)
      || state.view?.channels.some((c) => c.name === hashTarget))) {
      return { kind: "channel", name: hashTarget };
    }

    if (hasProjectHome(channels, pairedDMs)) {
      state.conversationFilter = "all";
      return { kind: "conversations" };
    }
    if (channels.length > 0) return { kind: "channel", name: channels[0].name };
    if (pairedDMs.length > 0) {
      const p = pairedDMs[0];
      return { kind: "dm", pairKey: p.pairKey, a: p.a, b: p.b };
    }
    const archive = archivedChannels()[0];
    return archive ? { kind: "channel", name: archive.name } : { kind: "workspace" };
  }

  // latestMsgMs returns the sent_at_ms timestamp of the newest message in messages.
  function latestMsgMs(messages) {
    if (!messages || messages.length === 0) return 0;
    return messages.at(-1)?.sent_at_ms || 0;
  }

  // A workspace can start without a channel. The channel its first post will
  // create stays reachable while the person has it open or has text for it,
  // also when an agent creates a different channel or a direct message
  // arrives first. It is a navigation choice only, with no messages or
  // timeline, and it is marked as a draft only while it holds text.
  function navigationChannels() {
    const channels = activeChannels(state.view);
    if (!state.view) return channels;
    const name = workspaceChannel();
    if (channels.some((channel) => channel.name === name)) return channels;
    const key = `chorus_draft:${targetSigFor(state.activeSwarm, { kind: "channel", name })}`;
    const text = composerDraft.key === key
      ? document.getElementById("send-text").value : readComposerDraft(key)?.text;
    const open = state.selectedTarget?.kind === "channel" && state.selectedTarget.name === name;
    return text || open ? [{ name, draft: Boolean(text) }, ...channels] : channels;
  }

  // archivedChannels keeps retained history reachable without adding it to All conversations.
  function archivedChannels() {
    return (state.view?.channels || []).filter((channel) => channel.lifecycle?.kind === "archived")
      .sort((a, b) => b.lifecycle.value.archived_at_ms - a.lifecycle.value.archived_at_ms || a.name.localeCompare(b.name));
  }

  // reconcileSelectedTarget preserves a valid user-chosen conversation across
  // live polls, or selects the highest-priority target on initial load.
  function reconcileSelectedTarget(view, pairedDMs) {
    if (!view) return;
    const channels = navigationChannels();
    const hashTarget = readHashState().target;

    if (channels[0]?.draft && (state.selectedTarget?.kind === "workspace" || (!state.selectedTarget && !hashTarget))) {
      state.selectedTarget = { kind: "channel", name: channels[0].name };
      writeHashState();
    }
    if (state.selectedTarget) {
      if (state.selectedTarget.kind === "conversations" && (channels.length || pairedDMs.length)) {
        if (!window.ChorusStream.planChannel(state)?.pin) state.planOpen = false;
        return;
      }
      if (state.selectedTarget.kind === "channel") {
        const activeCh = channels.find((c) => c.name === state.selectedTarget.name)
          || view.channels.find((c) => c.name === state.selectedTarget.name);
        if (activeCh) {
          if (!activeCh.pin) state.planOpen = false;
          return;
        }
      }
      if (state.selectedTarget.kind === "dm") {
        // Keep an explicitly selected DM conversation even before its first message is sent.
        return;
      }
    }
    const opening = !state.selectedTarget;
    state.selectedTarget = resolveTarget(hashTarget, channels, pairedDMs);
    if (opening && state.selectedTarget.kind === "conversations") {
      restoreOverviewDraft();
    }
    const selectedCh = state.selectedTarget.kind === "channel"
      ? view.channels.find((c) => c.name === state.selectedTarget.name)
      : null;
    if (!selectedCh?.pin) {
      state.planOpen = false;
    }
    writeHashState();
  }

  // readComposerDraft loads an unsent message from this tab, including on reload.
  function readComposerDraft(key) {
    try {
      return JSON.parse(sessionStorage.getItem(key));
    } catch {
      return null;
    }
  }

  // saveComposerDraft keeps unsent messages in the browser tab. Storage being
  // unavailable must not prevent editing or sending the visible draft.
  function saveComposerDraft(key, draft) {
    if (!key) return;
    try {
      if (draft?.text || draft?.reply) sessionStorage.setItem(key, JSON.stringify(draft));
      else sessionStorage.removeItem(key);
    } catch {
      // The box remains usable with storage blocked or full.
    }
  }

  // currentComposerDraft captures the text, reply and edit that a send can clear.
  function currentComposerDraft(textarea) {
    const error = document.getElementById("composer-feedback").textContent;
    return { text: textarea.value, reply: state.replyTo, edit: composerDraft.edit, error };
  }

  // restoreOverviewDraft opens the draft that was visible in this history
  // entry. The existing draft key owns its text and reply; the destination
  // still passes the normal composer reconciliation before it can take posts.
  function restoreOverviewDraft() {
    const saved = history.state?.overviewDraft;
    const viewer = currentUserHandle();
    if (!saved || !viewer || saved.swarm !== state.activeSwarm || saved.viewer !== viewer) return;
    const { address } = saved;
    if (typeof address !== "string" || !TARGET_HASH_RE.test(address)) return;
    let target;
    if (address.startsWith("#")) target = { kind: "channel", name: address };
    else if (address.startsWith("@") && address !== `@${viewer}` && address.toLowerCase() !== "@all") {
      target = pairForHandles(viewer, address.slice(1));
    } else return;
    const draft = readComposerDraft(`chorus_draft:${targetSigFor(state.activeSwarm, target)}`);
    if (draft?.text || draft?.reply) state.composeDestination = target;
  }

  // rememberOverviewDraft records only the visible unsent draft's address in
  // the browser entry. The next edit switches it or removes it, and opening a
  // separate conversation replaces the entry through writeHashState.
  function rememberOverviewDraft(hasDraft) {
    const swarm = state.activeSwarm;
    if (state.view?.swarm !== swarm) return;
    const previous = history.state?.overviewDraft;
    const address = hasDraft && state.selectedTarget?.kind === "conversations" ? composerTarget() : "";
    const viewer = address && currentUserHandle();
    if (viewer && previous?.swarm === swarm && previous.viewer === viewer && previous.address === address) return;
    if (!viewer && !previous) return;
    try {
      history.replaceState(viewer ? { overviewDraft: { swarm, viewer, address } } : null, "");
    } catch {
      // The draft stays usable if the browser refuses to update the entry.
    }
  }

  // saveVisibleComposerDraft remembers where the tab was editing without
  // giving writes to other drafts control of its current recipient.
  function saveVisibleComposerDraft(textarea) {
    const draft = currentComposerDraft(textarea);
    saveComposerDraft(composerDraft.key, draft);
    rememberOverviewDraft(Boolean(composerDraft.key && (draft.text || draft.reply)));
    return draft;
  }

  // sendtoMenu holds transient open/filter/highlight state for #sendto-popover,
  // tracking the highlighted option by its canonical address ("#channel" or
  // "@handle") and freezing renderedItems so keyboard Enter always matches the
  // options currently painted in #sendto-list.
  const sendtoMenu = { open: false, query: "", activeAddress: "", renderedItems: [] };

  // effectiveComposeTarget keeps opening, drafting, and sending addressed to
  // the same place. Only an unbound All conversations box suggests a lead.
  function effectiveComposeTarget() {
    const sel = state.selectedTarget;
    if (sel?.kind === "conversations") {
      if (state.overviewGrouped) return null;
      return state.composeDestination === undefined ? suggestedComposeDestination() : state.composeDestination;
    }
    if (sel?.kind === "workspace") {
      return { kind: "channel", name: workspaceChannel() };
    }
    return sel;
  }

  // suggestedComposeDestination uses the same lead as Catch me up when the
  // project's one-channel home can address that subscribed agent directly.
  function suggestedComposeDestination() {
    const channel = foldedChannel();
    if (channel?.lifecycle.kind !== "open") return null;
    const lead = window.ChorusCatchUp.leadOf(state.view, channel);
    const me = currentUserHandle();
    return me && lead && lead.handle !== me && hasDeclaredAgentModel(lead.model)
      ? pairForHandles(me, lead.handle)
      : null;
  }

  // keepDraftDestination binds a suggested recipient when its draft becomes
  // visible, so a roster or pin change can only update an unbound box.
  function keepDraftDestination(target) {
    if (target && state.selectedTarget?.kind === "conversations" && state.composeDestination === undefined) {
      state.composeDestination = target;
    }
  }

  // reconcileComposeDestination clears any multi-conversation recipient whose
  // channel disappeared or stopped taking posts, or whose DM pair does not
  // include the current viewer. It returns the name of a channel it let go
  // because the channel stopped taking posts, so the composer can say where
  // the unsent text stayed: in that channel's own draft, never moved to
  // another recipient.
  function reconcileComposeDestination() {
    const dest = state.composeDestination;
    if (!dest || !state.view) return "";
    if (state.selectedTarget?.kind !== "conversations" || state.overviewGrouped) {
      state.composeDestination = undefined;
      return "";
    }
    if (dest.kind === "channel") {
      // The view's phase comes first: an archived channel also leaves the
      // navigation list, and the person still needs to hear where the text
      // stayed.
      if (!channelTakesPosts(dest.name)) {
        state.composeDestination = null;
        return dest.name;
      }
      const channels = navigationChannels();
      const valid = channels.some((c) => c.name === dest.name)
        || (channels.length === 0 && dest.name === workspaceChannel());
      if (!valid) state.composeDestination = null;
      return "";
    }
    if (dest.kind === "dm") {
      const me = currentUserHandle();
      const peer = me ? dmPeer(dest, me) : "";
      if (!peer) state.composeDestination = null;
      return "";
    }
    state.composeDestination = null;
    return "";
  }

  // A missing model identifies no recipient type. Local people and services
  // can receive direct messages but are both outside the agent-only wording.
  function hasDeclaredAgentModel(model) {
    const name = (model || "").trim().toLowerCase();
    return Boolean(name && name !== "human" && name !== "service");
  }

  // followMemberFilter lets a new member filter in All conversations address
  // its agent in Send to, as a choice the person can change. It acts only
  // when the filter changes, while the box holds nothing the person wrote,
  // for an agent Send to already offers, so a roster update never picks a
  // recipient, and in a view that would show the message. Clearing or
  // switching the filter gives back the recipient the choice replaced while
  // Send to still shows it with nothing written; anything the person chose or
  // wrote stays where it is. Text never moves: each recipient keeps its own
  // draft.
  function followMemberFilter() {
    const record = state.filterRecipient;
    const dest = state.composeDestination;
    if (record?.target && !isSameTarget(dest, record.target)) record.target = null;
    const feed = Boolean(state.view) && state.selectedTarget?.kind === "conversations" && !state.overviewGrouped;
    const handle = feed ? state.memberFilter : "";
    if ((record?.handle || "") === handle) return;
    const untouched = !document.getElementById("send-text").value.trim() && !state.replyTo;
    const owned = untouched && Boolean(record?.target);
    const prior = owned ? record.prior : dest;
    const viewer = currentUserHandle() || "you";
    const peer = untouched && handle && viewShowsDMsTo(state, handle, viewer) &&
      sendtoCandidates().some((item) => item.address === `@${handle}`)
      ? pairForHandles(viewer, handle) : null;
    if (peer) state.composeDestination = peer;
    else if (owned) state.composeDestination = prior;
    state.filterRecipient = handle ? { handle, target: peer, prior: peer ? prior : null } : null;
  }

  // sendtoCandidates returns the channels and writable 1-on-1 DM recipients
  // offered by the Send to listbox in multi-conversation feed views.
  function sendtoCandidates() {
    if (!state.view) return [];
    const me = currentUserHandle() || "you";
    const channels = navigationChannels();
    const writable = channels.filter((ch) => channelTakesPosts(ch.name));
    const channelEntries = (writable.length > 0 ? writable : [{ name: workspaceChannel() }]).map((ch) => ({
      target: { kind: "channel", name: ch.name },
      address: ch.name,
      kindLabel: "Channel",
      note: ch.topic || "",
    }));
    const seenHandles = new Set();
    const dmHandles = [];
    for (const agent of state.view.agents || []) {
      if (agent.handle === me || agent.handle.toLowerCase() === "all" || seenHandles.has(agent.handle)) continue;
      seenHandles.add(agent.handle);
      dmHandles.push({ handle: agent.handle, name: displayName(state.view, agent.handle), present: true, role: agent.role || "", model: agent.model });
    }
    const departed = new Map((state.view.departed || []).map((agent) => [agent.handle, agent]));
    for (const pair of state.pairedDMs || []) {
      const peer = dmPeer(pair, me);
      if (!peer || peer === me || seenHandles.has(peer)) continue;
      seenHandles.add(peer);
      const former = departed.get(peer);
      dmHandles.push({ handle: peer, name: displayName(state.view, peer), present: false, role: "", model: former?.model });
    }
    dmHandles.sort((a, b) => Number(b.present) - Number(a.present) || compareHandles(a.name, b.name));
    const dmEntries = dmHandles.map((entry) => ({
      target: pairForHandles(me, entry.handle),
      address: `@${entry.handle}`,
      label: `@${entry.name}`,
      kindLabel: "Direct message",
      note: entry.role,
      knownAgent: hasDeclaredAgentModel(entry.model),
    }));
    return [...channelEntries, ...dmEntries];
  }

  // filteredSendtoCandidates narrows sendtoCandidates by sendtoMenu.query.
  function filteredSendtoCandidates(all) {
    const query = sendtoMenu.query.trim().toLowerCase();
    if (!query) return all;
    return all.filter((item) =>
      `${item.address} ${item.label || ""} ${item.kindLabel} ${item.note}`.toLowerCase().includes(query)
    );
  }

  // syncReplyTargetRows updates .is-reply-target across mounted stream rows
  // immediately when a reply binding is attached, switched, or cleared.
  function syncReplyTargetRows() {
    const streamEl = document.getElementById("message-stream");
    if (!streamEl) return;
    const reply = state.replyTo;
    const wanted = reply ? `${reply.source || reply.target}:${reply.seq}` : "";
    for (const row of streamEl.children || []) {
      if (row.dataset?.messageKey) {
        row.classList?.toggle("is-reply-target", row.dataset.messageKey === wanted);
      }
    }
  }

  // closeSendToPopover hides #sendto-popover and optionally returns focus to #btn-sendto-trigger.
  function closeSendToPopover(restoreFocus = false) {
    if (!sendtoMenu.open) return;
    sendtoMenu.open = false;
    sendtoMenu.query = "";
    sendtoMenu.activeAddress = "";
    sendtoMenu.renderedItems = [];
    const filterInput = document.getElementById("sendto-filter");
    if (filterInput) {
      filterInput.value = "";
      filterInput.setAttribute("aria-expanded", "false");
      filterInput.removeAttribute("aria-activedescendant");
    }
    const popover = document.getElementById("sendto-popover");
    if (popover) popover.hidden = true;
    const trigger = document.getElementById("btn-sendto-trigger");
    if (trigger) {
      trigger.setAttribute("aria-expanded", "false");
      if (restoreFocus) trigger.focus({ preventScroll: true });
    }
  }

  // selectComposeDestination binds targetObj as the explicit recipient in All,
  // swaps strictly to targetObj's own saved draft without transferring text,
  // and focuses #send-text on keyboard/mouse activation.
  function selectComposeDestination(targetObj, { viaTouch = false } = {}) {
    closeSendToPopover(false);
    state.composeDestination = targetObj;
    syncComposerDraft();
    syncComposerUI();
    syncReplyTargetRows();
    window.ChorusMention?.refresh(true);
    const textarea = document.getElementById("send-text");
    if (!viaTouch && textarea && !textarea.disabled) {
      textarea.focus({ preventScroll: true });
    }
  }

  // revealActiveSendToOption adjusts #sendto-list.scrollTop directly so the
  // active keyboard option stays within the bounded listbox scroller without
  // ever scrolling #message-stream or ancestor containers.
  function revealActiveSendToOption(list, activeEl) {
    if (!list || !activeEl) return;
    const listRect = list.getBoundingClientRect();
    const optRect = activeEl.getBoundingClientRect();
    if (listRect.height <= 0 || optRect.height <= 0) return;
    if (optRect.top < listRect.top) {
      list.scrollTop = Math.max(0, list.scrollTop - (listRect.top - optRect.top));
    } else if (optRect.bottom > listRect.bottom) {
      list.scrollTop += optRect.bottom - listRect.bottom;
    }
  }

  // renderSendToControls updates #composer-sendto, #btn-sendto-trigger,
  // #btn-sendto-clear, and the open #sendto-list options.
  function renderSendToControls(inConversationsFeed, { revealActive = false } = {}) {
    const bar = document.getElementById("composer-sendto");
    const trigger = document.getElementById("btn-sendto-trigger");
    const clearBtn = document.getElementById("btn-sendto-clear");
    const popover = document.getElementById("sendto-popover");
    const list = document.getElementById("sendto-list");
    const filterInput = document.getElementById("sendto-filter");
    if (!bar || !trigger || !clearBtn || !popover || !list) return;

    if (!inConversationsFeed) {
      if (sendtoMenu.open) closeSendToPopover(false);
      bar.hidden = true;
      return;
    }
    bar.hidden = false;
    const dest = effectiveComposeTarget();
    const leadTarget = state.composeDestination === undefined ? dest : suggestedComposeDestination();
    const me = currentUserHandle();
    const isChannel = dest?.kind === "channel";
    const peer = dest?.kind === "dm" ? dmPeer(dest, me) : "";
    const hasDest = Boolean(isChannel || peer);
    const candidates = sendtoCandidates();
    const direct = candidates.filter((item) => item.target.kind === "dm");
    const agentOnly = direct.length > 0 && direct.every((item) => item.knownAgent);
    const choose = agentOnly ? "Choose a channel or agent" : "Choose a recipient";
    const filter = agentOnly ? "Filter channels or agents" : "Filter recipients";

    trigger.classList.toggle("is-selected", hasDest);
    trigger.classList.toggle("is-dm", Boolean(peer));
    trigger.setAttribute("aria-expanded", String(sendtoMenu.open));
    if (filterInput) {
      filterInput.setAttribute("role", "combobox");
      filterInput.setAttribute("aria-autocomplete", "list");
      filterInput.setAttribute("aria-controls", "sendto-list");
      filterInput.setAttribute("aria-expanded", String(sendtoMenu.open));
      filterInput.setAttribute("aria-label", filter);
      filterInput.placeholder = `${filter}…`;
    }
    list.setAttribute("aria-label", choose);
    if (!hasDest) {
      trigger.replaceChildren(
        el("span", { className: "sendto-trigger-placeholder" }, `${choose}…`),
        svgIcon("chevronRight", "icon icon-xs sendto-trigger-chevron"),
      );
      trigger.title = choose;
      trigger.setAttribute("aria-label", choose);
    } else {
      const address = isChannel ? dest.name : `@${displayName(state.view, peer)}`;
      const kindLabel = isChannel ? "Channel" : "Direct message";
      const isLead = isSameTarget(dest, leadTarget);
      const triggerNodes = [];
      if (!isChannel) triggerNodes.push(svgIcon("direct", "icon icon-xs sendto-trigger-icon"));
      triggerNodes.push(el("span", { className: "sendto-trigger-address", textContent: address }));
      if (isLead) triggerNodes.push(el("span", { className: "sendto-lead" }, "Lead"));
      triggerNodes.push(
        el("span", { className: "sendto-trigger-kind" }, ` · ${kindLabel}`),
        svgIcon("chevronRight", "icon icon-xs sendto-trigger-chevron"),
      );
      trigger.replaceChildren(...triggerNodes);
      trigger.title = `${address} · ${kindLabel}${isLead ? " · Project lead" : ""}`;
      trigger.setAttribute("aria-label", trigger.title);
    }
    clearBtn.hidden = !hasDest;

    popover.hidden = !sendtoMenu.open;
    if (!sendtoMenu.open) {
      sendtoMenu.renderedItems = [];
      filterInput?.removeAttribute("aria-activedescendant");
      if (list.childNodes.length) list.replaceChildren();
      return;
    }

    const prevScrollTop = list.scrollTop || 0;
    const items = filteredSendtoCandidates(candidates);
    sendtoMenu.renderedItems = items;
    if (sendtoMenu.activeAddress && !items.some((item) => item.address === sendtoMenu.activeAddress)) {
      // Do not silently retarget keyboard Enter to a different recipient when
      // the highlighted channel or participant disappears on a live refresh.
      sendtoMenu.activeAddress = "";
    }
    const activeIdx = sendtoMenu.activeAddress
      ? items.findIndex((item) => item.address === sendtoMenu.activeAddress)
      : -1;
    if (filterInput) {
      if (activeIdx >= 0) filterInput.setAttribute("aria-activedescendant", `sendto-opt-${activeIdx}`);
      else filterInput.removeAttribute("aria-activedescendant");
    }
    if (items.length === 0) {
      list.scrollTop = 0;
      const empty = agentOnly ? "No matching channels or agents" : "No matching recipients";
      list.replaceChildren(el("li", { className: "sendto-empty" }, empty));
      return;
    }
    list.replaceChildren(...items.map((item, idx) => {
      const draftKey = `chorus_draft:${targetSigFor(state.activeSwarm, item.target)}`;
      const hasDraft = Boolean(readComposerDraft(draftKey)?.text);
      const active = idx === activeIdx;
      const selected = isSameTarget(dest, item.target);
      const isLead = isSameTarget(leadTarget, item.target);
      return el("li", {
        role: "option",
        id: `sendto-opt-${idx}`,
        className: `sendto-option${active ? " is-active" : ""}${selected ? " is-chosen" : ""}`,
        dataset: { sendtoTarget: item.address },
        "aria-selected": String(active),
        "aria-label": `${item.label || item.address} · ${item.kindLabel}${isLead ? " · Project lead" : ""}${hasDraft ? " · Draft" : ""}`,
        onPointerMove: (ev) => {
          if (ev?.pointerType === "touch" || sendtoMenu.activeAddress === item.address) return;
          sendtoMenu.activeAddress = item.address;
          filterInput?.setAttribute("aria-activedescendant", `sendto-opt-${idx}`);
          for (const [i, child] of [...list.children].entries()) {
            child.classList.toggle("is-active", i === idx);
            child.setAttribute("aria-selected", String(i === idx));
          }
        },
        onClick: (ev) => selectComposeDestination(item.target, { viaTouch: isTouchActivation(ev) }),
      },
      item.target.kind === "channel" ? null : svgIcon("direct", "icon icon-xs sendto-option-icon"),
      el("span", { className: "sendto-option-address" }, item.label || item.address,
        isLead ? el("span", { className: "sendto-lead" }, "Lead") : null),
      hasDraft ? el("span", { className: "sendto-option-draft" }, "Draft") : null,
      el("span", { className: "sendto-option-kind" }, item.kindLabel));
    }));
    if (revealActive) {
      if (activeIdx >= 0) revealActiveSendToOption(list, list.children[activeIdx]);
    } else if (prevScrollTop > 0) {
      list.scrollTop = prevScrollTop;
    }
  }

  // findReplyMessage returns the retained message for the current reply. A
  // recreated channel may reuse message numbers, so match the sender and time.
  function findReplyMessage(reply) {
    const selected = effectiveComposeTarget();
    let source = "";
    if (selected?.kind === "channel" && reply.target === selected.name) {
      source = selected.name;
    } else if (selected?.kind === "dm") {
      const me = currentUserHandle();
      const peer = dmPeer(selected, me);
      if (peer && reply.target === `@${peer}`) source = reply.source || `@${me}`;
    }
    const message = findViewMessage(state.view, source, reply.seq);
    if (!message || message.sender !== reply.sender || message.sent_at_ms !== reply.sentAtMs) return null;
    if (reply.position && positionKey(message.position) !== positionKey(reply.position)) return null;
    return message;
  }

  // syncComposerDraft saves the departing conversation's box and restores the
  // destination before the question dock decides whether the box is empty.
  function syncComposerDraft() {
    const textarea = document.getElementById("send-text");
    const target = effectiveComposeTarget();
    const key = state.view && target && !isPeerOnlyDM(target)
      ? `chorus_draft:${targetSigFor(state.activeSwarm, target)}` : "";
    if (key !== composerDraft.key) {
      saveComposerDraft(composerDraft.key, currentComposerDraft(textarea));
      const draft = key ? readComposerDraft(key) : null;
      composerDraft.key = key;
      composerDraft.edit = draft?.edit || 0;
      composerEdits = Math.max(composerEdits, composerDraft.edit);
      textarea.value = draft?.text || "";
      state.replyTo = draft?.reply || null;
      if (textarea.value || state.replyTo) keepDraftDestination(target);
      setComposerFeedback(draft?.error || "");
      for (const link of document.getElementById("send-failures").children) {
        if (link.dataset.draft === key) link.remove();
      }
      updateTextareaHeight(textarea);
      updateCharCounter(textarea);
    }
    textarea.disabled = !key;
    if (state.replyTo && !state.replyTo.position && !findReplyMessage(state.replyTo)) state.replyTo = null;
    rememberOverviewDraft(Boolean(key && (textarea.value || state.replyTo)));
  }

  // composerTarget derives the concrete destination ("#channel" or "@agent")
  // from the active reply or chosen conversation.
  function composerTarget() {
    const sel = effectiveComposeTarget();
    if (!sel) return "";
    if (state.replyTo?.target) {
      if (sel.kind === "channel" && sel.name === state.replyTo.target) return state.replyTo.target;
      if (sel.kind === "dm" && `@${dmPeer(sel, currentUserHandle())}` === state.replyTo.target) {
        return state.replyTo.target;
      }
    }
    if (sel.kind === "channel") {
      return sel.name;
    }
    if (sel.kind === "dm") {
      const peer = dmPeer(sel, currentUserHandle());
      return peer ? `@${peer}` : "";
    }
    return "";
  }

  // workspaceChannel is where the workspace composer posts before a
  // conversation is selected, including the first post that creates a channel.
  function workspaceChannel() {
    return /^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$/.test(state.activeSwarm) ? `#${state.activeSwarm}` : "#general";
  }

  // updateSendButtonState disables #btn-send whenever no workspace is active,
  // #send-text contains only whitespace, or the destination channel has
  // stopped taking posts.
  function updateSendButtonState() {
    const sendBtn = document.getElementById("btn-send");
    const textInput = document.getElementById("send-text");
    if (!sendBtn) return;
    const hasText = Boolean(textInput && (textInput.value || "").trim().length > 0);
    const to = composerTarget();
    sendBtn.disabled = !state.activeSwarm || !to || !hasText || sending.has(composerDraft.key) || !channelTakesPosts(to);
  }

  // channelTakesPosts reports whether Chorus accepts a post to to, "#channel"
  // or "@person": every destination but a channel that is closing or
  // archived. A channel the first post creates is not in the view yet and
  // takes posts.
  function channelTakesPosts(to) {
    const channel = to.startsWith("#") && (state.view?.channels || []).find((ch) => ch.name === to);
    return !channel || channel.lifecycle.kind === "open";
  }

  // channelAgents lists the agents subscribed to channel, whom closing it asks
  // to leave, as Chorus counts them: every member with a read position except
  // the people and local services the roster records, present or dormant. A
  // member with no recorded model is an agent. Message history never decides,
  // since a handle a person once posted under can later join as an agent.
  function channelAgents(channel) {
    const models = new Map([...(state.view?.departed || []), ...(state.view?.agents || [])]
      .map((member) => [member.handle, (member.model || "").trim().toLowerCase()]));
    return channel.positions.map((position) => position.handle).filter((handle) => {
      const model = models.get(handle) || "";
      return model !== "human" && model !== "service";
    });
  }

  // renderChannelPhase shows, where the message box sits, the phase of the
  // channel being read (channel-close.js), with what confirming Close channel
  // needs: the agents it asks to leave, and the unsent text and questions for
  // the person that closing would lock.
  function renderChannelPhase(attention) {
    const selected = state.selectedTarget;
    const swarm = state.activeSwarm;
    const channel = selected?.kind === "channel"
      ? (state.view?.channels || []).find((ch) => ch.name === selected.name) || null : null;
    window.ChorusChannelClose?.render({
      swarm,
      view: state.view,
      viewer: effectivePersonHandle(),
      channel,
      agents: channel ? channelAgents(channel) : [],
      present: new Set((state.view?.agents || []).map((agent) => agent.handle)),
      draft: () => Boolean(channel && document.getElementById("send-text").value.trim()),
      questions: channel ? questionsForTarget(attention.questions, selected).length : 0,
      accept: (name, lifecycle, from) => acceptChannelPhase(swarm, name, lifecycle, from),
    });
  }

  // acceptChannelPhase records lifecycle, the phase Chorus saved for the
  // channel name in swarm after the person's decision, and restarts the view
  // poll the way an accepted send does: the restart discards view fetches
  // that began before the decision. It records the phase only while the view
  // still shows from, the phase the decision was made against; a view that
  // moved meanwhile may be newer than the reply, and the restarted poll
  // brings the current phase. After a refusal, lifecycle is null and the view
  // only reloads.
  function acceptChannelPhase(swarm, name, lifecycle, from) {
    if (state.activeSwarm !== swarm) return;
    const channel = lifecycle && (state.view?.channels || []).find((ch) => ch.name === name);
    if (channel && JSON.stringify(channel.lifecycle) === JSON.stringify(from)) {
      channel.lifecycle = lifecycle;
      renderAll();
    }
    void startSwarmLoop(swarm);
  }

  // syncComposerUI updates the composer target, placeholder, read-only state
  // on peer-to-peer agent DMs, and cold-start visibility. It first offers the
  // next unanswered question to an empty box (see syncQuestionDock).
  function syncComposerUI(attention = computeAttention(state.view, effectivePersonHandle())) {
    const moreQuestions = syncQuestionDock(attention);
    const dest = composerTarget();
    const hiddenTarget = document.getElementById("send-target");
    if (hiddenTarget) hiddenTarget.value = dest;

    const me = currentUserHandle();
    const nonHumanAgents = (state.view?.agents || []).filter(
      (a) => a.model !== "human" && a.handle !== me
    );
    const hideDockForColdStart = !state.replyTo && (
      (!state.view && !state.activeSwarm)
      || (Boolean(state.view) && state.selectedTarget?.kind === "workspace" && nonHumanAgents.length === 0)
    );

    const inConversations = state.selectedTarget?.kind === "conversations";
    const inGroupedOverview = inConversations && Boolean(state.overviewGrouped);
    const inConversationsFeed = Boolean(state.view) && inConversations && !inGroupedOverview;

    const composerDock = document.getElementById("composer-dock");
    if (composerDock) {
      const hadFocusInDock = Boolean(document.activeElement && composerDock.contains(document.activeElement));
      composerDock.hidden = hideDockForColdStart || inGroupedOverview;
      if (composerDock.hidden && hadFocusInDock) {
        document.getElementById("active-title")?.focus?.({ preventScroll: true });
      }
    }

    // A reply sets its destination, so Send to steps aside until it ends.
    const showRecipient = inConversationsFeed && !state.replyTo;
    renderSendToControls(showRecipient);

    const peerOnlyDM = !inConversations && !state.replyTo && isPeerOnlyDM(state.selectedTarget);
    // A channel that stopped taking posts shows its phase where the box was
    // (renderChannelPhase). Unsent text stays in the box, read-only and
    // selectable, under a visible "Unsent message" label and with no Send;
    // an empty box steps aside.
    const textInput = document.getElementById("send-text");
    const closedChannel = state.selectedTarget?.kind === "channel" && !channelTakesPosts(state.selectedTarget.name);
    const keptText = closedChannel && Boolean((textInput?.value || "").trim());
    if (textInput) textInput.readOnly = closedChannel;
    const sendButton = document.getElementById("btn-send");
    if (sendButton) sendButton.hidden = closedChannel;
    const composerRow = document.getElementById("composer-row");
    const readonlyHint = document.getElementById("composer-readonly-hint");
    if (composerRow && readonlyHint) {
      const hadFocusInside = Boolean(document.activeElement && composerRow.contains(document.activeElement));
      composerRow.hidden = peerOnlyDM || (closedChannel && !keptText);
      if (composerRow.hidden && hadFocusInside) {
        document.getElementById("active-title")?.focus?.({ preventScroll: true });
      }
      readonlyHint.hidden = !peerOnlyDM;
      if (peerOnlyDM) {
        const { a, b } = state.selectedTarget;
        readonlyHint.textContent = `Direct messages between @${displayName(state.view, a)} and @${displayName(state.view, b)} · Choose Message on one of their messages to write to its sender, or select a channel to post.`;
      }
    }

    const label = document.getElementById("send-text-label");
    const asker = state.replyTo?.question ? `@${displayName(state.view, state.replyTo.sender)}` : "";
    const chooseFirst = inConversationsFeed && !dest;
    label?.classList.toggle("visually-hidden", !keptText);
    if (textInput && keptText) {
      textInput.placeholder = "";
      if (label) label.textContent = "Unsent message";
    } else if (textInput) {
      // Until a destination is chosen the box is disabled and the Send to
      // picker above it says what to choose. The selected chip names the
      // destination for a new message, and the accessible label still names it.
      const channel = dest.startsWith("#");
      const address = channel || !dest ? dest : `@${displayName(state.view, dest.slice(1))}`;
      const action = !dest ? ""
        : state.replyTo ? `${channel ? "Reply in" : "Reply to"} ${address}` : `Message ${address}`;
      const fieldLabel = asker ? `Answer ${asker}` : action;
      textInput.placeholder = chooseFirst
        ? ""
        : showRecipient || !fieldLabel
          ? "Write a message…"
          : `${fieldLabel}…`;
      if (label) label.textContent = chooseFirst ? "Choose where to send first" : fieldLabel || "Message";
    }
    updateSendButtonState();
    renderComposerContextBar(moreQuestions);
  }

  // syncQuestionDock offers the oldest unanswered question in the open
  // conversation as the reply the box writes, so answering takes no extra
  // step: with #ops open and nothing typed, "@codex Merge now?" docks above
  // the box and Send answers it. A question docks only into an empty box with
  // no other reply in progress. With the box still empty, a docked question
  // leaves once it is answered elsewhere or another conversation opens; an
  // answer already typed stays with its question.
  // It reports whether more questions wait behind the docked one.
  function syncQuestionDock(attention) {
    if (state.questionDismissal && !state.questionDismissal.pending && !currentQuestionDismissal()) {
      state.questionDismissal = null;
    }
    const pending = attention.questions;
    const here = questionsForTarget(pending, state.selectedTarget);
    const textarea = document.getElementById("send-text");
    const empty = !(textarea?.value || "").trim();
    const reply = state.replyTo;
    if (reply?.question && attention.dismissed.has(positionKey(reply.position, reply.source))) {
      // A typed answer stays attached to its original message as an ordinary reply.
      state.replyTo = empty ? null : { ...reply, question: false };
      saveVisibleComposerDraft(textarea);
    }
    const explicitOverviewQuestion = state.selectedTarget?.kind === "conversations" && Boolean(state.composeDestination);
    if (state.replyTo?.question && empty && !explicitOverviewQuestion && !here.some((entry) => questionKey(entry) === state.replyTo.key)) {
      state.replyTo = null;
    }
    const waiting = here.filter((entry) => !entry.deferred);
    if (!state.replyTo && empty && waiting.length > 0) {
      state.replyTo = questionReply(waiting[0]);
    }
    // An answer is a post. Where the box's destination stopped taking posts,
    // its question stays with the box for a cancel to restore, but the dock
    // hides it (renderComposerContextBar) and the question list shows it, where
    // the person can still dismiss it.
    const dockedKey = state.replyTo?.question && channelTakesPosts(composerTarget()) ? state.replyTo.key : "";
    renderQuestionLinks(pending.filter((entry) => questionKey(entry) !== dockedKey));
    return Boolean(dockedKey) && waiting.some((entry) => questionKey(entry) !== dockedKey);
  }

  // A question elsewhere can bring the reader to its source. Only the open
  // conversation can receive the text in the message box.
  function renderQuestionLinks(entries) {
    const links = document.getElementById("question-links");
    const button = document.getElementById("question-link");
    const list = document.getElementById("question-list");
    const request = currentQuestionDismissal();
    let batch = request?.key === null ? request : null;
    const waiting = entries.filter((entry) => !entry.deferred);
    const saved = entries.filter((entry) => entry.deferred);
    let later = saved;
    if (batch) {
      const positions = new Set(batch.questions.map(({ source, position }) => positionKey(position, source)));
      later = saved.filter(({ target, message }) => positions.has(positionKey(message.position, target)));
      if (!batch.pending && later.length !== batch.questions.length) {
        // A saved question can be answered or dismissed in another tab before
        // confirmation. Drop that original entry and leave newer ones out.
        if (later.length) {
          batch.questions = later.map(({ target, message }) => ({ source: target, position: message.position }));
        } else {
          state.questionDismissal = null;
          batch = null;
          later = saved;
        }
      }
    }
    const single = entries.length === 1 && !batch;
    const signature = JSON.stringify([state.activeSwarm, Boolean(request?.pending), batch,
      ...entries.map((entry) => [questionKey(entry), entry.deferred])]);
    if (links.dataset.questions === signature) return;
    links.dataset.questions = signature;
    const focused = links.contains(document.activeElement);
    links.hidden = entries.length === 0;
    if (single || !entries.length) {
      list.hidden = true;
      list.replaceChildren();
    }
    button.removeAttribute("aria-expanded");
    button.removeAttribute("aria-controls");
    if (links.hidden) {
      button.onclick = null;
      if (batch && !batch.pending) state.questionDismissal = null;
      if (focused) focusConversation();
      return;
    }
    const source = ({ target, message }) => `@${displayName(state.view, message.sender)} · ${target.startsWith("#") ? target : "DM"}`;
    const questionWord = waiting.length === 1 ? "question" : "questions";
    const label = !waiting.length ? "Saved questions" : single
      ? `Question from ${source(waiting[0])}` : `${waiting.length} ${questionWord}`;
    button.setAttribute("aria-label", label);
    button.title = label;
    button.classList.toggle("is-later", waiting.length === 0);
    if (waiting.length) {
      button.replaceChildren(
        svgIcon("question", "icon icon-sm question-compact-icon"),
        el("span", { className: "question-count-num" }, String(waiting.length)),
        el("span", { className: "question-count-word" }, ` ${questionWord}`),
      );
    } else {
      button.replaceChildren(el("span", {}, "Saved questions"));
    }
    if (single && waiting.length) {
      const first = entries[0];
      if (first.target.startsWith("#")) {
        button.appendChild(el("span", { className: "question-source" }, ` · ${first.target} · @${displayName(state.view, first.message.sender)}`));
      } else {
        button.append(
          el("span", { className: "question-kind" }, " · DM"),
          el("span", { className: "question-source" }, ` · @${displayName(state.view, first.message.sender)}`),
        );
      }
    } else if (!single) {
      button.setAttribute("aria-controls", "question-list");
      button.setAttribute("aria-expanded", String(!list.hidden));
      const rows = [...waiting, ...later].map((entry) => {
        const preview = window.ChorusStream.formattedPreview(questionText(entry.message.text));
        return el("button", {
          type: "button", className: "nav-item", dataset: { focusKey: questionKey(entry) },
          onClick: (event) => openQuestion(entry, event),
        }, el("strong", {}, source(entry)), el("span", { className: "nav-label", title: preview.textContent }, preview));
      });
      if (waiting.length && later.length) {
        rows.splice(waiting.length, 0, el("div", { className: "question-list-label" }, "Saved questions"));
      }
      if (later.length || batch) {
        const control = savedQuestionDismissalControl(later, batch, entries);
        if (control) rows.splice(waiting.length + Number(Boolean(waiting.length && later.length)), 0, control);
      }
      replaceSidebarKeepingFocus(list, rows);
    }
    button.appendChild(svgIcon("chevronRight", "icon icon-xs"));
    button.onclick = (event) => {
      if (single) return openQuestion(entries[0], event);
      if (!list.hidden) return closeQuestionList();
      list.hidden = false;
      button.setAttribute("aria-expanded", "true");
      list.querySelector("button").focus();
    };
    if (focused && !links.contains(document.activeElement)) button.focus();
  }

  // savedQuestionDismissalControl confirms the chosen saved rows still present.
  // Rows that arrive during confirmation cannot join that selection.
  function savedQuestionDismissalControl(later, batch, entries) {
    if (!batch) {
      if (later.length < 2 || later.some(({ message }) => !message.position)) return null;
      return el("button", {
        type: "button",
        className: "question-dismiss-btn dismiss-saved-start",
        dataset: { focusKey: "dismiss-saved-start" },
        disabled: Boolean(currentQuestionDismissal()?.pending),
        onClick: () => {
          chooseQuestionDismissal(later.map(({ target, message }) => ({ source: target, position: message.position })));
          renderQuestionLinks(entries);
          document.querySelector(".dismiss-saved-confirm")?.focus();
        },
      }, `Dismiss ${later.length} saved questions`);
    }
    const count = batch.questions.length;
    const questions = count === 1 ? "question" : "questions";
    return el("div", { className: "dismiss-saved-questions", role: "group", "aria-label": "Dismiss saved questions" },
      el("strong", {}, batch.pending ? `Dismissing ${count} saved ${questions}…` : `Dismiss ${count} saved ${questions}?`),
      el("p", {}, "They’ll disappear from your list on all devices. You can still reply in the conversation."),
      batch.error ? el("p", { className: "question-dismiss-error", role: "alert" }, batch.error) : null,
      el("div", { className: "dismiss-saved-actions" },
        el("button", {
          type: "button", className: "question-dismiss-btn", disabled: batch.pending,
          dataset: { focusKey: "dismiss-saved-cancel" },
          onClick: () => {
            state.questionDismissal = null;
            renderQuestionLinks(entries);
            (document.querySelector(".dismiss-saved-start") || document.getElementById("question-link")).focus();
          },
        }, "Cancel"),
        el("button", {
          type: "button", className: "question-dismiss-btn dismiss-saved-confirm",
          "aria-disabled": batch.pending ? "true" : null,
          dataset: { focusKey: "dismiss-saved-confirm" },
          onClick: (event) => void dismissQuestions(batch, event),
        }, batch.pending ? "Dismissing…" : `Dismiss ${count}`)));
  }

  // isTouchActivation reports whether a click/activation came from touch or pen
  // input so phone taps never summon the virtual keyboard while keyboard and
  // desktop mouse clicks move focus into the answer box when safe.
  let lastPointerType = "";
  function isTouchActivation(event) {
    if (event?.detail === 0) return false;
    const kind = event?.pointerType || lastPointerType;
    if (kind) return kind === "touch" || kind === "pen";
    return Boolean(window.matchMedia?.("(pointer: coarse)").matches);
  }

  // Open the actual inbox or channel and reveal the exact message, even when
  // several questions came from the same person. Reading does not answer it.
  // Keyboard and desktop mouse activation move to the answer box only when this
  // question docked into an empty composer; a phone tap never summons the
  // virtual keyboard, and an existing draft or manual reply is never overwritten.
  function openQuestion(entry, event) {
    closeQuestionList();
    state.overviewGrouped = false;
    const { target, message } = entry;
    const key = questionKey(entry);
    const destination = target.startsWith("#")
      ? { kind: "channel", name: target }
      : pairForHandles(message.sender, target.slice(1));
    const draftKey = state.view && !isPeerOnlyDM(destination)
      ? `chorus_draft:${targetSigFor(state.activeSwarm, destination)}`
      : "";
    const savedDraft = isSameTarget(state.selectedTarget, destination)
      ? { text: document.getElementById("send-text")?.value || "", reply: state.replyTo }
      : (draftKey ? readComposerDraft(draftKey) : null);
    const hasSavedDraftOrReply = Boolean(
      String(savedDraft?.text || "").trim()
      || (savedDraft?.reply && !savedDraft.reply.question)
    );
    if (!hasSavedDraftOrReply && state.handledQuestions.delete(key)) {
      saveHandledQuestions();
    }
    openTarget(destination);
    actions.revealMessage(target, message.seq);
    const textarea = document.getElementById("send-text");
    if (!hasSavedDraftOrReply && !textarea.value.trim() && (!state.replyTo || state.replyTo.question)) {
      state.replyTo = questionReply(entry);
      syncComposerUI();
      if (readComposerDraft(composerDraft.key)?.reply) {
        saveComposerDraft(composerDraft.key, currentComposerDraft(textarea));
      }
    }
    const safeToAnswer = !textarea.disabled && !textarea.value.trim() &&
      state.replyTo?.question && state.replyTo.key === key;
    if (!isTouchActivation(event) && safeToAnswer) textarea.focus({ preventScroll: true });
    else focusConversation();
  }

  // Dismissing the chooser neither navigates nor acknowledges a message.
  function closeQuestionList() {
    const list = document.getElementById("question-list");
    if (list.hidden) return;
    list.hidden = true;
    document.getElementById("question-link").setAttribute("aria-expanded", "false");
    const request = currentQuestionDismissal();
    if (request?.key === null && !request.pending) {
      state.questionDismissal = null;
      syncComposerUI();
    }
  }

  // computeAttention delegates to ChorusStream.computeAttention as the single
  // owner of unanswered-question rules. Only the loaded view for the current
  // person can retire deferrals for answered or removed messages.
  function computeAttention(view, handle, swarm = state.activeSwarm) {
    const current = view && view === state.view && swarm === state.activeSwarm;
    const deferred = handledQuestionsFor(swarm, handle);
    const attention = rawComputeAttention(view, handle, current ? state.acceptedAnswers : null, deferred);
    if (current && deferred.size) {
      const pendingKeys = new Set(attention.questions.map(questionKey));
      const previousSize = deferred.size;
      for (const key of deferred) {
        if (!pendingKeys.has(key)) deferred.delete(key);
      }
      if (deferred.size !== previousSize) saveHandledQuestions();
    }
    return attention;
  }

  // handledQuestionsFor reads this tab's deferrals for the exact workspace and
  // person. Looking at other workspaces to choose a landing page is read-only.
  function handledQuestionsFor(swarm, handle) {
    if (!swarm || !handle) return new Set();
    const scope = `chorus_later:${JSON.stringify([swarm, handle])}`;
    if (scope === state.handledQuestionScope) return state.handledQuestions;
    let saved;
    try {
      saved = JSON.parse(sessionStorage.getItem(scope));
    } catch {
      // The open tab can still put questions aside with storage blocked.
    }
    const keys = new Set(Array.isArray(saved) ? saved : []);
    if (swarm === state.activeSwarm) {
      state.handledQuestionScope = scope;
      state.handledQuestions = keys;
    }
    return keys;
  }

  // saveHandledQuestions keeps deferrals across a reload without posting or
  // acknowledging any message on the server.
  function saveHandledQuestions() {
    const scope = state.handledQuestionScope;
    if (!scope) return;
    try {
      if (state.handledQuestions.size) sessionStorage.setItem(scope, JSON.stringify([...state.handledQuestions]));
      else sessionStorage.removeItem(scope);
    } catch {
      // The deferrals still apply in the current tab.
    }
  }

  // recordAcceptedAnswer records the minimal ordering fact for a server-accepted
  // human post until startSwarmLoop installs the post-acceptance 200 view.
  function recordAcceptedAnswer({ target, sender, seq, sentAtMs, replyToSeq, replyPosition, standalone }) {
    if (!target || !sender || !seq || standalone) return;
    if (replyPosition) {
      const peer = target.startsWith("@") ? target.slice(1) : "";
      state.acceptedAnswers.push({ target, peer, sender, seq, sentAtMs, replyPosition });
      return;
    }
    if (target.startsWith("#")) {
      const replyTo = Number(replyToSeq) || 0;
      if (!replyTo) return;
      state.acceptedAnswers.push({ target, sender, seq, sentAtMs, replyTo });
    } else if (target.startsWith("@")) {
      state.acceptedAnswers.push({ target, peer: target.slice(1), sender, seq, sentAtMs });
    }
  }

  // questionsForTarget keeps the pending questions that belong to target. A
  // direct conversation holds the questions of its peer's exact handle: @Codex
  // and @codex are different agents.
  function questionsForTarget(pending, target, handle = effectivePersonHandle()) {
    const peer = target?.kind === "dm" && handle ? dmPeer(target, handle) : "";
    return pending.filter((entry) => {
      if (target?.kind === "channel") return entry.target === target.name;
      return Boolean(peer) && entry.target.startsWith("@") && entry.message.sender === peer;
    });
  }

  // questionReply keeps the position of the original, including for a direct
  // reply whose answer goes in a different inbox.
  function questionReply(entry) {
    const { target, message } = entry;
    return {
      target: target.startsWith("#") ? target : `@${message.sender}`,
      source: target,
      seq: message.seq,
      sender: message.sender,
      human: Boolean(message.human),
      model: String(message.model || ""),
      question: true,
      key: questionKey(entry),
      sentAtMs: message.sent_at_ms,
      position: message.position,
    };
  }

  // currentQuestionDismissal returns work for the open workspace and person.
  function currentQuestionDismissal() {
    const request = state.questionDismissal;
    return request && request.swarm === state.activeSwarm && request.viewer === effectivePersonHandle() ? request : null;
  }

  // chooseQuestionDismissal freezes the exact original positions the viewer chose.
  function chooseQuestionDismissal(questions, key = null) {
    const viewer = effectivePersonHandle();
    if (!viewer || !questions.length || currentQuestionDismissal()?.pending) return null;
    const request = { swarm: state.activeSwarm, viewer, questions, key, pending: false, error: "" };
    state.questionDismissal = request;
    return request;
  }

  // dismissQuestions saves the selection before clearing its cues. A retry
  // sends only original positions that still need confirmation.
  async function dismissQuestions(request, event) {
    if (!request || request !== currentQuestionDismissal() || request.pending) return;
    const touch = isTouchActivation(event);
    request.pending = true;
    request.error = "";
    renderAll();
    let saved = false;
    try {
      const response = await fetch(`/swarms/${encodeURIComponent(request.swarm)}/questions/dismiss`, {
        method: "POST",
        headers: { "Content-Type": "application/json", "Chorus-Viewer": request.viewer },
        body: JSON.stringify({ questions: request.questions }),
      });
      saved = response.ok;
    } catch {
      // The server may have saved entries even if its response did not arrive.
    }
    if (currentQuestionDismissal() !== request) {
      if (state.questionDismissal === request) state.questionDismissal = null;
      return;
    }
    // The person may have tabbed elsewhere during the request. Only move focus
    // when removing the exact action that still holds it.
    const focused = document.activeElement;
    const ownsFocus = focused?.classList.contains("question-dismiss-btn") &&
      focused.dataset.focusKey === (request.key ?? "dismiss-saved-confirm");
    if (saved) {
      const attention = state.view?.attention;
      if (attention?.viewer === request.viewer) {
        const dismissed = attention.dismissed_questions || [];
        const savedPositions = new Set(dismissed.map(({ source, position }) => positionKey(position, source)));
        attention.dismissed_questions = [...dismissed, ...request.questions.filter(
          ({ source, position }) => !savedPositions.has(positionKey(position, source)))];
      }
      state.questionDismissal = null;
    } else {
      request.pending = false;
      request.error = request.key === null ? "Some questions may still be saved. Try again." : "Couldn't dismiss the question. Try again.";
    }
    renderAll();
    if (saved && ownsFocus) {
      if (request.key === null && !document.getElementById("question-links").hidden) {
        document.getElementById("question-link").focus({ preventScroll: true });
      } else if (request.key !== null && !touch && !document.getElementById("send-text").disabled) {
        document.getElementById("send-text").focus({ preventScroll: true });
      } else focusConversation();
    }
    // A previous long poll may still hold the old snapshot. Restart it from
    // the server after this request, including after a lost response.
    if (state.activeSwarm === request.swarm && effectivePersonHandle() === request.viewer) {
      startSwarmLoop(request.swarm);
    }
  }

  // questionDismissButton dismisses one question without sending a reply.
  function questionDismissButton(question) {
    const request = currentQuestionDismissal();
    const pending = request?.key === question.key && request.pending;
    return el("button", {
      type: "button",
      className: "question-dismiss-btn",
      "aria-label": "Dismiss question",
      "aria-disabled": pending ? "true" : null,
      dataset: { focusKey: question.key },
      disabled: !question.position || Boolean(request?.pending && !pending),
      onClick: (event) => void dismissQuestions(request?.key === question.key ? request :
        chooseQuestionDismissal([{ source: question.source, position: question.position }], question.key), event),
    }, pending ? "Dismissing…" : "Dismiss");
  }

  // renderComposerContextBar renders the active reply banner above #send-text.
  // The reader can resize or dismiss a question directly from its card.
  function renderComposerContextBar(moreQuestions = false) {
    const bar = document.getElementById("composer-context-bar");
    if (!bar) return;

    (document.getElementById("composer-card") || document.getElementById("composer-form"))
      ?.classList.toggle("has-more-questions", moreQuestions);
    // A destination that stopped taking posts keeps the reply with its kept
    // text, for a cancel to restore, but shows no way to answer or dismiss.
    const reply = channelTakesPosts(composerTarget()) ? state.replyTo : null;
    const question = reply?.question ? reply : null;
    const message = reply ? findReplyMessage(reply) : null;
    const text = message
      ? question ? questionText(message.text) : message.text
      : reply?.position ? "The original message is no longer available." : "";
    const stream = window.ChorusStream;
    // Keep the dock mounted unless the reply or its displayed content changes.
    const references = question ? stream.messageContextSignature(text, question.source, state.view) : "";
    const dismissal = currentQuestionDismissal();
    const dismissalError = question && dismissal?.key === question.key ? dismissal.error : "";
    const name = reply ? displayName(state.view, reply.sender) : "";
    const shown = JSON.stringify([reply, name, text, references, Boolean(dismissal?.pending), dismissalError]);
    if (bar.dataset.reply === shown) return;
    bar.dataset.reply = shown;
    const focused = document.activeElement;
    const keepDismissalFocus = question && bar.contains(focused) && focused.dataset?.focusKey === question.key;

    bar.classList.toggle("is-question", Boolean(question));
    if (question) {
      bar.setAttribute("role", "region");
      bar.setAttribute("aria-label", `Question from @${name}`);
    } else {
      bar.removeAttribute("role");
      bar.removeAttribute("aria-label");
    }
    const status = document.getElementById("question-dock-status");
    const announcement = question ? `@${name} asks you: ${stream.plainMessageText(text)}` : "";
    if (status && status.textContent !== announcement) status.textContent = announcement;

    const nodes = [];
    if (question) {
      const body = el("div", { id: "question-body", className: "question-dock-text message-body", tabindex: "0" },
        stream.renderMessageText(text, {
          focusPrefix: `question:${question.key}`,
          refTarget: question.source,
          view: state.view,
          actions,
        }));
      nodes.push(
        questionDivider(body),
        el("div", { className: "question-dock-head" },
          handleBadge(question.sender, question.model,
            agentColorClass(question.sender, question.human ? "human" : ""), question.human),
          el("span", { className: "question-dock-label" }, "asks you"),
          stream.localTime(question.sentAtMs, "question-dock-time"),
          questionDismissButton(question)),
        body,
      );
      if (dismissalError) nodes.push(el("p", { className: "question-dismiss-error", role: "alert" }, dismissalError));
    } else if (reply) {
      nodes.push(
        el("div", { className: "reply-context-row" },
          svgIcon("reply", "icon icon-xs"),
          // The spaces keep the address one phrase for assistive technology
          // and copying; the row's gap spaces it on screen.
          el("span", { className: "reply-context-address" },
            el("span", { className: "reply-context-lead" }, "Replying to"), " ",
            handleBadge(reply.sender, reply.model || "", "", reply.human),
            ...(reply.target.startsWith("#") ? [" ", el("span", { className: "reply-context-in" }, "in"), " ",
              el("span", { className: "reply-context-target", title: reply.target }, reply.target)] : [])),
          text ? el("span", { className: "reply-context-excerpt" }, "“", stream.formattedPreview(text), "”") : null,
          el("button", {
            type: "button",
            className: "icon-btn icon-btn-sm reply-cancel-btn",
            "aria-label": "Cancel reply",
            onClick: () => actions.clearReply(),
          }, svgIcon("close", "icon icon-xs")))
      );
    }

    bar.hidden = nodes.length === 0;
    bar.replaceChildren(...nodes);
    if (keepDismissalFocus) bar.querySelector(".question-dismiss-btn")?.focus({ preventScroll: true });
  }

  // Drag the upper edge to give the question more room. Store only the
  // chosen share of the viewport, so shorter questions still fit their text
  // and the message box stays usable after rotating or resizing the window.
  function questionDivider(body) {
    const key = "chorus_question_height";
    const grip = el("div", {
      role: "separator", tabindex: "0", className: "question-divider",
      "aria-label": "Resize question", "aria-orientation": "horizontal",
      "aria-controls": body.id, "aria-valuemin": "10", "aria-valuemax": "60",
      title: "Drag or use ↑ and ↓ to resize. Double-click to reset.",
    });
    let size;
    let drag;
    function resize(value) {
      size = Math.min(60, Math.max(10, Math.round(value)));
      body.style.maxBlockSize = `${size}dvh`;
      grip.setAttribute("aria-valuenow", String(size));
      grip.setAttribute("aria-valuetext", `Up to ${size}% of window height`);
    }
    function reset() {
      localStorage.removeItem(key);
      resize(32);
    }
    resize(Number(localStorage.getItem(key)) || 32);
    grip.addEventListener("keydown", (event) => {
      const next = { ArrowUp: size + 5, ArrowDown: size - 5, Home: 10, End: 60 }[event.key];
      if (next === undefined && event.key !== "Enter") return;
      event.preventDefault();
      if (event.key === "Enter") return reset();
      resize(next);
      localStorage.setItem(key, String(size));
    });
    grip.addEventListener("dblclick", reset);
    grip.addEventListener("pointerdown", (event) => {
      if (event.button !== 0 || drag) return;
      grip.setPointerCapture(event.pointerId);
      drag = { id: event.pointerId, y: event.clientY, height: body.clientHeight, size };
      grip.dataset.dragging = "true";
    });
    grip.addEventListener("pointermove", (event) => {
      if (drag?.id !== event.pointerId) return;
      resize(100 * (drag.height + drag.y - event.clientY) / window.innerHeight);
    });
    grip.addEventListener("pointerup", (event) => {
      if (drag?.id !== event.pointerId) return;
      if (size !== drag.size) localStorage.setItem(key, String(size));
      drag = null;
      delete grip.dataset.dragging;
    });
    grip.addEventListener("lostpointercapture", () => {
      if (drag) resize(drag.size);
      drag = null;
      delete grip.dataset.dragging;
    });
    return grip;
  }

  // questionText drops the leading mention of the person, which only says
  // whom the question is for: "@dana should we cut the release?" reads
  // "should we cut the release?" under "@guide asks you".
  function questionText(text) {
    const me = effectivePersonHandle();
    const raw = String(text || "");
    const addressed = raw.trimStart();
    const lead = addressed.match(/^@([A-Za-z0-9][A-Za-z0-9_-]{0,31})(?![A-Za-z0-9_-])[,:]?[ \t]*(?:\r?\n)*/);
    return me && lead && lead[1].toLowerCase() === me.toLowerCase() ? addressed.slice(lead[0].length) : raw;
  }

  // revealSelectedMessage selects (target, seq) in the open conversation,
  // clears a search or member filter that would hide msg, and scrolls the
  // message into view.
  function revealSelectedMessage(target, seq, msg) {
    state.selectedMessage = { target, seq };
    if (msg && !matchesSearch(target, msg, state.searchQuery)) {
      state.searchQuery = "";
      const searchEl = document.getElementById("search-input");
      if (searchEl) searchEl.value = "";
    }
    if (msg && !matchesMember(target, msg, state.memberFilter, effectivePersonHandle())) state.memberFilter = "";
    renderAll({ revealSelection: true });
  }

  // findViewMessage locates a retained message by target ("#channel" or "@recipient") and seq.
  function findViewMessage(view, target, seq) {
    if (!view || !target || !seq) return null;
    if (target.startsWith("#")) {
      const ch = (view.channels || []).find((c) => c.name === target);
      return (ch?.messages || []).find((m) => m.seq === seq) || null;
    }
    if (target.startsWith("@")) {
      const recipient = target.slice(1);
      const ib = (view.inboxes || []).find((i) => i.recipient === recipient);
      return (ib?.messages || []).find((m) => m.seq === seq) || null;
    }
    return null;
  }

  // isSameTarget reports whether two selectedTarget descriptors refer to the same view.
  function isSameTarget(a, b) {
    if (!a || !b || a.kind !== b.kind) return false;
    if (a.kind === "channel") return a.name === b.name;
    if (a.kind === "dm") return a.pairKey === b.pairKey;
    return true;
  }

  // clearComposeDestination drops any recipient selected for multi-conversation
  // composing when navigation changes the active conversation or audience scope.
  function clearComposeDestination() {
    closeSendToPopover(false);
    state.composeDestination = undefined;
  }

  // resetAllConversations returns to the unfiltered feed. A message from the
  // sidebar badge opens in place and keeps an existing draft visible.
  function resetAllConversations(message) {
    state.conversationFilter = "all";
    state.overviewGrouped = false;
    state.memberFilter = "";
    if (state.searchOpen || state.searchQuery) {
      state.searchOpen = false;
      state.searchQuery = "";
      const searchInput = document.getElementById("search-input");
      if (searchInput) searchInput.value = "";
    }
    if (message) closeSendToPopover(false);
    else clearComposeDestination();
    openTarget({ kind: "conversations" });
    if (message) actions.jumpToMessage(message.target, message.seq);
    else renderAll({ forceBottom: true });
    const list = document.getElementById("conversation-list");
    if (list) list.scrollTop = 0;
    focusConversation();
  }

  // foldedChannelMessage reads the current position behind the home badge.
  // The unseen count takes precedence over an unanswered question.
  function foldedChannelMessage() {
    const channel = foldedChannel();
    if (!channel) return null;
    const target = channel.name;
    const viewer = effectivePersonHandle();
    const unseen = viewerAttention(viewer)?.conversations.find(({ position }) => position.source === target);
    if (unseen) return { target, seq: unseen.oldest_seq };
    const question = computeAttention(state.view, viewer).questions.find((entry) => entry.target === target && !entry.deferred);
    return question ? { target, seq: question.message.seq } : null;
  }

  // openTarget makes targetObj the open conversation without drawing it. It
  // closes the mobile navigation, closes the plan when targetObj has none to
  // offer, updates location.hash and, when the conversation changes, drops
  // the highlighted message and any multi-conversation recipient.
  function openTarget(targetObj) {
    const changed = !isSameTarget(state.selectedTarget, targetObj);
    state.selectedTarget = targetObj;
    state.mobileNavOpen = false;
    if (!window.ChorusStream.planChannel(state)?.pin) {
      state.planOpen = false;
    }
    if (changed) {
      state.selectedMessage = null;
      clearComposeDestination();
    }
    writeHashState();
    return changed;
  }

  // focusConversation moves the keyboard focus to the title of the open
  // conversation. A row of the mobile navigation calls it after it opened a
  // conversation: the navigation closes then and can no longer hold the focus.
  function focusConversation() {
    document.getElementById("active-title")?.focus?.({ preventScroll: true });
  }

  // noteReadingPlace records where the reader is before a jump: when they
  // ask Catch me up, so the request comes to them only if they stay there,
  // and when they open the original a reply quotes. The snapshot includes
  // the rendered message range. returnFocus finds the control that started
  // the jump, for the way back.
  function noteReadingPlace(returnFocus) {
    const streamEl = document.getElementById("message-stream");
    return {
      target: state.selectedTarget,
      targetSig: targetSigFor(state.activeSwarm, state.selectedTarget),
      atBottom: state.pinnedToBottom,
      snapshot: window.ChorusStream.captureScrollSnapshot(streamEl, streamEl),
      selection: state.selectedMessage,
      filters: {
        conversationFilter: state.conversationFilter,
        overviewGrouped: state.overviewGrouped,
        memberFilter: state.memberFilter,
        searchOpen: state.searchOpen,
        searchQuery: state.searchQuery,
      },
      scrollInputs,
      returnFocus,
    };
  }

  // catchUpPlace notes the reader's place for Catch me up, whose button
  // takes focus back on the way back.
  function catchUpPlace() {
    return noteReadingPlace(() => document.getElementById("btn-catch-up"));
  }

  // readerMovedOn reports whether, since place was noted, the reader opened
  // another conversation, scrolled, or moved focus to a field or a control
  // other than Catch me up's own.
  function readerMovedOn(place) {
    const active = document.activeElement;
    return targetSigFor(state.activeSwarm, state.selectedTarget) !== place.targetSig ||
      scrollInputs !== place.scrollInputs ||
      Object.entries(place.filters).some(([name, value]) => state[name] !== value) ||
      Boolean(active && active !== document.body && !document.getElementById("catch-up-action").contains(active));
  }

  // streamRow returns the stream's row for a message key ("#orders:42").
  function streamRow(key) {
    return [...document.getElementById("message-stream").querySelectorAll("[data-message-key]")]
      .find((row) => row.dataset.messageKey === key) || null;
  }

  // requestIsInView distinguishes a confirmed post from an earlier message
  // with the same number in a channel that has since been recreated.
  function requestIsInView({ target, seq, generation }) {
    return findViewMessage(state.view, target, seq)?.position?.generation === generation;
  }

  // settleRequestReveal brings an accepted Catch me up request to the reader
  // once the view shows it. A reader who moved on since asking keeps their
  // focus and position, and the live region announces the request instead.
  // So does a reader whose filter, search or window of older messages does
  // not draw it; "Show your request" then reaches it.
  function settleRequestReveal(freshView) {
    const pending = requestReveal;
    if (!pending) return;
    const { swarm, position, place, announce } = pending;
    const inView = swarm === state.activeSwarm && requestIsInView(position);
    if (swarm !== state.activeSwarm || readerMovedOn(place) || (freshView && !inView)) {
      requestReveal = null;
      announce();
      return;
    }
    if (!inView) return;
    requestReveal = null;
    const { target, seq } = position;
    if (streamRow(`${target}:${seq}`)) {
      bringToMessage(target, seq, place, { focusRow: true, justPosted: true });
      return;
    }
    announce();
    offerHiddenPost(position, ["Show your request"], place.returnFocus);
  }

  // settleSentPost confirms a sent message once the view holds it, when the
  // filter or search leaves it out. The filter, focus and place stay.
  function settleSentPost() {
    if (!sentPost) return;
    const { swarm, position, to, targetSig } = sentPost;
    if (swarm !== state.activeSwarm || targetSig !== targetSigFor(swarm, state.selectedTarget)) {
      sentPost = null;
      return;
    }
    if (!requestIsInView(position)) return;
    sentPost = null;
    if (window.ChorusStream.deriveScope(state).visible.some(({ target, message }) =>
      target === position.target && message.seq === position.seq)) return;
    document.getElementById("send-status").textContent = `Sent to ${to}. This view doesn’t show it.`;
    offerHiddenPost(position, [
      el("span", { className: "sent-post-recipient", textContent: `Sent to ${to}` }),
      el("span", { className: "sent-post-action", textContent: " · Show message" }),
    ], () => document.getElementById("send-text"));
  }

  // offerHiddenPost shows the button that opens a post the view leaves out,
  // in place of "Back to where you were", which shares its spot on a phone.
  // label holds the button's text or elements, and returnFocus names the
  // control that takes focus on the way back.
  function offerHiddenPost(position, label, returnFocus) {
    hideReturnPlace();
    hiddenPost = { position, targetSig: targetSigFor(state.activeSwarm, state.selectedTarget), returnFocus };
    const button = document.getElementById("btn-show-post");
    button.replaceChildren(...label);
    button.hidden = false;
  }

  // bringToMessage reveals and selects a message, clearing a filter or
  // search that hides it as any jump to a message does, and moves focus to
  // its row when focusRow is set. Back restores the earlier reading view,
  // even if both places fit on screen. A new post following the latest
  // messages can land in place without adding a way back.
  function bringToMessage(target, seq, place, { focusRow = false, justPosted = false } = {}) {
    hideHiddenPost();
    hideReturnPlace();
    const streamEl = document.getElementById("message-stream");
    actions.jumpToMessage(target, seq);
    if (focusRow) {
      const row = streamRow(`${target}:${seq}`);
      if (row) {
        row.tabIndex = -1;
        row.focus({ preventScroll: true });
      }
    }
    if (!isSameTarget(state.selectedTarget, place.target) ||
        (justPosted && place.atBottom && state.pinnedToBottom)) return;
    returnPlace = { place, shownSig: targetSigFor(state.activeSwarm, state.selectedTarget) };
    const back = document.getElementById("btn-return-place");
    back.querySelector(".return-place-arrow").textContent = place.snapshot.scrollTop > streamEl.scrollTop ? "↓" : "↑";
    back.hidden = false;
  }

  // hideHiddenPost withdraws the button offerHiddenPost shows.
  function hideHiddenPost() {
    if (!hiddenPost) return;
    hiddenPost = null;
    document.getElementById("btn-show-post").hidden = true;
    document.getElementById("send-status").textContent = "";
  }

  // showHiddenPost opens the post the button offers.
  function showHiddenPost() {
    const { position, returnFocus } = hiddenPost;
    if (requestIsInView(position)) {
      bringToMessage(position.target, position.seq, noteReadingPlace(returnFocus), { focusRow: true });
    }
  }

  // hideReturnPlace withdraws "Back to where you were".
  function hideReturnPlace() {
    if (!returnPlace) return;
    returnPlace = null;
    document.getElementById("btn-return-place").hidden = true;
  }

  // returnToPlace scrolls back to where the reader was before a jump, and
  // gives focus back to the control that started it.
  function returnToPlace() {
    const { place } = returnPlace;
    hideReturnPlace();
    Object.assign(state, place.filters);
    state.selectedMessage = place.selection;
    state.pinnedToBottom = place.atBottom;
    document.getElementById("search-input").value = state.searchQuery;
    writeHashState();
    renderAll({ scrollSnapshot: place.snapshot });
    place.returnFocus()?.focus({ preventScroll: true });
  }

  // replaceSidebarKeepingFocus restores focus to the same conversation, team
  // member, or disclosure when a live update replaces its button.
  function replaceSidebarKeepingFocus(list, rows) {
    // A poll for another conversation should leave the reader's buttons
    // mounted. The question chooser binds the actual question to each row.
    if (list.id !== "question-list" && rows.length === list.childNodes.length &&
        rows.every((row, index) => row.isEqualNode?.(list.childNodes[index]))) return;
    const active = document.activeElement;
    const key = active && list.contains(active) ? active.dataset?.focusKey ?? active.dataset?.navKey : null;
    list.replaceChildren(...rows);
    if (key) {
      [...list.querySelectorAll("button")]
        .find((row) => (row.dataset.focusKey ?? row.dataset.navKey) === key)?.focus({ preventScroll: true });
    }
  }

  // Two updates can have the same count but different unread positions.
  // Resolve the position at activation, even when the button did not change.
  // Opening a specific conversation from navigation clears any prior member filter
  // so the chosen channel or DM never opens artificially empty. When a row is
  // marked with a pending question and has no unseen-count badge overriding it,
  // opening that row reveals its pending question via openQuestion.
  function openConversation(target, { event = null, revealQuestion = false } = {}) {
    state.memberFilter = "";
    state.overviewGrouped = false;
    clearComposeDestination();
    const handle = effectivePersonHandle();
    const attention = viewerAttention(handle);
    const key = sidebarTargetKey(target);
    const counter = attention?.conversations?.find((item) => seenTargetKey(item.position) === key);
    if (counter) {
      actions.openUnseenConversation(target, counter, attention.viewer);
      return false;
    }
    if (revealQuestion && state.view) {
      const { questions } = computeAttention(state.view, handle);
      const targetQuestions = questionsForTarget(questions, target, handle).filter((entry) => !entry.deferred);
      if (targetQuestions.length > 0) {
        const draftKey = !isPeerOnlyDM(target)
          ? `chorus_draft:${targetSigFor(state.activeSwarm, target)}`
          : "";
        const savedReply = isSameTarget(state.selectedTarget, target)
          ? state.replyTo
          : (draftKey ? readComposerDraft(draftKey)?.reply : null);
        const activeKey = savedReply?.question ? savedReply.key : "";
        const chosen = (activeKey && targetQuestions.find((entry) => questionKey(entry) === activeKey))
          || targetQuestions[0];
        openQuestion(chosen, event);
        return true;
      }
    }
    actions.selectTarget(target);
    return false;
  }

  // unseenLabel names the sidebar count for both the row and its tooltip.
  function unseenLabel(count) {
    return `${count} unseen ${count === 1 ? "message" : "messages"} addressed to you`;
  }

  // viewerAttention uses only the private projection for the selected person.
  function viewerAttention(handle) {
    const view = state.view;
    if (view?.swarm !== state.activeSwarm || view?.attention?.viewer !== handle) {
      return null;
    }
    const archived = new Set(archivedChannels().map((channel) => channel.name));
    if (archived.size === 0) return view.attention;
    return { ...view.attention, conversations: (view.attention.conversations || [])
      .filter(({ position }) => !archived.has(position.source)) };
  }

  // sidebarTargetKey names the exact channel or DM pair represented by a row.
  function sidebarTargetKey(target) {
    if (target?.kind === "channel") return `channel:${target.name}`;
    if (target?.kind === "dm") return `dm:${target.pairKey}`;
    return "";
  }

  // seenTargetKey matches a returned incoming-stream position to its row.
  function seenTargetKey(position) {
    if (position.source.startsWith("#")) return `channel:${position.source}`;
    return sidebarTargetKey(pairForHandles(position.source.slice(1), position.peer));
  }

  // The tab collects only what it has shown. The server remains the owner of
  // the saved read set and the counts returned by the next view poll.
  let seenFrame = 0;
  let seenRequest = false;
  let seenView = null;
  let seenReferences = new Map();
  let observedSeen = new Map();
  let submittedSeen = new Set();
  let seenIdentity = "";
  let readingScope = "";
  let tallSeen = new Map();

  // scheduleSeen waits for layout and paint after a render, scroll or overlay
  // change. Programmatic glides and incoming row effects do not count.
  function scheduleSeen() {
    if (seenFrame || !viewerAttention(effectivePersonHandle()) || typeof requestAnimationFrame !== "function") return;
    seenFrame = requestAnimationFrame(() => {
      seenFrame = requestAnimationFrame(() => {
        seenFrame = 0;
        collectSeen();
      });
    });
  }

  // seenViewport measures the scroller's usable window and the overlays that
  // can paint over it. Browser zoom and the on-screen keyboard can shrink it.
  function seenViewport(stream) {
    const rect = stream.getBoundingClientRect();
    const visual = window.visualViewport;
    const viewTop = visual?.offsetTop ?? 0;
    const viewLeft = visual?.offsetLeft ?? 0;
    const fade = stream.classList.contains("is-scrolled-y")
      ? Number.parseFloat(getComputedStyle(stream).getPropertyValue("--stream-fade-height")) : 0;
    return {
      top: Math.max(rect.top + fade, viewTop),
      right: Math.min(rect.left + stream.clientLeft + stream.clientWidth, viewLeft + (visual?.width ?? window.innerWidth)),
      bottom: Math.min(rect.top + stream.clientTop + stream.clientHeight, viewTop + (visual?.height ?? window.innerHeight)),
      left: Math.max(rect.left + stream.clientLeft, viewLeft),
    };
  }

  // seenStrips finds the vertical portions of a full row with no cover.
  function seenStrips(rect, viewport, overlayRects) {
    if (rect.left < viewport.left || rect.right > viewport.right || rect.width <= 0) return [];
    const start = Math.max(rect.top, viewport.top);
    const end = Math.min(rect.bottom, viewport.bottom);
    if (end <= start) return [];
    let strips = [[start, end]];
    for (const overlay of overlayRects) {
      if (overlay.right <= rect.left || overlay.left >= rect.right) continue;
      strips = strips.flatMap(([lo, hi]) => {
        if (overlay.top >= hi || overlay.bottom <= lo) return [[lo, hi]];
        const remainder = [];
        if (overlay.top > lo) remainder.push([lo, overlay.top]);
        if (overlay.bottom < hi) remainder.push([overlay.bottom, hi]);
        return remainder;
      });
    }
    return strips.map(([lo, hi]) => [lo - rect.top, hi - rect.top]);
  }

  // mergeSeenStrips records what a reader could see of an expanded row that
  // doesn't fit in the window. A skipped middle range never counts.
  function mergeSeenStrips(previous, visible) {
    const merged = [];
    for (const [lo, hi] of [...previous, ...visible].sort(([a], [b]) => a - b)) {
      const last = merged.at(-1);
      if (last && lo <= last[1]) last[1] = Math.max(last[1], hi);
      else merged.push([lo, hi]);
    }
    return merged;
  }

  // collectSeen joins the visible full-message rows with the server's unseen
  // entries. Scroll work touches only rows in the viewport and its edges.
  function collectSeen() {
    const viewer = effectivePersonHandle();
    const attention = viewerAttention(viewer);
    const stream = document.getElementById("message-stream");
    if (!document.hasFocus?.() || document.visibilityState !== "visible" || stream.hidden ||
        document.getElementById("stage-column")?.inert || !attention || smoothBottomScroll.active) {
      tallSeen.clear();
      return;
    }
    const scope = JSON.stringify([stream.dataset.targetSig, viewer, state.searchQuery, state.memberFilter]);
    if (readingScope !== scope) {
      tallSeen.clear();
      readingScope = scope;
    }
    const identity = JSON.stringify([state.activeSwarm, viewer]);
    if (seenIdentity !== identity) {
      observedSeen.clear();
      submittedSeen.clear();
      seenIdentity = identity;
    }
    if (seenView !== state.view) {
      seenView = state.view;
      seenReferences = new Map();
      const stillUnseen = new Set();
      for (const { position, unseen } of attention.conversations) {
        for (const message of unseen || []) {
          const key = JSON.stringify([position.source, position.generation, message.anchor]);
          seenReferences.set(`${position.source}:${message.seq}`, { key, position, message });
          stillUnseen.add(key);
        }
      }
      for (const key of observedSeen.keys()) {
        if (!stillUnseen.has(key)) observedSeen.delete(key);
      }
      // A view already in flight can still include a successfully sent
      // receipt. Forget it only once a view confirms the message is gone.
      for (const key of submittedSeen) {
        if (!stillUnseen.has(key)) submittedSeen.delete(key);
      }
    }
    if (!seenReferences.size) return;

    const viewport = seenViewport(stream);
    const overlayRects = ["question-list", "agent-details", "mention-suggestions"]
      .map((id) => document.getElementById(id))
      .filter((node) => node && !node.hidden)
      .map((node) => node.getBoundingClientRect())
      .filter((rect) => rect.width > 0 && rect.height > 0);
    const continuing = new Map();
    const rows = stream.children;
    let lo = 0;
    let hi = rows.length;
    // Find the first intersecting row without measuring the entire history.
    while (lo < hi) {
      const mid = (lo + hi) >>> 1;
      if (rows[mid].getBoundingClientRect().bottom <= viewport.top) lo = mid + 1;
      else hi = mid;
    }
    for (let i = lo; i < rows.length; i++) {
      const row = rows[i];
      const rect = row.getBoundingClientRect();
      if (rect.top >= viewport.bottom) break;
      const entry = seenReferences.get(row.dataset.messageKey);
      if (!entry || submittedSeen.has(entry.key) || observedSeen.has(entry.key) || row.hidden ||
          row.classList.contains("is-plan-event") || row.classList.contains("is-departure-event") ||
          !row.querySelector(".message-body") || row.querySelector(".message-body.is-clamped")) continue;

      let strips = seenStrips(rect, viewport, overlayRects);
      if (rect.height > viewport.bottom - viewport.top && strips.length) {
        const prior = tallSeen.get(entry.key);
        const priorFits = prior?.row === row && prior.width === rect.width && prior.height === rect.height;
        strips = mergeSeenStrips(priorFits ? prior.strips : [], strips);
        continuing.set(entry.key, { row, width: rect.width, height: rect.height, strips });
      }
      if (strips.length !== 1 || strips[0][0] > 0 || strips[0][1] < rect.height) continue;

      observedSeen.set(entry.key, entry);
    }
    tallSeen = continuing;
    if (!seenRequest && observedSeen.size) void acknowledgeSeen(state.activeSwarm, viewer);
  }

  // acknowledgeSeen sends one batch at a time. Rows exposed while it is in
  // flight remain queued by exact identity for the next batch.
  async function acknowledgeSeen(swarm, viewer) {
    seenRequest = true;
    const identity = seenIdentity;
    const sent = [...observedSeen.keys()];
    const groups = new Map();
    for (const { position, message } of observedSeen.values()) {
      const { source, peer, generation } = position;
      const key = JSON.stringify([source, peer, generation]);
      if (!groups.has(key)) groups.set(key, { source, peer, generation, messages: [] });
      groups.get(key).messages.push(message);
    }
    try {
      const response = await fetch(`/swarms/${encodeURIComponent(swarm)}/seen`, {
        method: "POST",
        headers: { "Content-Type": "application/json", "Chorus-Viewer": viewer },
        body: JSON.stringify({ conversations: [...groups.values()] }),
      });
      if (!response.ok) return;
      if (seenIdentity === identity) {
        for (const key of sent) {
          observedSeen.delete(key);
          submittedSeen.add(key);
        }
      }
      scheduleSeen();
    } catch {
      // Only the server's next view can remove these entries from the badge.
    } finally {
      seenRequest = false;
    }
  }

  // actions exposes UI state transitions shared across sidebar, stream, and popovers.
  const actions = {
    // messageLayoutChanged rechecks a row after its full contents are opened.
    messageLayoutChanged: scheduleSeen,

    // selectTarget switches the active conversation view and updates location.hash.
    selectTarget(targetObj) {
      if (!targetObj) return false;
      const fromMobileNav = state.mobileNavOpen;
      const changed = openTarget(targetObj);
      renderAll({ forceBottom: changed });
      if (fromMobileNav) focusConversation();
      return changed;
    },

    // openUnseenConversation reveals the oldest unseen entry. Only the
    // full rows the reader actually sees can change the count.
    openUnseenConversation(targetObj, counter, viewer) {
      if (viewer !== effectivePersonHandle()) {
        actions.selectTarget(targetObj);
        return;
      }
      const fromMobileNav = state.mobileNavOpen;
      openTarget(targetObj);
      actions.revealMessage(counter.position.source, counter.oldest_seq);
      if (fromMobileNav) focusConversation();
    },

    // askToLeave asks the agent handle, in registration, to hand off its work
    // and leave channel, and keeps the request Chorus saved until the next
    // view.
    async askToLeave(handle, channel, registration, generation) {
      const swarm = state.activeSwarm;
      const request = await askAgentToLeave(swarm, handle, channel, registration, generation);
      acceptLeaveCall(swarm, { registration, channel, generation, request });
    },

    // withdrawLeaveRequest withdraws request, the pending request that the
    // agent in registration leave its channel, and keeps that until the next
    // view.
    async withdrawLeaveRequest(request, registration, generation) {
      const swarm = state.activeSwarm;
      await withdrawLeaveRequest(swarm, request.id);
      acceptLeaveCall(swarm, { registration, channel: request.channel, generation, request: null });
    },

    // openTerminal replaces the visible Plan or terminal and moves focus into the pane.
    openTerminal(handle) {
      state.terminalHandle = handle;
      state.planOpen = false;
      state.mobileNavOpen = false;
      window.ChorusStream.syncPlanToggle(stageEls(), state, actions);
      syncModalOverlays();
      document.getElementById("plan-pane")?.focus?.({ preventScroll: true });
    },

    // closeTerminal detaches the viewer and returns focus to the conversation.
    closeTerminal() {
      state.terminalHandle = "";
      window.ChorusStream.syncPlanToggle(stageEls(), state, actions);
      syncModalOverlays();
      document.getElementById("active-title")?.focus?.({ preventScroll: true });
    },

    // togglePlan opens or closes the channel Plan split pane (or compact/mobile sheet)
    // directly without re-rendering #sidebar or #message-stream, routing visible
    // button focus only on keyboard activation so pointer clicks stay clean.
    togglePlan(force, { viaKeyboard = false } = {}) {
      const ch = window.ChorusStream.planChannel(state);
      const requested = typeof force === "boolean" ? force : !state.planOpen;
      const next = requested && Boolean(ch?.pin);
      const planPane = document.getElementById("plan-pane");
      const hadFocusInPlan = Boolean(planPane && document.activeElement && planPane.contains(document.activeElement));
      state.planOpen = next;
      if (next) {
        state.mobileNavOpen = false;
        state.terminalHandle = "";
      }
      if (window.ChorusStream?.syncPlanToggle) {
        window.ChorusStream.syncPlanToggle(stageEls(), state, actions);
      } else {
        renderAll();
      }
      syncModalOverlays();
      window.ChorusStream?.syncAgentPopover?.(document.getElementById("agent-details"));
      const streamEl = document.getElementById("message-stream");
      if (streamEl && state.pinnedToBottom && !smoothBottomScroll.active) {
        scrollStreamToBottom(streamEl, false);
      }
      updateJumpLatestButton({ fromScroll: false });
      if (next) {
        if (viaKeyboard) {
          planPane?.querySelector("button")?.focus?.({ preventScroll: true });
        } else {
          planPane?.focus?.({ preventScroll: true });
        }
      } else if (viaKeyboard) {
        visibleHeaderControl("btn-toggle-plan")?.focus?.({ preventScroll: true });
      } else if (hadFocusInPlan) {
        document.getElementById("active-title")?.focus?.({ preventScroll: true });
      }
    },

    // toggleMap expands or collapses the channel SVG discussion timeline above
    // the stream directly without re-rendering #sidebar or #message-stream.
    toggleMap(force) {
      const next = typeof force === "boolean" ? force : !state.mapCollapsed;
      state.mapCollapsed = next;
      try {
        localStorage.setItem("chorus_map_collapsed", next ? "1" : "0");
      } catch {
        // Ignore storage restrictions.
      }
      if (window.ChorusStream?.syncMapToggle) {
        window.ChorusStream.syncMapToggle(stageEls(), state, actions);
      } else {
        renderAll();
      }
      const streamEl = document.getElementById("message-stream");
      if (streamEl && state.pinnedToBottom && !smoothBottomScroll.active) {
        scrollStreamToBottom(streamEl, false);
      }
      updateJumpLatestButton({ fromScroll: false });
      scheduleMapFollow();
    },

    // toggleMobileNav opens or closes the <768px slide-over workspace navigation drawer.
    toggleMobileNav(force) {
      const next = typeof force === "boolean" ? force : !state.mobileNavOpen;
      state.mobileNavOpen = next;
      if (next && (state.planOpen || state.terminalHandle)) {
        state.planOpen = false;
        state.terminalHandle = "";
        renderAll();
      } else {
        syncModalOverlays();
      }
      if (next) {
        document.getElementById("btn-close-sidebar")?.focus?.({ preventScroll: true });
      } else {
        document.getElementById("btn-open-sidebar")?.focus?.({ preventScroll: true });
      }
    },

    // revealMessage navigates to and highlights a specific parent message coordinate.
    revealMessage(target, seq) {
      const msg = findViewMessage(state.view, target, seq);
      if (target.startsWith("#") && (state.selectedTarget?.kind !== "channel" || state.selectedTarget.name !== target)) {
        state.selectedTarget = { kind: "channel", name: target };
        writeHashState();
      } else if (target.startsWith("@") && msg) {
        const pair = pairForHandles(msg.sender, target.slice(1));
        if (!isSameTarget(state.selectedTarget, pair)) {
          state.selectedTarget = pair;
          writeHashState();
        }
      }
      revealSelectedMessage(target, seq, msg);
    },

    // jumpToMessage reveals (target, seq) in place inside All conversations
    // without leaving the overview or marking unseen messages read, and inside
    // a channel that shows it, as it shows the direct messages that belong to
    // it. Otherwise it delegates to revealMessage.
    jumpToMessage(target, seq) {
      if (state.view?.channels.some((ch) => ch.name === target && ch.lifecycle?.kind === "archived")) {
        actions.revealMessage(target, seq);
        return;
      }
      if (state.selectedTarget?.kind === "channel" && target.startsWith("@")) {
        const msg = findViewMessage(state.view, target, seq);
        if (msg?.channel === state.selectedTarget.name) {
          revealSelectedMessage(target, seq, msg);
          return;
        }
      }
      if (state.selectedTarget?.kind !== "conversations") {
        actions.revealMessage(target, seq);
        return;
      }
      state.selectedMessage = { target, seq };
      state.overviewGrouped = false;
      const msg = findViewMessage(state.view, target, seq);
      if (msg && state.conversationFilter !== "all") {
        const conv = target.startsWith("#")
          ? { kind: "channel", name: target }
          : pairForHandles(msg.sender, target.slice(1));
        if (conversationGroup(conv, effectivePersonHandle()) !== state.conversationFilter) {
          state.conversationFilter = "all";
          writeHashState();
        }
      }
      if (msg && !matchesSearch(target, msg, state.searchQuery)) {
        state.searchQuery = "";
        const searchEl = document.getElementById("search-input");
        if (searchEl) searchEl.value = "";
      }
      if (msg && !matchesMember(target, msg, state.memberFilter, effectivePersonHandle())) state.memberFilter = "";
      renderAll({ revealSelection: true });
    },

    // jumpToQuoted opens the original a reply quotes, as jumpToMessage does,
    // and offers "Back to where you were", which returns to the reply and to
    // the quote's button, found again by focusKey.
    jumpToQuoted(target, seq, focusKey) {
      bringToMessage(target, seq, noteReadingPlace(() =>
        [...document.getElementById("message-stream").querySelectorAll("[data-focus-key]")]
          .find((node) => node.dataset.focusKey === focusKey)));
    },

    // openConversation opens targetObj with its saved draft and acknowledges unseen messages.
    openConversation(targetObj) {
      if (!targetObj) return;
      openConversation(targetObj);
      focusConversation();
    },

    // clearComposeDestination resets the multi-conversation Send to recipient,
    // saving any unsent draft under its canonical destination key first.
    clearComposeDestination() {
      closeSendToPopover(false);
      state.composeDestination = null;
      syncComposerDraft();
      syncComposerUI();
      syncReplyTargetRows();
      window.ChorusMention?.refresh(true);
    },

    // replyFromOverview binds the verified source conversation in place inside
    // All conversations, loads its saved draft without overwriting, and quotes
    // the exact row being answered.
    replyFromOverview(entry, { fromHuman = false, event = null } = {}) {
      if (!entry?.target || !entry?.message) return;
      const { target, message } = entry;
      const viaTouch = isTouchActivation(event);
      if (target.startsWith("#")) {
        closeSendToPopover(false);
        state.composeDestination = { kind: "channel", name: target };
        syncComposerDraft();
        actions.setReplyTo(target, message.seq, message.sender, fromHuman, message.model, {
          source: target,
          viaTouch,
        });
        return;
      }
      const me = currentUserHandle();
      const pair = pairForHandles(message.sender, target.slice(1));
      const peer = me ? dmPeer(pair, me) : "";
      if (!peer) {
        actions.composeDM(message.sender);
        return;
      }
      closeSendToPopover(false);
      state.composeDestination = pairForHandles(me, peer);
      syncComposerDraft();
      actions.setReplyTo(`@${peer}`, message.seq, message.sender, fromHuman, message.model, {
        source: target,
        viaTouch,
      });
    },

    // replyInDirectMessage answers a direct message shown in a channel view in
    // its own conversation: it opens that direct message, which keeps the
    // channel's draft saved, reveals the original there and quotes it in the
    // composer, so the answer visibly goes to the direct message.
    replyInDirectMessage(entry, { fromHuman = false, event = null } = {}) {
      const { target, message } = entry;
      const me = currentUserHandle();
      const peer = me ? dmPeer(pairForHandles(message.sender, target.slice(1)), me) : "";
      if (!peer) return;
      closeSendToPopover(false);
      state.overviewGrouped = false;
      openTarget(pairForHandles(me, peer));
      syncComposerDraft();
      actions.revealMessage(target, message.seq);
      actions.setReplyTo(`@${peer}`, message.seq, message.sender, fromHuman, message.model, {
        source: target,
        viaTouch: isTouchActivation(event),
      });
    },

    // holdReadingPlace makes the stream follow new messages only while the
    // reader's place is the newest message. Opening or closing a long message
    // moves that place without a scroll gesture, so without it the next
    // update could pull the reader back to the bottom.
    holdReadingPlace() {
      const streamEl = document.getElementById("message-stream");
      if (!streamEl) return;
      cancelSmoothBottomScroll(streamEl, { syncPin: false });
      const dist = Math.max(0, streamEl.scrollHeight - streamEl.scrollTop - streamEl.clientHeight);
      state.pinnedToBottom = dist <= BOTTOM_PIN_THRESHOLD_PX;
      if (state.pinnedToBottom) state.hasNewBelow = false;
      lastStreamScrollTop = streamEl.scrollTop;
      updateJumpLatestButton({ fromScroll: false });
      scheduleMapFollow();
    },

    // jumpToLatest clears the selection and follows new messages again.
    // Glide within the visible range, or jump directly if it must be replaced.
    jumpToLatest() {
      const stream = document.getElementById("message-stream");
      const replacesHistory = window.ChorusStream.hasNewerMessages(stream);
      if (replacesHistory) cancelSmoothBottomScroll(stream, { syncPin: false });
      hideReturnPlace();
      state.selectedMessage = null;
      state.pinnedToBottom = true;
      state.hasNewBelow = false;
      renderAll({ forceBottom: true, smoothBottom: !replacesHistory, repinMapRight: true });
    },

    // setReplyTo attaches the message at source/target and seq to the composer
    // and focuses #send-text (unless activated by touch). A question to the
    // person docks with its card. Incoming messages use their stored position
    // so a direct reply can identify the original in the person's inbox.
    setReplyTo(target, seq, sender, human = false, model = "", opts = {}) {
      const source = opts.source || target;
      const parentMsg = findViewMessage(state.view, source, seq);
      const canReference = source.startsWith("#") ||
        source === `@${currentUserHandle()}` && target === `@${sender}`;
      const attention = computeAttention(state.view, effectivePersonHandle());
      const asked = attention.questions.find((entry) => entry.target === source && entry.message.seq === seq);
      const reply = asked ? questionReply(asked) : {
        target,
        source,
        seq,
        sender,
        human: Boolean(human),
        model: String(model || ""),
        sentAtMs: parentMsg?.sent_at_ms,
        position: canReference ? parentMsg?.position : undefined,
      };
      if (!findReplyMessage(reply)) return;
      state.replyTo = reply;
      if (asked?.deferred) {
        state.handledQuestions.delete(questionKey(asked));
        saveHandledQuestions();
        renderAll();
      } else {
        syncComposerUI(attention);
        syncReplyTargetRows();
      }
      const textarea = document.getElementById("send-text");
      composerDraft.edit = ++composerEdits;
      saveVisibleComposerDraft(textarea);
      if (!opts.viaTouch && textarea && !textarea.disabled) {
        textarea.focus({ preventScroll: true });
      }
      window.ChorusMention?.refresh();
    },

    // clearReply detaches the active reply parent from the composer. Escape
    // puts a question aside in this tab so the next waiting question can dock.
    clearReply() {
      const key = state.replyTo?.question ? state.replyTo.key : "";
      state.replyTo = null;
      if (key) {
        state.handledQuestions.add(key);
        saveHandledQuestions();
        renderAll();
      } else {
        syncComposerUI();
        syncReplyTargetRows();
      }
      composerDraft.edit = ++composerEdits;
      saveVisibleComposerDraft(document.getElementById("send-text"));
      window.ChorusMention?.refresh();
    },

    // composeDM opens the 1:1 direct-message conversation with @handle and focuses #send-text.
    composeDM(handle, opts = {}) {
      const clean = participantKey(handle);
      if (!clean || clean.toLowerCase() === "all") return;
      state.mobileNavOpen = false;
      state.planOpen = false;
      state.overviewGrouped = false;
      state.memberFilter = "";
      clearComposeDestination();
      const me = currentUserHandle() || "you";
      const pair = pairForHandles(me, clean);
      state.selectedTarget = pair;
      writeHashState();
      renderAll({ forceBottom: true });
      const textarea = document.getElementById("send-text");
      if (!opts.viaTouch && textarea && !textarea.disabled) {
        textarea.focus({ preventScroll: true });
      }
      window.ChorusMention?.refresh();
    },

    // addressDM visibly addresses a 1-on-1 direct message to @handle without
    // sending, transferring drafts, or altering sidebar member filters. In
    // multi-conversation stream feeds (All, Channels, My DMs, Team DMs with
    // !overviewGrouped), it keeps the current stream context and sets Send to =
    // @handle in place; in dedicated views or grouped Overview, it opens the
    // 1-on-1 DM view. Clicking the viewer's own exact-case handle opens their
    // profile card instead of creating an invalid self-DM.
    addressDM(handle, { anchor = null, event = null } = {}) {
      const clean = participantKey(handle);
      if (!clean || clean.toLowerCase() === "all") return;
      const me = currentUserHandle();
      if (me && clean === me) {
        actions.inspectAgent(clean, anchor);
        return;
      }
      const viaTouch = isTouchActivation(event);
      window.ChorusStream?.closeAgentDrawer?.(document.getElementById("agent-details"), false);
      const inConversationsFeed = Boolean(state.view)
        && state.selectedTarget?.kind === "conversations"
        && !state.overviewGrouped;
      if (inConversationsFeed) {
        selectComposeDestination(pairForHandles(me || "you", clean), { viaTouch });
        return;
      }
      actions.composeDM(clean, { viaTouch });
    },

    // inspectAgent opens or toggles the participant details popover anchored to anchorEl.
    inspectAgent(handle, anchorEl) {
      const clean = participantKey(handle);
      if (!clean) return;
      window.ChorusStream?.inspectAgent?.(document.getElementById("agent-details"), clean, state, actions, anchorEl);
    },

    // The same activation filters the current view from the roster, an author,
    // or a timeline lane. It never changes the conversation or its draft.
    selectMember(handle, anchor) {
      const fromDrawer = state.mobileNavOpen;
      const hadFocus = anchor && document.activeElement === anchor;
      state.memberFilter = state.memberFilter === handle ? "" : handle;
      state.mobileNavOpen = false;
      state.lastTailKey = "";
      state.hasNewBelow = false;
      renderAll();
      if (fromDrawer || (hadFocus && !anchor.isConnected)) {
        document.getElementById(state.memberFilter ? "member-filter-details" : "active-title")?.focus({ preventScroll: true });
      }
      window.ChorusStream.closeAgentDrawer(document.getElementById("agent-details"), false);
    },

    // Attach the same read-only preview to each member filter control.
    bindMemberPreview(handle, anchor) {
      window.ChorusStream.bindMemberPreview(document.getElementById("agent-details"), handle, anchor, state);
    },
  };

  // renderLiveStatus announces connection changes once. Only a retry gets a
  // visible sidebar line, and its countdown is outside the live region.
  function renderLiveStatus() {
    const status = document.getElementById("live-status");
    const dot = document.getElementById("live-dot");
    const retry = document.getElementById("live-retry");
    if (!status || !dot || !retry) return;
    const reconnecting = state.connectionState === "error";
    const live = state.connectionState === "live";
    const label = reconnecting ? "Reconnecting" : live ? "Live" : "Connecting…";
    if (status.textContent !== label) status.textContent = label;
    retry.hidden = !reconnecting;
    if (reconnecting) {
      retry.textContent = state.retryCountdownSec > 0 ? `${label} (${state.retryCountdownSec}s)` : `${label}…`;
    }
    dot.classList.toggle("warn", !live);
    dot.title = reconnecting ? retry.textContent : live ? "Live connection active" : label;
  }

  // updateUnseenAndTitle uses the same saved count as the sidebar. A
  // seen question remains a question in its conversation until answered.
  function updateUnseenAndTitle(viewer) {
    const total = (viewerAttention(viewer)?.conversations || []).reduce((count, row) => count + row.count, 0);
    const title = state.activeSwarm ? `${state.activeSwarm} · Chorus` : "Chorus";
    document.title = total ? `(${total}) ${title}` : title;
  }

  // Names the messages the member filter shows and keeps profile actions
  // available at any width.
  function renderMemberFilter() {
    const root = document.getElementById("member-filter");
    if (!root) return; // The shared frame owns the placement of this control.
    const handle = state.memberFilter;
    root.hidden = !handle;
    if (!handle) {
      root.replaceChildren();
      return;
    }
    const viewer = effectivePersonHandle();
    const label = memberFilterLabel(state, handle, viewer);
    replaceSidebarKeepingFocus(root, [
      el("button", {
        id: "member-filter-details", type: "button", className: "member-filter-details",
        dataset: { focusKey: "member-filter-details" }, title: label,
        "aria-label": `${label}. Member details`, "aria-haspopup": "dialog",
        onClick: (event) => actions.inspectAgent(handle, event.currentTarget),
      }, el("span", { className: "scope-chip-text" },
        el("span", { className: "member-filter-prefix" }, "From "), `@${displayName(state.view, handle)}`,
        viewShowsDMsTo(state, handle, viewer) ? " + your DMs to them" : "")),
      el("button", {
        type: "button", className: "icon-btn icon-btn-sm member-filter-clear scope-chip-clear",
        dataset: { focusKey: "member-filter-clear" }, "aria-label": "Clear member filter",
        title: "Clear member filter", onClick: (event) => actions.selectMember(handle, event.currentTarget),
      }, svgIcon("close", "icon icon-xs")),
    ]);
  }

  // isPhone reports whether the window is phone-sized. The stylesheet uses
  // the same width for the narrow layout: a drawer for the sidebar, and a
  // header that folds Filter, Timeline and Plan into its More menu.
  function isPhone() {
    return Boolean(window.matchMedia?.("(max-width: 767px)")?.matches);
  }

  // visibleHeaderControl returns the header control with id, or on a phone
  // the More button, whose menu holds that control there.
  function visibleHeaderControl(id) {
    return document.getElementById(isPhone() ? "more-button" : id);
  }

  // headerMenus pairs each header menu with the button that opens it. Both
  // follow the WAI-ARIA menu button pattern: Enter, Space, Down Arrow or a
  // click opens one on its first item, Up Arrow on its last; the arrow keys,
  // Home and End move; Escape closes it and returns focus to the button; Tab
  // or a click elsewhere closes it.
  const headerMenus = { "filter-menu": "filter-button", "more-menu": "more-button" };

  // openMenu opens the header menu id and focuses its item at index: 0 for
  // the first, -1 for the last.
  function openMenu(id, index) {
    const menu = document.getElementById(id);
    menu.hidden = false;
    document.getElementById(headerMenus[id]).setAttribute("aria-expanded", "true");
    [...menu.children].at(index)?.focus();
  }

  // closeMenu closes the header menu id when it is open, returning focus to
  // its button when the person closed it from the keyboard or chose an item.
  function closeMenu(id, returnFocus) {
    const menu = document.getElementById(id);
    if (!menu || menu.hidden) return;
    menu.hidden = true;
    const button = document.getElementById(headerMenus[id]);
    button.setAttribute("aria-expanded", "false");
    if (returnFocus) button.focus();
  }

  // moveInMenu handles the keys of an open header menu. Escape stops there,
  // so it never also dismisses the reply or a question behind it.
  function moveInMenu(menu, ev) {
    const items = [...menu.children];
    const at = items.indexOf(document.activeElement);
    const next = { ArrowDown: at + 1, ArrowUp: at - 1, Home: 0, End: items.length - 1 }[ev.key];
    if (next !== undefined) {
      ev.preventDefault();
      items[(next + items.length) % items.length].focus();
    } else if (ev.key === "Escape") {
      ev.preventDefault();
      ev.stopPropagation();
      closeMenu(menu.id, true);
    } else if (ev.key === "Tab") {
      closeMenu(menu.id, false);
    }
  }

  // wireMenuButton opens the header menu id from its button, filling it first
  // with fill when the menu's items depend on the moment.
  function wireMenuButton(id, fill = () => {}) {
    const menu = document.getElementById(id);
    const button = document.getElementById(headerMenus[id]);
    menu.addEventListener("keydown", (ev) => moveInMenu(menu, ev));
    button.setAttribute("aria-expanded", "false");
    button.addEventListener("click", () => {
      if (!menu.hidden) {
        closeMenu(id, false);
        return;
      }
      fill();
      openMenu(id, 0);
    });
    button.addEventListener("keydown", (ev) => {
      if (ev.key !== "ArrowDown" && ev.key !== "ArrowUp") return;
      ev.preventDefault();
      fill();
      openMenu(id, ev.key === "ArrowUp" ? -1 : 0);
    });
  }

  // menuItem draws choice as an item of a header menu: a radio or checkbox
  // item with its check, or an action with an empty check column for
  // alignment. Choosing it runs pick with the choice and the click.
  function menuItem(choice, pick) {
    return el("button", {
      type: "button",
      className: choice.groupStart ? "filter-menu-item menu-group-start" : "filter-menu-item",
      role: choice.role,
      tabindex: "-1",
      "aria-checked": choice.checked === undefined ? null : String(choice.checked),
      dataset: choice.dataset || {},
      onClick: (ev) => pick(choice, ev),
    }, svgIcon("check", "icon icon-xs filter-menu-check"), choice.label);
  }

  // filterChoices lists All conversations' four filters and its grouping,
  // each with whether it is in effect, for the Filter menu and the More menu.
  function filterChoices() {
    return [
      ...Object.entries(conversationFilters).map(([filter, label]) => ({
        label,
        role: "menuitemradio",
        checked: state.conversationFilter === filter,
        dataset: { filter },
        choose: () => chooseConversationFilter(filter),
      })),
      {
        label: "Group by conversation",
        role: "menuitemcheckbox",
        checked: state.selectedTarget?.kind === "conversations" && Boolean(state.overviewGrouped),
        dataset: { overview: "grouped" },
        groupStart: true,
        choose: toggleGrouping,
      },
    ];
  }

  // moreChoices lists what the header's More menu offers. On a phone it holds
  // the header controls the narrow header folds away: on All conversations
  // its filters and grouping, then Timeline and Plan when the open view has
  // them, then Add agent whenever the sidebar offers it. At every width it
  // ends with Close channel in a channel that can close, the channel's own
  // action.
  function moreChoices() {
    const phone = isPhone();
    const filters = phone && !document.getElementById("filter-anchor").hidden ? filterChoices() : [];
    const panes = [];
    if (phone && !document.getElementById("btn-toggle-map").hidden) {
      panes.push({ label: "Timeline", role: "menuitemcheckbox", checked: !state.mapCollapsed, choose: () => actions.toggleMap() });
    }
    if (phone && !document.getElementById("btn-toggle-plan").hidden) {
      panes.push({
        label: "Plan",
        role: "menuitemcheckbox",
        checked: Boolean(state.planOpen),
        choose: (ev) => actions.togglePlan(undefined, { viaKeyboard: ev?.detail === 0 }),
      });
    }
    if (filters.length && panes.length) panes[0].groupStart = true;
    // The sidebar's Add agent is the one owner of where an agent can be
    // added; on a phone its drawer may be out of reach, so More repeats it.
    const launch = phone && !document.getElementById("add-channel-agent").hidden ? [{
      label: "Add agent",
      role: "menuitem",
      groupStart: filters.length + panes.length > 0,
      choose: () => window.ChorusAgentLaunch.open(document.getElementById("more-button")),
    }] : [];
    const close = window.ChorusChannelClose?.offered() ? [{
      label: "Close channel…",
      role: "menuitem",
      groupStart: filters.length + panes.length + launch.length > 0,
      choose: () => window.ChorusChannelClose.open(document.getElementById("more-button")),
    }] : [];
    return [...filters, ...panes, ...launch, ...close];
  }

  // fillMoreMenu draws the More menu's choices. Choosing one returns focus to
  // the More button, unless the choice moves it, as opening Plan from the
  // keyboard or Close channel does.
  function fillMoreMenu() {
    const pick = (choice, ev) => {
      closeMenu("more-menu", false);
      document.getElementById("more-button").focus();
      choice.choose(ev);
    };
    document.getElementById("more-menu").replaceChildren(...moreChoices().map((choice) => menuItem(choice, pick)));
  }

  // syncMoreButton shows the More button while its menu would list
  // something, and closes an open More menu that would list nothing.
  function syncMoreButton() {
    const anchor = document.getElementById("more-anchor");
    anchor.hidden = moreChoices().length === 0;
    if (anchor.hidden) closeMenu("more-menu", false);
  }

  // toggleGrouping switches All conversations between its feed and its
  // conversations grouped one row each, opening All conversations first.
  function toggleGrouping() {
    closeMenu("filter-menu", false);
    const enteringGrouped = state.selectedTarget?.kind !== "conversations" || !state.overviewGrouped;
    if (state.selectedTarget?.kind !== "conversations") {
      openTarget({ kind: "conversations" });
    }
    state.overviewGrouped = enteringGrouped;
    if (enteringGrouped) clearComposeDestination();
    renderAll({ forceBottom: !state.overviewGrouped });
    document.getElementById("conversation-list").scrollTop = 0;
    visibleHeaderControl("filter-button").focus();
  }

  // chooseConversationFilter shows filter's conversations in All
  // conversations, keeping the sender and search filters and the grouping.
  // Focus lands on the Filter button, from a menu item or from the chip's ×,
  // which the new filter removes.
  function chooseConversationFilter(filter) {
    closeMenu("filter-menu", false);
    state.conversationFilter = filter;
    clearComposeDestination();
    openTarget({ kind: "conversations" });
    renderAll({ forceBottom: !state.overviewGrouped });
    document.getElementById("conversation-list").scrollTop = 0;
    visibleHeaderControl("filter-button").focus();
  }

  // renderScopeChips updates the chosen-filter and search chips so every
  // narrowing filter can be cleared in place. A filter chosen in the Filter
  // menu shows as one chip, such as "Channels ×"; its × shows every
  // conversation again.
  function renderScopeChips() {
    const filterChip = document.getElementById("filter-chip");
    const chosen = state.selectedTarget?.kind === "conversations" && state.conversationFilter !== "all"
      ? conversationFilters[state.conversationFilter] : "";
    filterChip.hidden = !chosen;
    if (!chosen) {
      filterChip.replaceChildren();
    } else {
      replaceSidebarKeepingFocus(filterChip, [
        el("span", { className: "scope-chip-label" },
          el("span", { className: "scope-chip-text", textContent: chosen })),
        el("button", {
          type: "button",
          className: "icon-btn icon-btn-sm scope-chip-clear",
          dataset: { focusKey: "filter-chip-clear" },
          "aria-label": `Clear the ${chosen} filter`,
          title: `Clear the ${chosen} filter`,
          onClick: () => {
            chooseConversationFilter("all");
          },
        }, svgIcon("close", "icon icon-xs")),
      ]);
    }

    const searchChip = document.getElementById("search-chip");
    if (searchChip) {
      const query = String(state.searchQuery || "");
      const showSearch = Boolean(state.view) && query.length > 0;
      searchChip.hidden = !showSearch;
      if (!showSearch) {
        searchChip.replaceChildren();
      } else {
        const summary = `“${query}”`;
        replaceSidebarKeepingFocus(searchChip, [
          el("button", {
            type: "button",
            className: "scope-chip-action",
            dataset: { focusKey: "search-chip-edit" },
            title: `Search filter: ${query}`,
            "aria-label": `Edit search filter ${query}`,
            onClick: () => {
              state.searchOpen = true;
              renderSidebar(effectivePersonHandle());
              document.getElementById("search-input")?.focus();
            },
          }, summary),
          el("button", {
            type: "button",
            className: "icon-btn icon-btn-sm scope-chip-clear",
            dataset: { focusKey: "search-chip-clear" },
            "aria-label": "Clear search filter",
            title: "Clear search filter",
            onClick: () => closeSearch(true),
          }, svgIcon("close", "icon icon-xs")),
        ]);
      }
    }
  }

  // The overview groups retained messages by the place a reader can open.
  // Seeing a preview never marks a conversation read or chooses a recipient.
  function renderConversations(handle, attention) {
    const overview = document.getElementById("conversations");
    const back = document.getElementById("open-conversations");
    const channels = navigationChannels();
    const showing = state.selectedTarget?.kind === "conversations";
    const grouped = showing && Boolean(state.overviewGrouped);
    const unfilteredAll = showing
      && state.conversationFilter === "all"
      && !state.memberFilter
      && !state.searchQuery
      && !grouped;
    const nav = document.getElementById("nav-conversations");
    nav.hidden = !state.view || !hasProjectHome(channels, state.pairedDMs);
    nav.classList.toggle("active", unfilteredAll);
    if (unfilteredAll) nav.setAttribute("aria-current", "page");
    else nav.removeAttribute("aria-current");
    back.hidden = unfilteredAll || nav.hidden;
    document.getElementById("stage-header").classList.toggle("has-back", !back.hidden);

    // The Filter menu, with its grouping, belongs to All conversations. The
    // strip under the header shows only the filters in effect, each as a chip
    // that clears it; the sender and search chips show wherever they apply.
    const filtered = showing && state.conversationFilter !== "all";
    document.getElementById("conversation-filters").hidden = !state.view
      || !(filtered || state.memberFilter || state.searchQuery);
    renderScopeChips();
    document.getElementById("filter-anchor").hidden = !showing;
    document.getElementById("filter-button").classList.toggle("is-filtered", filtered || grouped);
    if (!showing) closeMenu("filter-menu", false);
    for (const item of document.getElementById("filter-menu").children) {
      item.setAttribute("aria-checked", String(item.dataset.overview
        ? grouped : item.dataset.filter === state.conversationFilter));
    }

    overview.hidden = !grouped;
    const list = document.getElementById("conversation-list");
    list.hidden = !grouped;
    document.getElementById("message-stream").hidden = grouped;
    if (!grouped) {
      if (list.childNodes.length) list.replaceChildren();
      return;
    }
    const unseen = new Map((viewerAttention(handle)?.conversations || []).map((item) =>
      [seenTargetKey(item.position), item]));
    const rows = [];
    for (const channel of channels) {
      add({ kind: "channel", name: channel.name }, channel.name, channel.messages,
        attention.byChannel.has(channel.name));
    }
    for (const pair of state.pairedDMs) {
      add(pairForHandles(pair.a, pair.b),
        dmDisplayLabel(pair, handle), pair.messages, attention.byDMPair.has(pair.pairKey));
    }
    rows.sort((a, b) => b.time - a.time || compareHandles(a.key, b.key));
    const buttons = rows.map(({ target, key, label, group, last, question }) => {
      const counter = unseen.get(key);
      const kind = { channels: "Channel", mine: "Direct message", team: "Team DM" }[group];
      const icon = group === "channels" ? svgIcon("hash") : svgIcon(group === "mine" ? "direct" : "team");
      let previewNodes;
      if (!last) {
        previewNodes = [channels.find((ch) => ch.name === label)?.draft ? "Unsent draft" : "No messages yet"];
      } else if (last.sender === handle) {
        previewNodes = ["You: ", window.ChorusStream.formattedPreview(last.text)];
      } else {
        const senderColor = agentColorClass(last.sender, last.model || (last.human ? "human" : ""));
        const senderBtn = el("button", {
          type: "button",
          className: `conversation-sender-btn ${senderColor}`.trim(),
          dataset: { focusKey: `overview-sender:${key}`, senderHandle: last.sender },
          "aria-label": `Direct message @${displayName(state.view, last.sender)}`,
          onClick: (ev) => {
            ev.stopPropagation();
            actions.addressDM(last.sender, { anchor: ev.currentTarget, event: ev });
          },
        }, `@${sentName(last)}`);
        actions.bindMemberPreview(last.sender, senderBtn);
        previewNodes = [senderBtn, ": ", window.ChorusStream.formattedPreview(last.text)];
      }
      const openRow = (ev) => {
        if (!openConversation(target, { event: ev, revealQuestion: Boolean(question) })) {
          focusConversation();
        }
      };
      return el("div", {
        className: `conversation-row ${group}`,
        onClick: (ev) => {
          if (ev.target?.closest?.("button")) return;
          openRow(ev);
        },
      }, el("span", { className: "conversation-icon", "aria-hidden": "true" }, icon),
      el("span", { className: "conversation-copy" },
        el("span", { className: "conversation-label" }, kind,
          question ? el("strong", { className: "question-notice" }, "Question for you") : null),
        el("button", {
          type: "button",
          className: "conversation-open-btn",
          dataset: { navKey: key, focusKey: `overview:${key}` },
          onClick: openRow,
        }, el("strong", { className: "conversation-name" }, label)),
        el("span", { className: "conversation-preview" }, ...previewNodes)),
      el("span", { className: "conversation-when" },
        last ? window.ChorusStream.localTime(last.sent_at_ms) : null,
        counter ? el("span", { className: "attention-pill", "aria-label": unseenLabel(counter.count) }, String(counter.count)) : null));
    });
    if (!buttons.length) buttons.push(el("p", { className: "conversation-empty" },
      state.memberFilter ? "No matching messages."
        : state.searchQuery ? "No messages match this search." : "No conversations in this group yet."));
    replaceSidebarKeepingFocus(list, buttons);

    // Departure notices stay in the original timeline. Opening the overview
    // after a team signs off still shows what people last said.
    function add(target, label, messages, question) {
      const group = conversationGroup(target, handle);
      if (state.conversationFilter !== "all" && state.conversationFilter !== group) return;
      const last = (messages || []).findLast((message) => !window.ChorusStream.writtenByChorus(message) &&
        matchesMember(target.name || message.target, message, state.memberFilter, handle) &&
        matchesSearch(target.name || message.target, message, state.searchQuery));
      if (!last && (state.searchQuery || state.memberFilter)) return;
      rows.push({ target, key: sidebarTargetKey(target), label, group, last, question, time: last?.sent_at_ms || 0 });
    }
  }

  // renderSidebar updates the workspace header/picker, search toggle,
  // channel navigation, Direct Messages, and live Team roster.
  function renderSidebar(handle, pendingAttention = state.view ? computeAttention(state.view, handle) : null) {
    const workspaceBar = document.getElementById("sidebar-workspace-bar");
    const singleLabel = document.getElementById("swarm-single");
    const picker = document.getElementById("swarm-picker");
    const select = document.getElementById("swarm-select");
    updateSendButtonState();

    const allSwarms = new Set(state.swarms);
    if (state.activeSwarm) allSwarms.add(state.activeSwarm);
    const sortedSwarms = Array.from(allSwarms).sort();
    const swarmListKey = sortedSwarms.length > 0 ? sortedSwarms.join(",") : "__empty__";
    const attention = viewerAttention(handle);
    const unseen = new Map(
      (attention?.conversations || []).map((counter) => [seenTargetKey(counter.position), counter])
    );

    if (workspaceBar) workspaceBar.hidden = sortedSwarms.length === 0;
    if (singleLabel) {
      const showSingle = sortedSwarms.length === 1;
      singleLabel.hidden = !showSingle;
      if (showSingle) {
        singleLabel.textContent = sortedSwarms[0];
        singleLabel.title = sortedSwarms[0];
      }
    }
    if (picker) picker.hidden = sortedSwarms.length <= 1;
    if (select) {
      select.disabled = sortedSwarms.length === 0;
      if (select.dataset.swarmListKey !== swarmListKey) {
        select.dataset.swarmListKey = swarmListKey;
        if (sortedSwarms.length === 0) {
          select.replaceChildren(el("option", { value: "", selected: true }, "No projects"));
        } else {
          select.replaceChildren(...sortedSwarms.map((s) => el("option", { value: s, selected: s === state.activeSwarm }, s)));
        }
      } else if (state.activeSwarm && select.value !== state.activeSwarm) {
        select.value = state.activeSwarm;
      }
    }
    renderLiveStatus();

    const channels = navigationChannels();
    const archives = archivedChannels();
    const agents = state.view?.agents || [];
    const pairedDMs = state.pairedDMs || [];
    const openArchive = state.selectedTarget?.kind === "channel"
      ? archives.find((ch) => ch.name === state.selectedTarget.name) : null;
    const totalMsgs = (openArchive ? openArchive.messages?.length || 0 : channels.reduce((n, c) => n + (c.messages?.length || 0), 0))
      + (state.view?.inboxes || []).reduce((n, i) => n + (i.messages?.length || 0), 0);

    // Keep message filter tucked behind the header search button or "/" unless active.
    const canSearch = Boolean(state.view) && totalMsgs > 0;
    const searchVisible = canSearch && (state.searchOpen || Boolean(state.searchQuery));
    const toggleSearchBtn = document.getElementById("btn-toggle-search");
    if (toggleSearchBtn) {
      toggleSearchBtn.hidden = !canSearch;
      toggleSearchBtn.setAttribute("aria-expanded", String(searchVisible));
    }
    const searchBox = document.getElementById("sidebar-search") || document.querySelector(".sidebar-search");
    if (searchBox) {
      const hadFocusInSearch = Boolean(!searchVisible && document.activeElement && searchBox.contains(document.activeElement));
      searchBox.hidden = !searchVisible;
      if (hadFocusInSearch) {
        if (toggleSearchBtn && !toggleSearchBtn.hidden) toggleSearchBtn.focus?.({ preventScroll: true });
        else document.getElementById("active-title")?.focus?.({ preventScroll: true });
      }
    }

    // 1. Channels Nav. One channel is no choice: it is the view while open,
    // and All conversations, its message labels and Filter reach it otherwise.
    // It is listed only when nothing else leads back to it. A first post's
    // channel, not created yet, stays listed: no feed shows it.
    const primaryNav = document.getElementById("primary-nav");
    if (primaryNav) {
      const only = channels.length === 1 && (state.view?.channels || []).length === 1 ? channels[0] : null;
      const folded = foldedChannel();
      const onlyChannelReachable = Boolean(folded)
        || Boolean(only && state.selectedTarget?.kind === "channel" && state.selectedTarget.name === only.name);
      const showChannels = archives.length > 0 || (Boolean(state.view) && channels.length > 0 && !onlyChannelReachable);
      // A folded channel's attention shows on All conversations, where its
      // messages are read.
      const home = document.getElementById("nav-conversations");
      home.querySelector(".attention-pill")?.remove();
      home.querySelector(".question-pill")?.remove();
      const foldedCount = folded ? unseen.get(sidebarTargetKey({ kind: "channel", name: folded.name }))?.count || 0 : 0;
      const foldedQuestion = Boolean(folded && pendingAttention?.byChannel.has(folded.name));
      home.classList.toggle("has-attention", foldedCount > 0 || foldedQuestion);
      if (foldedCount > 0) {
        home.setAttribute("aria-label", `All conversations, ${unseenLabel(foldedCount)} in ${folded.name}`);
        home.append(el("span", { className: "attention-pill", "aria-hidden": "true", title: unseenLabel(foldedCount) },
          String(foldedCount)));
      } else if (foldedQuestion) {
        home.setAttribute("aria-label", `All conversations, question for you in ${folded.name}`);
        home.append(el("span", { className: "question-pill", "aria-hidden": "true", title: "Question for you" }, "?"));
      } else {
        home.removeAttribute("aria-label");
      }
      document.getElementById("channel-section").hidden = !showChannels;
      primaryNav.hidden = !showChannels;
      if (!showChannels) {
        const hadFocus = primaryNav.contains(document.activeElement);
        primaryNav.replaceChildren();
        if (hadFocus) focusConversation();
      } else {
        const rows = channels.map((ch) => {
          const isActive = state.selectedTarget?.kind === "channel" && state.selectedTarget.name === ch.name;
          const target = { kind: "channel", name: ch.name };
          const navKey = sidebarTargetKey(target);
          const counter = unseen.get(navKey);
          const chAttn = counter?.count || 0;
          const hasQuestion = Boolean(pendingAttention?.byChannel.has(ch.name));
          const closing = ch.lifecycle?.kind === "closing";
          const detail = chAttn > 0 ? unseenLabel(chAttn) : hasQuestion ? "question for you" : "";
          return el("button", {
            type: "button",
            className: `nav-item${isActive ? " active" : ""}${chAttn > 0 || hasQuestion ? " has-attention" : ""}`,
            dataset: { navKey },
            "aria-label": closing || detail ? [ch.name, closing ? "closing" : "", detail].filter(Boolean).join(", ") : null,
            onClick: (ev) => openConversation(target, { event: ev, revealQuestion: hasQuestion }),
          },
          svgIcon("hash", "icon icon-sm nav-icon"),
          el("span", { className: "nav-label", title: ch.name }, ch.name.replace(/^#/, "")),
          ch.draft ? el("span", {}, "Draft") : null,
          closing ? el("span", { className: "channel-nav-status" }, "Closing") : null,
          chAttn > 0
            ? el("span", { className: "attention-pill", "aria-hidden": "true", title: unseenLabel(chAttn) }, String(chAttn))
            : hasQuestion
              ? el("span", { className: "question-pill", "aria-hidden": "true", title: "Question for you" }, "?")
              : null);
        });
        if (archives.length > 0) renderArchivedNavigation(primaryNav, rows, archives, openArchive);
        else {
          const archiveFocused = document.activeElement && primaryNav.contains(document.activeElement)
            && (document.activeElement.dataset?.focusKey === "archive-channels"
              || document.activeElement.closest?.("#archived-channel-list"));
          replaceSidebarKeepingFocus(primaryNav, rows);
          if (archiveFocused && !primaryNav.contains(document.activeElement)) focusConversation();
        }
      }
    }

    // On a phone, the menu button, or the back arrow that replaces it in a
    // conversation, shows a dot while something waits for the person.
    const hasAnyQuestion = Boolean(pendingAttention && (pendingAttention.byChannel.size > 0 || pendingAttention.byDMPair.size > 0));
    for (const id of ["mobile-attention-dot", "back-attention-dot"]) {
      document.getElementById(id).hidden = unseen.size === 0 && !hasAnyQuestion;
    }

    // 2. Roster: current participants and a disclosure for former members.
    // Label the section "Agents" when every listed entry is an agent, and
    // "Participants" when another human participant appears alongside them.
    const teamList = document.getElementById("team-list");
    // Only the person's exact handle is left out: Sam is someone else to sam.
    const rosterAgents = agents
      .filter((a) => !(a.model === "human" && a.handle === handle))
      .sort((a, b) => compareHandles(a.handle, b.handle));
    const departed = [...(state.view?.departed || [])]
      .sort((a, b) => b.last_seen_unix - a.last_seen_unix || compareHandles(a.handle, b.handle));
    const teamHeading = document.getElementById("team-heading");
    if (teamHeading) {
      const hasOtherHumans = rosterAgents.some((a) => a.model === "human")
        || departed.some((d) => d.model === "human");
      teamHeading.textContent = hasOtherHumans ? "Participants" : "Agents";
    }
    if (teamList) renderTeam(teamList, rosterAgents, departed);

    // 3. Direct Messages (shown when DMs exist or when a DM conversation is open)
    const dmSection = document.getElementById("dm-section");
    const dmNav = document.getElementById("dm-nav");
    const displayPairs = [...pairedDMs];
    if (state.selectedTarget?.kind === "dm" && !displayPairs.some((p) => p.pairKey === state.selectedTarget.pairKey)) {
      displayPairs.unshift({
        pairKey: state.selectedTarget.pairKey,
        a: state.selectedTarget.a,
        b: state.selectedTarget.b,
        messages: [],
      });
    }
    dmSection.hidden = displayPairs.length === 0;
    const mine = [];
    const others = [];
    for (const pair of displayPairs) {
      (dmPeer(pair, handle) ? mine : others).push(pair);
    }
    // Five recent rows leave the roster within reach on a laptop. Older
    // threads with unseen messages, an unanswered question, and the current
    // selection stay visible.
    const visible = [];
    const earlier = [];
    for (const [i, pair] of mine.entries()) {
      const show = i < 5 || unseen.has(`dm:${pair.pairKey}`) ||
        Boolean(pendingAttention?.byDMPair.has(pair.pairKey)) || pair.pairKey === state.selectedTarget?.pairKey;
      (show || state.earlierDMsOpen ? visible : earlier).push(pair);
    }
    const rows = visible.map(conversation);
    if (earlier.length || (state.earlierDMsOpen && mine.length > 5)) {
      rows.push(disclosure("earlierDMsOpen", state.earlierDMsOpen ? "Show fewer" : `Earlier messages (${earlier.length})`));
    }
    if (others.length) {
      rows.push(disclosure("teamConversationsOpen", `Team DMs (${others.length})`));
      for (const pair of others) {
        if (state.teamConversationsOpen || pair.pairKey === state.selectedTarget?.pairKey) rows.push(conversation(pair));
      }
    }
    replaceSidebarKeepingFocus(dmNav, rows);

    // Open only the requested group. No conversation is read by expanding it.
    function disclosure(key, label) {
      return el("button", {
        type: "button", className: "nav-item dm-disclosure", dataset: { focusKey: key },
        "aria-expanded": String(state[key]),
        onClick: () => {
          state[key] = !state[key];
          renderSidebar(effectivePersonHandle());
        },
      }, svgIcon("chevronRight", "icon icon-xs"), label);
    }

    // A personal conversation names just the other person. A conversation
    // the viewer follows from the outside names both participants.
    function conversation(pair) {
      const target = { kind: "dm", pairKey: pair.pairKey, a: pair.a, b: pair.b };
      const navKey = sidebarTargetKey(target);
      const counter = unseen.get(navKey);
      const hasQuestion = Boolean(pendingAttention?.byDMPair.has(pair.pairKey));
      const label = dmDisplayLabel(pair, handle);
      const active = isSameTarget(state.selectedTarget, target);
      return el("button", {
        type: "button",
        className: `nav-item dm-nav-item${active ? " active" : ""}${counter || hasQuestion ? " has-attention" : ""}`,
        dataset: { navKey },
        "aria-current": active ? "page" : null,
        "aria-label": counter ? `${label}, ${unseenLabel(counter.count)}` : hasQuestion ? `${label}, question for you` : null,
        onClick: (ev) => openConversation(target, { event: ev, revealQuestion: hasQuestion }),
      }, el("span", { className: "nav-label", title: label }, label),
      counter
        ? el("span", { className: "attention-pill", "aria-hidden": "true", title: unseenLabel(counter.count) }, String(counter.count))
        : hasQuestion
          ? el("span", { className: "question-pill", "aria-hidden": "true", title: "Question for you" }, "?")
          : null);
    }
  }

  // dmDisplayLabel names the current peer, or both people in a Team DM.
  function dmDisplayLabel(pair, viewer) {
    const peer = dmPeer(pair, viewer);
    return peer ? `@${displayName(state.view, peer)}`
      : `@${displayName(state.view, pair.a)} ↔ @${displayName(state.view, pair.b)}`;
  }

  // renderArchivedNavigation keeps the selected archive open when its sidebar group is collapsed.
  function renderArchivedNavigation(nav, rows, archives, openArchive) {
    const expanded = state.archivedChannelsOpen;
    const active = document.activeElement;
    const focused = active && nav.contains(active);
    const focusedArchive = focused && archives.some((ch) => active.dataset?.navKey === `channel:${ch.name}`);
    const focusedInsideList = focused && active.closest?.("#archived-channel-list");
    const activeRows = new Set([...nav.children].map((row) => row.dataset?.navKey));
    const moved = archives.find((ch) => activeRows.has(`channel:${ch.name}`));
    const toggle = el("button", {
      type: "button", className: `nav-item dm-disclosure${openArchive && !expanded ? " active" : ""}`,
      dataset: { focusKey: "archive-channels" },
      "aria-controls": "archived-channel-list", "aria-expanded": String(expanded),
      "aria-current": openArchive && !expanded ? "location" : null,
      onClick: () => {
        state.archivedChannelsOpen = !expanded;
        try {
          localStorage.setItem(`chorus_archives:${state.activeSwarm}`, String(!expanded));
        } catch {
          // The open workspace still keeps the person's disclosure choice.
        }
        renderSidebar(effectivePersonHandle());
      },
    }, svgIcon("chevronRight", "icon icon-xs"), `Archived · ${archives.length}`);
    const list = el("div", { id: "archived-channel-list", hidden: !expanded, className: "sidebar-nav archived-channel-list" },
      expanded ? archives.map((ch) => {
        const target = { kind: "channel", name: ch.name };
        return el("button", {
          type: "button", className: `nav-item${openArchive === ch ? " active" : ""}`,
          dataset: { navKey: sidebarTargetKey(target) }, "aria-current": openArchive === ch ? "page" : null,
          onClick: (event) => openConversation(target, { event }),
        }, svgIcon("hash", "icon icon-sm nav-icon"),
        el("span", { className: "nav-label", title: ch.name }, ch.name.slice(1)));
      }) : []);
    replaceSidebarKeepingFocus(nav, [...rows, toggle, list]);
    const liveToggle = nav.querySelector('[data-focus-key="archive-channels"]');
    if ((focusedArchive || focusedInsideList) && !nav.contains(document.activeElement)) {
      liveToggle.focus({ preventScroll: true });
    }
    if (moved && !focused && !window.matchMedia("(prefers-reduced-motion: reduce)").matches) {
      const movedRow = expanded ? list.querySelector(`[data-nav-key="channel:${moved.name}"]`) : liveToggle;
      movedRow?.animate?.([{ opacity: 0.55, transform: "translateY(-4px)" }, { opacity: 1, transform: "translateY(0)" }],
        { duration: 180, easing: "ease-out" });
    }
  }

  // renderTeam keeps inactive agents visible alongside active ones and folds
  // former members without unread mentions into a disclosure.
  function renderTeam(list, present, departed) {
    const rows = present.map(teamRow);
    const formerWithoutUnread = [];
    for (const member of departed) {
      if (member.gone === "expired" || member.unread_mentions > 0) rows.push(teamRow(member));
      else formerWithoutUnread.push(member);
    }
    if (formerWithoutUnread.length > 0) {
      const expanded = state.departedTeamOpen;
      const label = `${formerWithoutUnread.length} former ${formerWithoutUnread.length === 1 ? "member" : "members"}`;
      rows.push(el("li", {},
        el("button", {
          type: "button",
          className: "team-row-btn team-departed-toggle",
          dataset: { focusKey: "team-departed-toggle" },
          "aria-controls": "team-departed",
          "aria-expanded": String(expanded),
          onClick: () => {
            state.departedTeamOpen = !state.departedTeamOpen;
            renderSidebar(effectivePersonHandle());
            window.ChorusStream?.syncAgentPopover?.(document.getElementById("agent-details"));
          },
        }, svgIcon("chevronRight", "icon icon-xs"), label),
        el("ul", { id: "team-departed", className: "team-list", role: "list", hidden: !expanded },
          expanded ? formerWithoutUnread.map(teamRow) : [])));
    }
    if (rows.length === 0) rows.push(el("li", { className: "team-empty" }, "No agents connected yet"));
    replaceSidebarKeepingFocus(list, rows);
  }

  // teamRow builds one roster row. A present agent shows its role, or its
  // model when it gave none, beside what Chorus knows of its attention:
  // "Tech Lead · listening". An agent that has not read messages addressed
  // to it shows how many and how old the oldest is in place of its role, so
  // a mention nobody is reading stands out without a badge; a pending
  // request that it leave a channel does too. Either puts its attention on
  // a line of its own. Inactive members show their last activity. Members
  // who left are dimmed and show when they left.
  function teamRow(member) {
    const name = displayName(state.view, member.handle);
    const isHuman = member.model === "human";
    const identity = resolveIdentity(member.handle, member.model || "", isHuman);
    const left = member.gone === "left";
    const listening = Boolean(member.watching_on_this_server);
    const wakeProblem = member.gone ? "" : window.ChorusStream.wakeProblemSummary(member);
    const unread = window.ChorusStream?.unreadMentionsSummary?.(member, true) || "";
    const unreadTitle = window.ChorusStream?.unreadMentionsSummary?.(member) || "";
    const about = member.role || (member.model && !isHuman ? member.model : "");
    const presence = member.gone || isHuman ? "" : window.ChorusStream.presenceWord(member);
    const membershipStatus = member.gone ? window.ChorusStream.goneSummary(member) : "";
    // A pending request that the member leave a channel says so in place of
    // its role. Its unread count comes first: the request line itself is
    // one until the agent reads it.
    const leaving = member.gone ? null : window.ChorusStream.leaveSummary(state.view, member.handle);
    const statusTitle = (membershipStatus || (isHuman
      ? "Human participant"
      : listening
        ? "Present · listening for messages"
        : "Present · registered")) + (wakeProblem ? ` · ${wakeProblem}` : "");
    const statusClass = left ? "is-gone" : isHuman ? "is-human" : (listening ? "is-online" : "is-idle");

    const avatar = el("span", { className: `team-avatar ${agentColorClass(member.handle, member.model)}`, "aria-hidden": "true" });
    if (identity.iconUrl && !isHuman) {
      const img = document.createElement("img");
      img.className = `agent-brand-logo provider-${identity.provider}`.trim();
      img.src = identity.iconUrl;
      img.alt = "";
      img.addEventListener("error", () => { avatar.textContent = name.slice(0, 2); });
      avatar.appendChild(img);
    } else {
      avatar.textContent = name.slice(0, 2);
    }

    const button = el("button", {
      type: "button",
      className: "team-row-btn",
      dataset: { focusKey: `team:${member.handle}` },
      "aria-pressed": String(state.memberFilter === member.handle),
      onClick: (ev) => {
        actions.selectMember(member.handle, ev.currentTarget);
        // When the row just addressed its agent in Send to, the person can
        // write at once. Touch keeps the on-screen keyboard closed.
        const textarea = document.getElementById("send-text");
        if (state.filterRecipient?.target && !textarea.disabled && !isTouchActivation(ev)) {
          textarea.focus({ preventScroll: true });
        }
      },
    },
      avatar,
      el("span", { className: "team-row-main" },
        el("span", { className: "team-row-top" },
          el("span", { className: "team-handle" }, `@${name}`),
          el("span", { className: `team-status ${statusClass}`, title: statusTitle },
            el("span", { className: "team-status-dot", "aria-hidden": "true" }))),
        membershipStatus ? el("span", { className: "team-role", title: membershipStatus }, membershipStatus) : null,
        ...teamRowLines({ about: membershipStatus ? "" : about, presence, unread, unreadTitle, leaving })));
    actions.bindMemberPreview(member.handle, button);
    return el("li", { className: `team-item${left ? " is-departed" : ""}` }, button);
  }

  // teamRowLines lays out a roster row's text under its handle. An unread
  // count or a leave request takes the role's place and puts presence on
  // its own line; otherwise role and presence share one line.
  function teamRowLines({ about, presence, unread, unreadTitle, leaving }) {
    const line = (className, text, title = text) => el("span", { className, title }, text);
    const exception = unread
      ? line("team-role is-unread", unread, unreadTitle)
      : leaving ? line("team-role is-leaving", leaving.label, leaving.detail) : null;
    if (exception) return [exception, presence ? line("team-role", presence) : null];
    if (!about || !presence) return [about || presence ? line("team-role", about || presence) : null];
    // The role gives way on a narrow row, so the presence word stays readable.
    return [el("span", { className: "team-role team-role-pair", title: `${about} · ${presence}` },
      el("span", { className: "team-role-about" }, about),
      el("span", { className: "team-role-presence" }, ` · ${presence}`))];
  }

  // prefersReducedMotion reports whether the OS/user requests reduced motion.
  function prefersReducedMotion() {
    return Boolean(window.matchMedia?.("(prefers-reduced-motion: reduce)")?.matches);
  }

  // cancelSmoothBottomScroll aborts an in-flight programmatic smooth scroll to
  // the bottom immediately when the reader scrolls upward or navigates to a turn.
  function cancelSmoothBottomScroll(streamEl, { syncPin = true } = {}) {
    if (!smoothBottomScroll.active) return;
    smoothBottomScroll.token++;
    if (smoothBottomScroll.cleanup) {
      smoothBottomScroll.cleanup();
      smoothBottomScroll.cleanup = null;
    }
    smoothBottomScroll.active = false;
    smoothBottomScroll.targetMax = 0;
    if (streamEl) {
      if (typeof streamEl.scrollTo === "function") {
        streamEl.scrollTo({ top: streamEl.scrollTop, behavior: "auto" });
      }
      if (syncPin) {
        // The reader interrupted the glide (wheel, touch, keyboard, or scrollbar press), so
        // stay pinned only when already within BOTTOM_PIN_THRESHOLD_PX of the bottom.
        const dist = Math.max(0, streamEl.scrollHeight - streamEl.scrollTop - streamEl.clientHeight);
        state.pinnedToBottom = dist <= BOTTOM_PIN_THRESHOLD_PX;
        if (state.pinnedToBottom) state.hasNewBelow = false;
        lastStreamScrollTop = streamEl.scrollTop;
        updateJumpLatestButton({ fromScroll: false });
      }
    }
  }

  // scrollStreamToBottom pins #message-stream to the bottom either instantly
  // (initial load, target switch, resize, reduced motion) or smoothly (new
  // message arrival, jumpToLatest), settling via scrollTo()'s returned Promise
  // with a scrollend + idle fallback for older engines.
  function scrollStreamToBottom(streamEl, smooth = false) {
    if (!streamEl) return;
    const maxScroll = Math.max(0, streamEl.scrollHeight - streamEl.clientHeight);
    if (smooth && smoothBottomScroll.active && Math.abs(maxScroll - smoothBottomScroll.targetMax) <= 2) {
      // Preserve an already-running smooth glide across intermediate read_seq or
      // heartbeat polls whose content height did not change.
      return;
    }
    if (smoothBottomScroll.cleanup) {
      smoothBottomScroll.cleanup();
      smoothBottomScroll.cleanup = null;
    }
    if (!smooth || prefersReducedMotion() || typeof streamEl.scrollTo !== "function" || maxScroll - streamEl.scrollTop <= 1) {
      smoothBottomScroll.token++;
      smoothBottomScroll.active = false;
      smoothBottomScroll.targetMax = 0;
      streamEl.scrollTop = streamEl.scrollHeight;
      lastStreamScrollTop = streamEl.scrollTop;
      return;
    }

    const token = ++smoothBottomScroll.token;
    smoothBottomScroll.active = true;
    smoothBottomScroll.lastTop = streamEl.scrollTop;
    smoothBottomScroll.targetMax = maxScroll;
    const result = streamEl.scrollTo({ top: streamEl.scrollHeight, behavior: "smooth" });

    const settle = () => {
      if (token !== smoothBottomScroll.token) return;
      if (smoothBottomScroll.cleanup) {
        smoothBottomScroll.cleanup();
        smoothBottomScroll.cleanup = null;
      }
      if (smoothBottomScroll.active) {
        smoothBottomScroll.active = false;
        smoothBottomScroll.targetMax = 0;
        updateJumpLatestButton({ fromScroll: true });
        scheduleSeen();
      }
    };

    if (result && typeof result.then === "function") {
      result.then(settle, settle);
      return;
    }

    let idleTimer = 0;
    const onScroll = () => {
      if (idleTimer) clearTimeout(idleTimer);
      idleTimer = setTimeout(settle, 120);
    };
    smoothBottomScroll.cleanup = () => {
      if (idleTimer) {
        clearTimeout(idleTimer);
        idleTimer = 0;
      }
      streamEl.removeEventListener?.("scrollend", settle);
      streamEl.removeEventListener?.("scroll", onScroll);
    };
    streamEl.addEventListener?.("scrollend", settle, { once: true });
    streamEl.addEventListener?.("scroll", onScroll, { passive: true });
    idleTimer = setTimeout(settle, 120);
  }

  // updateJumpLatestButton updates state.pinnedToBottom from real scroll events
  // and shows the floating ↓ button when scrolled up, filled when new messages
  // arrived below.
  function updateJumpLatestButton({ fromScroll = true } = {}) {
    const btn = document.getElementById("btn-jump-latest");
    const streamEl = document.getElementById("message-stream");
    if (!btn || !streamEl) return;
    if (streamEl.hidden) {
      btn.hidden = true;
      return;
    }
    const maxScroll = Math.max(0, streamEl.scrollHeight - streamEl.clientHeight);
    const dist = Math.max(0, streamEl.scrollHeight - streamEl.scrollTop - streamEl.clientHeight);
    if (window.ChorusStream.hasNewerMessages(streamEl)) {
      state.pinnedToBottom = false;
      lastStreamScrollTop = streamEl.scrollTop;
    } else if (fromScroll) {
      if (smoothBottomScroll.active) {
        if (streamEl.scrollTop < smoothBottomScroll.lastTop - 2) {
          cancelSmoothBottomScroll(streamEl, { syncPin: false });
          state.pinnedToBottom = dist <= BOTTOM_PIN_THRESHOLD_PX;
        } else {
          smoothBottomScroll.lastTop = Math.max(smoothBottomScroll.lastTop, streamEl.scrollTop);
          if (dist <= BOTTOM_PIN_THRESHOLD_PX) {
            if (smoothBottomScroll.cleanup) {
              smoothBottomScroll.cleanup();
              smoothBottomScroll.cleanup = null;
            }
            smoothBottomScroll.active = false;
            smoothBottomScroll.targetMax = 0;
          }
          state.pinnedToBottom = true;
          state.hasNewBelow = false;
        }
      } else if (dist <= BOTTOM_PIN_THRESHOLD_PX) {
        state.pinnedToBottom = true;
        state.hasNewBelow = false;
      } else if (state.pinnedToBottom && streamEl.scrollTop >= lastStreamScrollTop) {
        // The viewport shrank or content grew beneath a pinned reader whose scrollTop
        // did not move up (a queued scroll event measured mid-transition): stay pinned.
        scrollStreamToBottom(streamEl, false);
      } else {
        state.pinnedToBottom = false;
      }
      lastStreamScrollTop = streamEl.scrollTop;
    } else if (maxScroll <= BOTTOM_PIN_THRESHOLD_PX) {
      state.pinnedToBottom = true;
      state.hasNewBelow = false;
    }
    const hasMessages = Boolean(state.lastTailKey);
    streamEl.classList.toggle("is-scrolled-y", (streamEl.scrollTop || 0) > 6);
    btn.hidden = state.pinnedToBottom || !hasMessages;
    const label = state.hasNewBelow ? "Jump to new messages" : "Jump to the latest message";
    btn.setAttribute("aria-label", label);
    btn.title = label;
    const words = btn.querySelector(".jump-latest-words");
    if (words) {
      const visibleWords = state.hasNewBelow ? "New messages" : "Latest";
      if (words.textContent !== visibleWords) words.textContent = visibleWords;
    }
    btn.classList.toggle("has-new", Boolean(state.hasNewBelow));
  }

  // syncModalOverlays coordinates mobile navigation drawer, compact/mobile Plan
  // sheet, backdrop visibility, and inert focus boundaries across viewports.
  function syncModalOverlays() {
    const vw = window.innerWidth || 1280;
    const isMobileNavViewport = vw < 768;
    const isSheetPlanViewport = vw < 960;

    if (!isMobileNavViewport && state.mobileNavOpen) {
      state.mobileNavOpen = false;
    }

    const sidebar = document.getElementById("sidebar");
    const stage = document.getElementById("stage-column");
    const planPane = document.getElementById("plan-pane");
    const backdrop = document.getElementById("sheet-backdrop");
    const openBtn = document.getElementById("btn-open-sidebar");

    const mobileNavModal = isMobileNavViewport && state.mobileNavOpen;
    const paneOpen = Boolean(state.planOpen || state.terminalHandle);
    const mobilePlanModal = isSheetPlanViewport && paneOpen && Boolean(planPane && !planPane.hidden);

    if (sidebar) {
      sidebar.classList.toggle("is-open", mobileNavModal);
      sidebar.inert = isMobileNavViewport ? !mobileNavModal : mobilePlanModal;
    }
    if (openBtn) {
      openBtn.setAttribute("aria-expanded", String(mobileNavModal));
    }
    if (planPane) {
      planPane.classList.toggle("is-sheet", isSheetPlanViewport);
      planPane.inert = !paneOpen || mobileNavModal;
    }
    if (stage) {
      stage.inert = mobileNavModal || mobilePlanModal;
    }
    if (backdrop) {
      backdrop.hidden = !(mobileNavModal || mobilePlanModal);
    }
  }

  // reconcileAwaiting clears the inline waiting indicator once a peer replies
  // (comparing Redis message timestamps/sequences directly without client clock skew).
  function reconcileAwaiting() {
    if (!state.awaiting || !state.view) return;
    if (state.awaiting.swarm !== state.activeSwarm) {
      state.awaiting = null;
      return;
    }
    const [target, seqStr] = state.awaiting.sentKey.split(":");
    const sentSeq = Number(seqStr) || 0;
    // Handles that differ only by case belong to different people and
    // agents: a post from Sam answers sam, and only Codex answers a direct
    // message to Codex.
    const me = state.awaiting.handle;
    if (target.startsWith("#")) {
      const ch = (state.view.channels || []).find((c) => c.name === target);
      // A line Chorus wrote, such as a member leaving, is not an answer, and
      // neither is a line that records an action, such as another person
      // asking an agent to leave, so neither ends the wait.
      if (ch && (ch.messages || []).some((m) => m.seq > sentSeq && window.ChorusStream.canAnswer(m) &&
        m.sender !== me)) {
        state.awaiting = null;
      }
    } else if (target.startsWith("@")) {
      const peer = target.slice(1);
      const answered = (state.view.inboxes || []).some((ib) =>
        ib.recipient === me
        && (ib.messages || []).some((m) => m.sender === peer && m.sent_at_ms >= (state.awaiting.sentAtMs || 0))
      );
      if (answered) state.awaiting = null;
    }
  }

  // targetSigFor builds a stable signature for the active conversation target.
  function targetSigFor(swarm, target) {
    if (!target) return `${swarm}:none`;
    if (target.kind === "channel") return `${swarm}:ch:${target.name}`;
    if (target.kind === "dm") return `${swarm}:dm:${target.pairKey}`;
    if (target.kind === "conversations") {
      return `${swarm}:conversations:${state.conversationFilter}:${state.overviewGrouped ? "grouped" : "feed"}`;
    }
    return `${swarm}:${target.kind}`;
  }

  // stageEls collects the primary conversation stage DOM nodes shared across
  // full renders and O(1) Plan / Timeline toggles.
  function stageEls() {
    const streamEl = document.getElementById("message-stream");
    return {
      scrollEl: streamEl,
      streamEl,
      discussionMapEl: document.getElementById("discussion-map"),
      mapToggleBtn: document.getElementById("btn-toggle-map"),
      planPaneEl: document.getElementById("plan-pane"),
      planToggleBtn: document.getElementById("btn-toggle-plan"),
      detailsEl: document.getElementById("agent-details"),
      titleEl: document.getElementById("active-title"),
      subtitleEl: document.getElementById("active-subtitle"),
    };
  }

  // renderAll reconciles state and updates sidebar, composer, stream, and modal overlays.
  function renderAll(opts = {}) {
    window.ChorusStream.refreshLocalTime();
    state.pairedDMs = buildPairedDMs(state.view?.inboxes || []);
    const handle = effectivePersonHandle();
    const attention = computeAttention(state.view, handle);
    reconcileSelectedTarget(state.view, state.pairedDMs);
    followMemberFilter();
    // A Send to channel that stopped taking posts is let go. Focus follows to
    // Send to only from the composer the person was using.
    const closedDestination = reconcileComposeDestination();
    const inComposer = Boolean(closedDestination) &&
      Boolean(document.getElementById("composer-card")?.contains(document.activeElement));
    // Send that this render turns off under the person's focus, because the
    // channel being read stopped taking posts, hands focus to the unsent text
    // it would have sent. It is read here, before anything disables it.
    const sendButton = document.getElementById("btn-send");
    const onSend = Boolean(sendButton) && document.activeElement === sendButton;
    catchUp?.update();
    const kind = document.getElementById("conversation-kind");
    const selected = state.selectedTarget;
    // Add agent adds to the channel being read. On All conversations and in a
    // direct message it adds to the project's only channel; with several, the
    // person opens one first. A closing or archived channel takes no new
    // agent: Chorus refuses joins.
    const launchable = state.view?.agent_launch_available && state.view.swarm === state.activeSwarm
      ? state.view.channels.filter(channel => channel.lifecycle.kind === "open") : [];
    const launchTarget = selected?.kind === "channel" ? selected.name
      : selected?.kind === "conversations" || selected?.kind === "dm" ? foldedChannel()?.name : null;
    const launchChannel = launchable.find(channel => channel.name === launchTarget);
    window.ChorusAgentLaunch?.render(state.activeSwarm, launchChannel?.name, launchChannel?.generation, state.view?.agents ?? []);
    kind.hidden = !state.view || !["channel", "dm"].includes(selected?.kind) || Boolean(state.planOpen);
    if (!kind.hidden) {
      kind.textContent = selected.kind === "channel" ? "Channel" : dmPeer(selected, handle) ? "Direct message" : "Team DM";
    }
    syncComposerDraft();
    // The draft switch above cleared the box's feedback; this line lasts
    // until the person picks a destination or opens another conversation.
    if (closedDestination) {
      setComposerFeedback(`${closedDestination} stopped taking posts. Your unsent message is kept there.`);
    }
    reconcileAwaiting();
    updateUnseenAndTitle(handle);
    renderMemberFilter();
    renderConversations(handle, attention);
    renderSidebar(handle, attention);
    renderChannelPhase(attention);
    syncComposerUI(attention);
    // Send to shows again only once syncComposerUI ends the reply's hold on it.
    if (inComposer) document.getElementById("btn-sendto-trigger")?.focus({ preventScroll: true });
    else if (onSend && sendButton.hidden) document.getElementById("send-text")?.focus({ preventScroll: true });
    window.ChorusMention?.refresh();

    const streamEl = document.getElementById("message-stream");
    const prevTargetSig = streamEl?.dataset?.targetSig || "";
    const nextTargetSig = targetSigFor(state.activeSwarm, state.selectedTarget);
    const switchedTarget = prevTargetSig !== nextTargetSig;
    const scope = window.ChorusStream?.deriveScope
      ? window.ChorusStream.deriveScope(state)
      : { targetEntries: [], visible: [], tailKey: "" };
    const nextTailKey = scope.tailKey;
    const tailChanged = !switchedTarget && Boolean(nextTailKey) && nextTailKey !== state.lastTailKey;

    let shouldPinBottom = false;
    if (opts.revealSelection || (opts.scrollSnapshot && !opts.scrollSnapshot.atBottom)) {
      cancelSmoothBottomScroll(streamEl, { syncPin: false });
      state.pinnedToBottom = false;
      if (switchedTarget) state.hasNewBelow = false;
    } else if (opts.forceBottom || switchedTarget) {
      if (switchedTarget) cancelSmoothBottomScroll(streamEl, { syncPin: false });
      state.pinnedToBottom = true;
      state.hasNewBelow = false;
      shouldPinBottom = true;
    } else if (state.pinnedToBottom) {
      state.hasNewBelow = false;
      shouldPinBottom = true;
    } else if (state.lastTailKey && nextTailKey && nextTailKey !== state.lastTailKey) {
      state.hasNewBelow = true;
    }
    state.lastTailKey = nextTailKey;

    const smoothBottom = shouldPinBottom && !switchedTarget &&
      (opts.smoothBottom ?? (tailChanged || smoothBottomScroll.active));
    const scrollSnapshot = opts.scrollSnapshot || (!shouldPinBottom && window.ChorusStream?.captureScrollSnapshot
      ? window.ChorusStream.captureScrollSnapshot(streamEl, streamEl)
      : null);
    if (scrollSnapshot) scrollSnapshot.atBottom = false;

    if (window.ChorusStream?.render) {
      window.ChorusStream.render(
        {
          ...stageEls(),
          scope,
          attention,
          scrollSnapshot,
          forceBottom: shouldPinBottom,
          smoothBottom,
          repinMapRight: Boolean(opts.repinMapRight),
          revealSelection: Boolean(opts.revealSelection),
        },
        state,
        actions
      );
    }

    if (opts.revealSelection && state.selectedMessage) {
      const revealedKey = `${state.selectedMessage.target}:${state.selectedMessage.seq}`;
      const maxScroll = streamEl ? Math.max(0, streamEl.scrollHeight - streamEl.clientHeight) : 0;
      if (nextTailKey && revealedKey !== nextTailKey && maxScroll > BOTTOM_PIN_THRESHOLD_PX) {
        state.pinnedToBottom = false;
      } else {
        state.pinnedToBottom = true;
        state.hasNewBelow = false;
      }
    }

    syncMoreButton();
    syncModalOverlays();
    updateJumpLatestButton({ fromScroll: false });
    scheduleMapFollow();
    scheduleSeen();
    const shownSig = targetSigFor(state.activeSwarm, state.selectedTarget);
    if (returnPlace && shownSig !== returnPlace.shownSig) hideReturnPlace();
    if (hiddenPost && (shownSig !== hiddenPost.targetSig ||
        !requestIsInView(hiddenPost.position) ||
        streamRow(`${hiddenPost.position.target}:${hiddenPost.position.seq}`))) hideHiddenPost();
    settleRequestReveal(opts.freshView);
    settleSentPost();
  }

  // scheduleMapFollow asks the timeline, on the next frame, to mark the
  // messages the stream shows and keep them in view (see
  // ChorusStream.syncMapToStream).
  function scheduleMapFollow() {
    if (mapFollowFrame || typeof requestAnimationFrame !== "function") return;
    mapFollowFrame = requestAnimationFrame(() => {
      mapFollowFrame = 0;
      window.ChorusStream?.syncMapToStream?.(stageEls(), state);
    });
  }

  // pickBestInitialSwarm selects the workspace needing the person's reply (or
  // most recently active) rather than blindly landing on alphabetical swarms[0].
  async function pickBestInitialSwarm(swarms, signal) {
    if (!swarms || swarms.length === 0) return "";
    if (swarms.length === 1) return swarms[0];
    const candidates = swarms.slice(0, 8);
    const inspected = await Promise.all(candidates.map(async (name) => {
      try {
        const res = await fetch(`/swarms/${encodeURIComponent(name)}/view?wait=0`, {
          headers: { Accept: "application/json" },
          signal,
        });
        if (!res.ok) return null;
        const view = await res.json();
        const me = resolvePersonHandle(view, name);
        const attn = computeAttention(view, me, name);
        let latestMs = 0;
        for (const ch of view.channels || []) {
          for (const m of ch.messages || []) latestMs = Math.max(latestMs, m.sent_at_ms || 0);
        }
        for (const ib of view.inboxes || []) {
          for (const m of ib.messages || []) latestMs = Math.max(latestMs, m.sent_at_ms || 0);
        }
        return { name, unanswered: attn.waitingKeys.size, latestMs };
      } catch {
        return null;
      }
    }));
    const valid = inspected.filter(Boolean);
    if (valid.length === 0) return swarms[0];
    valid.sort((a, b) => (b.unanswered - a.unanswered) || (b.latestMs - a.latestMs) || a.name.localeCompare(b.name));
    return valid[0].name;
  }
  // fetchSwarms loads the active workspace list from GET /swarms.
  async function fetchSwarms(signal) {
    const res = await fetch("/swarms", { headers: { Accept: "application/json" }, signal });
    window.ChorusUpdate?.checkUIBuild(res);
    if (!res.ok) throw new Error(`GET /swarms HTTP ${res.status}`);
    const data = await res.json();
    state.swarms = Array.isArray(data.swarms) ? data.swarms : [];
    return state.swarms;
  }

  // sleepWithAbort waits ms milliseconds or resolves immediately when signal aborts.
  function sleepWithAbort(ms, signal) {
    return new Promise((resolve) => {
      if (signal?.aborted) {
        resolve();
        return;
      }
      const timer = setTimeout(() => {
        signal?.removeEventListener("abort", onAbort);
        resolve();
      }, ms);
      function onAbort() {
        clearTimeout(timer);
        resolve();
      }
      signal?.addEventListener("abort", onAbort, { once: true });
    });
  }

  // startSwarmLoop runs the ETag-based long-polling loop for swarmName,
  // reconnecting with bounded exponential backoff on transient failures.
  async function startSwarmLoop(swarmName) {
    if (state.pollAbort) {
      state.pollAbort.abort();
    }
    const abortCtrl = new AbortController();
    state.pollAbort = abortCtrl;
    const nextSwarm = swarmName || "";
    const prevSwarm = state.activeSwarm;
    const switchedSwarm = Boolean(prevSwarm) && prevSwarm !== nextSwarm;
    state.activeSwarm = nextSwarm;
    if (prevSwarm !== nextSwarm) {
      try {
        state.archivedChannelsOpen = localStorage.getItem(`chorus_archives:${nextSwarm}`) === "true";
      } catch {
        state.archivedChannelsOpen = false;
      }
    }
    state.etag = "";
    state.connectionState = "connecting";
    state.retryCountdownSec = 0;

    if (switchedSwarm || !nextSwarm) {
      state.acceptedAnswers = [];
      state.acceptedLeaveCalls = [];
      state.planOpen = false;
      state.terminalHandle = "";
      state.departedTeamOpen = false;
      state.teamConversationsOpen = false;
      state.conversationFilter = "all";
      state.overviewGrouped = false;
      state.memberFilter = "";
      clearComposeDestination();
      state.earlierDMsOpen = false;
      state.awaiting = null;
      state.searchOpen = false;
      state.searchQuery = "";
      const searchEl = document.getElementById("search-input");
      if (searchEl) searchEl.value = "";
      state.view = null;
      renderAll({ forceBottom: true });
    } else {
      renderLiveStatus();
    }

    let retryDelaySec = 1;
    let etagViewer = "";
    while (!abortCtrl.signal.aborted) {
      try {
        if (!nextSwarm) {
          const prevConn = state.connectionState;
          const swarms = await fetchSwarms(abortCtrl.signal);
          if (abortCtrl.signal.aborted) return;
          state.connectionState = "live";
          state.retryCountdownSec = 0;
          retryDelaySec = 1;
          const hashSwarm = readHashState().swarm;
          if (hashSwarm || swarms.length > 0) {
            renderLiveStatus();
            const chosen = hashSwarm || await pickBestInitialSwarm(swarms, abortCtrl.signal);
            if (abortCtrl.signal.aborted) return;
            startSwarmLoop(chosen);
            return;
          }
          if (prevConn !== "live") renderAll();
          else renderLiveStatus();
          await sleepWithAbort(2000, abortCtrl.signal);
          continue;
        }

        const isUnbound = Boolean(
          state.view &&
          !state.swarms.includes(nextSwarm) &&
          !(state.view.agents?.length || state.view.channels?.length || state.view.inboxes?.length)
        );
        const viewer = effectivePersonHandle();
        const etag = viewer === etagViewer ? state.etag : "";
        // An unchanged snapshot confirms recovery without waiting for new activity.
        const waitSec = !etag || state.connectionState === "error" ? 0 : (isUnbound ? 2 : 25);
        const headers = { Accept: "application/json" };
        if (viewer) headers["Chorus-Viewer"] = viewer;
        if (etag) headers["If-None-Match"] = etag;
        const url = `/swarms/${encodeURIComponent(nextSwarm)}/view?wait=${waitSec}`;
        const res = await fetch(url, { headers, signal: abortCtrl.signal });
        if (abortCtrl.signal.aborted) return;
        window.ChorusUpdate?.checkUIBuild(res);

        if (res.status === 304) {
          state.connectionState = "live";
          state.retryCountdownSec = 0;
          retryDelaySec = 1;
          // Nothing changed on the server, but time passed. Redraw, so that
          // every "last seen" and "ago" on the page stays true in a quiet
          // swarm, which is where a member that stopped answering shows.
          renderAll();
          const prevSwarms = state.swarms.join(",");
          try {
            const next = await fetchSwarms(abortCtrl.signal);
            if (abortCtrl.signal.aborted) return;
            if (next.join(",") !== prevSwarms) renderAll();
          } catch {
            if (abortCtrl.signal.aborted) return;
          }
          continue;
        }

        if (!res.ok) {
          throw new Error(`HTTP ${res.status}`);
        }

        const newEtag = (res.headers.get("ETag") || "").trim();
        const viewData = await res.json();
        if (abortCtrl.signal.aborted) return;
        if (!newEtag) {
          throw new Error("Missing ETag header");
        }
        const firstLoadForSwarm = !state.view;
        try {
          await fetchSwarms(abortCtrl.signal);
        } catch {
          // Render view even if swarm list refresh fails
        }
        if (abortCtrl.signal.aborted) return;
        state.etag = newEtag;
        etagViewer = viewer;
        state.view = viewData;
        // Each accepted send synchronously restarts startSwarmLoop, aborting any
        // earlier fetch (checked above after every await) and resetting state.etag,
        // so this first non-aborted 200 view is post-acceptance for every entry.
        state.acceptedAnswers = [];
        state.acceptedLeaveCalls = [];
        state.connectionState = "live";
        state.retryCountdownSec = 0;
        retryDelaySec = 1;
        window.ChorusCatchUp?.settleRequests(viewData, currentUserHandle());
        renderAll({ forceBottom: firstLoadForSwarm, freshView: true });
      } catch {
        if (abortCtrl.signal.aborted) return;
        state.connectionState = "error";
        for (let rem = retryDelaySec; rem > 0; rem--) {
          if (abortCtrl.signal.aborted) return;
          state.retryCountdownSec = rem;
          renderLiveStatus();
          await sleepWithAbort(1000, abortCtrl.signal);
        }
        retryDelaySec = Math.min(30, retryDelaySec * 2);
      }
    }
  }

  // setComposerFeedback shows or clears the alert banner inside #composer-form.
  function setComposerFeedback(errorMessage = "") {
    const feedback = document.getElementById("composer-feedback");
    if (!feedback) return;
    feedback.textContent = errorMessage;
    feedback.hidden = !errorMessage;
  }

  // publishHumanMessage validates and posts a human message to POST /swarms/{swarm}/messages,
  // using the selected handle for an exact reply. Free posts can fall back to
  // an available handle when the selected handle is already in use.
  async function publishHumanMessage(swarm, args) {
    const { agent, to, text, reply_to, reply_position } = args;
    if (!swarm) throw new Error("Select a project before sending.");
    if (state.activeSwarm !== swarm || state.view?.swarm !== swarm) {
      throw new Error(`Return to project ${swarm} and wait for it to load before sending.`);
    }
    const scopedBase = scopedHumanHandle(swarm);
    const possibleSenders = reply_position ? [agent] : [
      agent,
      "you",
      scopedBase,
      ...Array.from({ length: 8 }, (_, i) => suffixedHumanHandle(scopedBase, i + 2)),
    ];
    const candidates = possibleSenders.filter(
      (h, idx, arr) => isValidHumanCandidate(state.view, h) && arr.indexOf(h) === idx,
    );
    if (candidates.length === 0) {
      if (reply_position) throw new Error("The handle for this reply is unavailable. Cancel the reply to send a new message.");
      throw new Error("No available participant handle in this project.");
    }
    if (!/^(#|@)[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$/.test(to)) {
      throw new Error("Select a channel or participant before sending.");
    }
    if (!text.trim()) throw new Error("Write a message before sending.");
    if ([...text].length > MAX_MESSAGE_CHARS) {
      throw new Error(`Message exceeds ${MAX_MESSAGE_CHARS.toLocaleString()} character limit.`);
    }
    const postAs = async (handle) => {
      const res = await fetch(`/swarms/${encodeURIComponent(swarm)}/messages`, {
        method: "POST",
        headers: { "Content-Type": "application/json", Accept: "application/json" },
        body: JSON.stringify({ sender: handle, kind: "human", to, text, pin: false, reply_to, reply_position }),
      }).catch(() => { throw new DeliveryUnconfirmed(); });
      const payload = await res.json().catch(() => null);
      return { res, payload };
    };

    let sender = candidates[0];
    let { res, payload } = await postAs(sender);
    for (let i = 1; res.status === 409 && i < candidates.length; i++) {
      sender = candidates[i];
      ({ res, payload } = await postAs(sender));
    }
    if (!res.ok) {
      if (reply_position && res.status === 409) {
        throw new Error("The handle for this reply is unavailable. Cancel the reply to send a new message.");
      }
      throw new Error(payload?.message || `Failed to send message (HTTP ${res.status}).`);
    }
    if (!payload) throw new DeliveryUnconfirmed();
    // From here Chorus has accepted the message: nothing below may throw.
    rememberHandle(swarm, sender);
    return {
      sender,
      target: payload.target,
      seq: Number(payload.message.seq) || 0,
      generation: payload.message.position.generation,
      sentKey: `${payload.target}:${payload.message.seq}`,
      sentAtMs: Number(payload.message.sent_at_ms) || 0,
      replyPosition: payload.message.reply_position,
      replyToSeq: payload.message.reply_to,
      standalone: payload.message.standalone,
    };
  }

  // askAgentToLeave asks agent handle to hand off its work and leave the
  // channel, naming the generation and registration the dashboard showed
  // (POST /swarms/{swarm}/departures), and returns the pending request Chorus
  // saved. Chorus posts the request in the channel and the next view lists it.
  async function askAgentToLeave(swarm, handle, channel, registration, generation) {
    const name = displayName(state.view, handle);
    const res = await departureCall(swarm, "POST", `/swarms/${encodeURIComponent(swarm)}/departures`, {
      channel, handle, registration_id: registration, generation,
    }, {
      agent_unavailable: `@${name} is no longer in ${channel} as the session shown here. Check its details again.`,
      channel_changed: `${channel} has changed. Open the current channel before asking @${name} again.`,
    });
    return res.json();
  }

  // withdrawLeaveRequest withdraws pending request id as the person
  // (DELETE /swarms/{swarm}/departures/{id}). Chorus posts the withdrawal in
  // the channel, and the request line stops asking the agent.
  async function withdrawLeaveRequest(swarm, id) {
    await departureCall(swarm, "DELETE", `/swarms/${encodeURIComponent(swarm)}/departures/${encodeURIComponent(id)}`,
      null, { request_ended: "This request already ended." });
  }

  // acceptLeaveCall records call, a request to leave a channel or its
  // withdrawal that Chorus accepted in swarm, and restarts the swarm's view
  // poll the way an accepted send does. The restart discards every earlier
  // view fetch, so the first view that arrives was read after the call and
  // alone says whether the request is pending; until then, also while views
  // fail to load, the agent's card shows the call's result. A swarm the
  // person left meanwhile loads a fresh view on return.
  function acceptLeaveCall(swarm, call) {
    if (state.activeSwarm !== swarm) return;
    const previous = state.acceptedLeaveCalls.findIndex((accepted) =>
      accepted.registration === call.registration && accepted.channel === call.channel &&
      accepted.generation === call.generation);
    if (previous === -1) {
      state.acceptedLeaveCalls.push(call);
    } else {
      state.acceptedLeaveCalls[previous] = call;
    }
    void startSwarmLoop(swarm);
  }

  // departureCall sends one departure request as the person, the viewer the
  // server registers, and returns the response. It throws the explanation to
  // show beside the control when Chorus refuses it: the text in refusals for a
  // known error name, otherwise the server's message.
  async function departureCall(swarm, method, path, body, refusals) {
    const viewer = effectivePersonHandle();
    if (!swarm || state.view?.swarm !== swarm) throw new Error(`Return to project ${swarm} and wait for it to load.`);
    if (!viewer) throw new Error("No available participant handle in this project.");
    const headers = { Accept: "application/json", "Chorus-Viewer": viewer };
    if (body) headers["Content-Type"] = "application/json";
    const res = await fetch(path, { method, headers, body: body ? JSON.stringify(body) : undefined });
    if (!res.ok) {
      const payload = await res.json().catch(() => null);
      throw new Error(refusals[payload?.name] || payload?.message || `Chorus refused the request (HTTP ${res.status}).`);
    }
    rememberHandle(swarm, viewer);
    return res;
  }

  // rememberHandle saves the handle Chorus accepted in swarm, so the page
  // and the next visit act as it. It runs after Chorus accepted a post or a
  // request: a browser that refuses the write must not turn that accepted
  // action into a failure the person retries. The page then keeps the
  // handle in unsavedHandles while it stays open.
  function rememberHandle(swarm, handle) {
    try {
      localStorage.setItem(`chorus_handle:${swarm}`, handle);
      unsavedHandles.delete(swarm);
    } catch {
      unsavedHandles.set(swarm, handle);
    }
  }

  // updateTextareaHeight provides a JS height fallback when CSS field-sizing is unsupported.
  function updateTextareaHeight(textarea) {
    if (!textarea) return;
    if (typeof CSS !== "undefined" && CSS.supports?.("field-sizing", "content")) return;
    textarea.style.height = "auto";
    if (textarea.value) {
      textarea.style.height = `${Math.min(textarea.scrollHeight, 200)}px`;
    }
  }

  // updateCharCounter displays Unicode rune progress once text reaches 12,000 characters.
  function updateCharCounter(textarea) {
    const counter = document.getElementById("char-count");
    if (!counter || !textarea) return;
    const len = [...textarea.value].length;
    if (len < CHAR_COUNTER_THRESHOLD) {
      counter.hidden = true;
      counter.textContent = "";
      counter.classList.remove("is-near-limit");
      return;
    }
    counter.hidden = false;
    counter.textContent = `${len.toLocaleString()} / ${MAX_MESSAGE_CHARS.toLocaleString()}`;
    counter.classList.toggle("is-near-limit", len > MAX_MESSAGE_CHARS - 500);
  }

  // sendMessage publishes the composer draft and arms the inline waiting
  // indicator. The person can open another conversation, pick another message
  // or type again while the request is under way, so what the answer changes
  // afterwards is limited to what was on screen when they sent: the same
  // conversation, the same highlighted message, the same reply and the same
  // text.
  async function sendMessage() {
    if (sendtoMenu.open) return;
    const textInput = document.getElementById("send-text");
    const sendBtn = document.getElementById("btn-send");
    const agent = currentUserHandle();
    const to = composerTarget();
    const rawText = textInput.value || "";
    const swarm = state.activeSwarm;
    const sentTarget = effectiveComposeTarget() || state.selectedTarget;
    const shownAtSend = state.selectedMessage;
    const pinnedAtSend = state.pinnedToBottom;
    const scrollTopAtSend = document.getElementById("message-stream")?.scrollTop ?? 0;
    const keyAtSend = composerDraft.key;
    const targetSigAtSend = targetSigFor(swarm, state.selectedTarget);
    if (!rawText.trim() || !keyAtSend || sending.has(keyAtSend) || !channelTakesPosts(to)) return;
    setComposerFeedback("");
    const draftAtSend = saveVisibleComposerDraft(textInput);
    const replyAtSend = draftAtSend.reply;
    const replyPosition = replyAtSend?.target === to ? replyAtSend.position : undefined;
    const text = replyPosition ? rawText : rawText.trim();
    sending.add(keyAtSend);
    sendBtn.disabled = true;
    try {
      const sendArgs = { agent, to, text, reply_position: replyPosition };
      if (!replyPosition && replyAtSend && to === replyAtSend.target && to.startsWith("#")) {
        sendArgs.reply_to = replyAtSend.seq;
      }
      // Only the post itself can fail the send. Once Chorus accepts it, the
      // steps below finish it; an error in them must never offer to send the
      // same message again.
      let accepted;
      try {
        accepted = await publishHumanMessage(swarm, sendArgs);
      } catch (err) {
        const error = err.message || "Could not confirm delivery.";
        if (composerDraft.key === keyAtSend) {
          setComposerFeedback(error);
          saveComposerDraft(keyAtSend, currentComposerDraft(textInput));
        } else {
          // Keep the destination's draft intact. A network failure cannot tell
          // us whether the server accepted the message, so never auto-resend.
          const draft = readComposerDraft(keyAtSend);
          if (draft) saveComposerDraft(keyAtSend, { ...draft, error });
          addSendFailure(swarm, sentTarget, keyAtSend, `Couldn’t confirm delivery to ${to} in ${swarm}.`);
        }
        return;
      }
      const { sender: usedHandle, target: acceptedTarget, sentKey, sentAtMs } = accepted;

      // The draft may now be stored off screen. Match the whole edit, including
      // text the mention picker changed without an input event and the reply.
      const sameComposer = composerDraft.key === keyAtSend;
      const latestDraft = sameComposer ? currentComposerDraft(textInput) : readComposerDraft(keyAtSend);
      const exactDraft = JSON.stringify(latestDraft) === JSON.stringify(draftAtSend);
      if (exactDraft) {
        saveComposerDraft(keyAtSend, null);
        if (sameComposer) {
          textInput.value = "";
          state.replyTo = null;
          rememberOverviewDraft(false);
          updateTextareaHeight(textInput);
          updateCharCounter(textInput);
        }
      }
      if (state.activeSwarm === swarm) {
        hideHiddenPost();
        sentPost = {
          swarm, to: acceptedTarget, targetSig: targetSigAtSend,
          position: { target: acceptedTarget, seq: accepted.seq, generation: accepted.generation },
        };
        recordAcceptedAnswer(accepted);
        const streamEl = document.getElementById("message-stream");
        // The person has answered; the message they were shown is no longer
        // the place to look. A message they picked or a manual scroll position
        // they moved to since then stays where they put it.
        if (sameComposer) {
          const clearedShown = Boolean(shownAtSend) && state.selectedMessage === shownAtSend;
          if (clearedShown) state.selectedMessage = null;
          const readerScrolledDuringSend = Boolean(streamEl) && streamEl.scrollTop !== scrollTopAtSend;
          if (!state.selectedMessage && !readerScrolledDuringSend && (pinnedAtSend || clearedShown)) {
            state.pinnedToBottom = true;
            state.hasNewBelow = false;
          }
          if (exactDraft && to.startsWith("@") && usedHandle !== agent) {
            const peer = to.slice(1);
            const oldPair = pairForHandles(agent, peer);
            const nextPair = pairForHandles(usedHandle, peer);
            if (isSameTarget(state.selectedTarget, oldPair)) {
              state.selectedTarget = nextPair;
              writeHashState();
              syncComposerDraft();
            } else if (
              state.selectedTarget?.kind === "conversations"
              && isSameTarget(state.composeDestination, oldPair)
            ) {
              state.composeDestination = nextPair;
              syncComposerDraft();
            }
          }
        }
        state.awaiting = { swarm, handle: usedHandle, sentKey, sentAtMs };
        const activeHandle = effectivePersonHandle();
        const attention = computeAttention(state.view, activeHandle);
        renderConversations(activeHandle, attention);
        renderSidebar(activeHandle, attention);
        syncComposerUI(attention);
        if (state.view && window.ChorusStream?.render) {
          const scope = window.ChorusStream.deriveScope
            ? window.ChorusStream.deriveScope(state)
            : { targetEntries: [], visible: [], tailKey: "" };
          const scrollSnapshot = streamEl && window.ChorusStream.captureScrollSnapshot
            ? window.ChorusStream.captureScrollSnapshot(streamEl, streamEl)
            : null;
          if (scrollSnapshot) scrollSnapshot.atBottom = false;
          window.ChorusStream.render(
            {
              ...stageEls(),
              scope,
              attention,
              scrollSnapshot,
              forceBottom: false,
              smoothBottom: false,
            },
            state,
            actions
          );
        }
        syncReplyTargetRows();
        updateJumpLatestButton({ fromScroll: false });
        scheduleMapFollow();
        window.ChorusMention?.refresh();
        startSwarmLoop(swarm);
      }
    } finally {
      sending.delete(keyAtSend);
      updateSendButtonState();
    }
  }

  // addSendFailure lists a send the person can no longer see fail: its
  // conversation was closed or replaced while the post was in flight. The
  // entry opens target, in its own workspace when that changed, and opening
  // the composer for key removes it. A failed post may still have been
  // stored, so the entry never resends.
  function addSendFailure(swarm, target, key, problem) {
    const recoveryHash = hashForTarget(swarm, target);
    document.getElementById("send-failures").appendChild(el("button", {
      type: "button", dataset: { draft: key },
      textContent: `${problem} Open conversation`,
      onClick: () => {
        if (state.activeSwarm !== swarm) {
          window.location.hash = recoveryHash;
          if (state.activeSwarm !== swarm) {
            state.selectedTarget = null;
            state.selectedMessage = null;
            state.planOpen = false;
            void startSwarmLoop(swarm);
          }
        } else {
          actions.selectTarget(target);
        }
      },
    }));
  }

  // applyTheme sets documentElement[data-theme] ("dark", "light", or OS auto).
  function applyTheme(theme) {
    if (theme === "dark" || theme === "light") {
      document.documentElement.dataset.theme = theme;
    } else {
      delete document.documentElement.dataset.theme;
    }
    renderThemeToggle();
  }

  // renderThemeToggle updates the sun/moon icon and accessible label on #theme-toggle.
  function renderThemeToggle() {
    const dark = isDarkThemeActive();
    const button = document.getElementById("theme-toggle");
    if (!button) return;
    const label = `Switch to ${dark ? "light" : "dark"} theme`;
    button.replaceChildren(svgIcon(dark ? "sun" : "moon", "icon icon-sm"));
    button.setAttribute("aria-label", label);
    button.title = label;
  }

  // closeSearch clears any active message filter, hides #sidebar-search, and
  // restores keyboard focus when focus was inside the filter controls.
  function closeSearch(restoreFocus = true) {
    const searchBox = document.getElementById("sidebar-search");
    const searchInput = document.getElementById("search-input");
    const toggleBtn = document.getElementById("btn-toggle-search");
    const hadFocus = Boolean(
      document.activeElement && (
        searchBox?.contains?.(document.activeElement) || document.activeElement === toggleBtn
      )
    );
    state.searchOpen = false;
    state.searchQuery = "";
    if (searchInput) searchInput.value = "";
    renderAll();
    if (restoreFocus && hadFocus) {
      if (toggleBtn && !toggleBtn.hidden) toggleBtn.focus?.({ preventScroll: true });
      else document.getElementById("active-title")?.focus?.({ preventScroll: true });
    }
  }

  // initEvents wires DOM, keyboard, resize, visibility, and hashchange listeners.
  function initEvents() {
    document.getElementById("open-conversations").addEventListener("click", () => resetAllConversations());
    document.getElementById("nav-conversations").addEventListener("click", () => resetAllConversations(foldedChannelMessage()));
    // The Filter menu's items stay; renderConversations marks the ones in
    // effect. The More menu is filled each time it opens.
    document.getElementById("filter-menu").replaceChildren(
      ...filterChoices().map((choice) => menuItem(choice, (picked) => picked.choose())));
    wireMenuButton("filter-menu");
    wireMenuButton("more-menu", fillMoreMenu);
    document.addEventListener("click", (ev) => {
      if (!document.getElementById("filter-anchor").contains(ev.target)) closeMenu("filter-menu", false);
      if (!document.getElementById("more-anchor").contains(ev.target)) closeMenu("more-menu", false);
    });
    const savedTheme = localStorage.getItem("chorus_theme") || "auto";
    applyTheme(savedTheme);
    document.getElementById("theme-toggle")?.addEventListener("click", () => {
      const theme = isDarkThemeActive() ? "light" : "dark";
      applyTheme(theme);
      localStorage.setItem("chorus_theme", theme);
      renderAll();
    });
    if (window.matchMedia) {
      window.matchMedia("(prefers-color-scheme: dark)").addEventListener("change", () => {
        if (!document.documentElement.dataset.theme) {
          renderThemeToggle();
          renderAll();
        }
      });
    }

    document.getElementById("swarm-select")?.addEventListener("change", (e) => {
      const next = e.target.value;
      if (next && next !== state.activeSwarm) {
        state.selectedTarget = null;
        state.selectedMessage = null;
        state.mobileNavOpen = false;
        state.planOpen = false;
        startSwarmLoop(next);
        writeHashState();
      }
    });

    // Guard against synthetic CDP/automation drivers that dispatch a separate char/input
    // event for "/" after the shortcut keydown has already focused #search-input.
    // Cleared deterministically by keyup ("/"), blur, any keydown inside #search-input,
    // or the swallowed input itself rather than a wall-clock timer that races CPU load.
    let suppressShortcutSlash = false;
    const clearSlashGuard = () => {
      suppressShortcutSlash = false;
    };
    const searchInput = document.getElementById("search-input");
    document.getElementById("btn-toggle-search")?.addEventListener("click", () => {
      if (state.searchOpen || state.searchQuery) {
        closeSearch(true);
        return;
      }
      state.searchOpen = true;
      renderAll();
      searchInput?.focus();
    });
    document.getElementById("btn-clear-search")?.addEventListener("click", () => {
      closeSearch(true);
    });
    searchInput?.addEventListener("blur", clearSlashGuard);
    searchInput?.addEventListener("beforeinput", (e) => {
      if (suppressShortcutSlash && e.data === "/") {
        clearSlashGuard();
        e.preventDefault();
      }
    });
    searchInput?.addEventListener("input", (e) => {
      if (suppressShortcutSlash && e.target.value === "/") {
        clearSlashGuard();
        e.target.value = "";
        return;
      }
      clearSlashGuard();
      state.searchQuery = e.target.value || "";
      if (state.searchQuery) state.searchOpen = true;
      renderAll();
    });
    searchInput?.addEventListener("keydown", (e) => {
      clearSlashGuard();
      if (e.key === "Escape" && !e.isComposing) {
        e.preventDefault();
        e.stopPropagation();
        closeSearch(true);
      }
    });

    document.getElementById("btn-toggle-map")?.addEventListener("click", () => {
      actions.toggleMap();
    });
    document.getElementById("btn-toggle-plan")?.addEventListener("click", (ev) => {
      actions.togglePlan(undefined, { viaKeyboard: ev.detail === 0 });
    });
    document.getElementById("active-subtitle")?.addEventListener("click", (ev) => {
      const ch = state.selectedTarget?.kind === "channel"
        ? (state.view?.channels || []).find((c) => c.name === state.selectedTarget.name)
        : null;
      if (ch?.pin) actions.togglePlan(undefined, { viaKeyboard: ev.detail === 0 });
    });

    document.getElementById("btn-open-sidebar")?.addEventListener("click", () => {
      actions.toggleMobileNav(true);
    });
    document.getElementById("btn-close-sidebar")?.addEventListener("click", () => {
      actions.toggleMobileNav(false);
    });
    document.getElementById("sheet-backdrop")?.addEventListener("click", () => {
      if (state.mobileNavOpen) actions.toggleMobileNav(false);
      else if (state.terminalHandle) actions.closeTerminal();
      else if (state.planOpen) actions.togglePlan(false);
    });

    const composerForm = document.getElementById("composer-form");
    const sendText = document.getElementById("send-text");
    const composerSendto = document.getElementById("composer-sendto");
    const sendtoPopover = document.getElementById("sendto-popover");
    const sendtoList = document.getElementById("sendto-list");
    const sendtoTrigger = document.getElementById("btn-sendto-trigger");
    const sendtoClear = document.getElementById("btn-sendto-clear");
    const sendtoFilter = document.getElementById("sendto-filter");
    let pointerDownInSendTo = false;
    const clearSendToPointer = () => {
      pointerDownInSendTo = false;
    };
    composerSendto?.addEventListener("pointerdown", () => {
      pointerDownInSendTo = true;
    });
    document.addEventListener("pointerup", clearSendToPointer, true);
    document.addEventListener("pointercancel", clearSendToPointer, true);
    window.addEventListener("blur", clearSendToPointer);
    // Primary-button mousedown inside the popover (rows or scrollbar) preserves
    // keyboard focus on #sendto-filter so clicking an option or dragging the
    // scroller never blurs prematurely before click commits the selection.
    sendtoPopover?.addEventListener("mousedown", (ev) => {
      if (ev.button === 0 && ev.target !== sendtoFilter) {
        ev.preventDefault();
      }
    });
    composerSendto?.addEventListener("focusout", (ev) => {
      if (!sendtoMenu.open) return;
      if (ev.relatedTarget) {
        if (!composerSendto.contains(ev.relatedTarget)) {
          closeSendToPopover(false);
        }
        return;
      }
      if (pointerDownInSendTo) return;
      queueMicrotask(() => {
        if (sendtoMenu.open && !pointerDownInSendTo && !composerSendto.contains(document.activeElement)) {
          closeSendToPopover(false);
        }
      });
    });
    document.addEventListener("focusin", (ev) => {
      if (sendtoMenu.open && ev.target && !composerSendto?.contains(ev.target)) {
        closeSendToPopover(false);
      }
    });
    const openSendToMenu = ({ focusFilter = true } = {}) => {
      sendtoMenu.open = true;
      sendtoMenu.query = "";
      if (sendtoFilter) sendtoFilter.value = "";
      if (sendtoList) sendtoList.scrollTop = 0;
      const items = filteredSendtoCandidates(sendtoCandidates());
      const dest = effectiveComposeTarget();
      const currentAddr = dest?.kind === "channel"
        ? dest.name
        : (dest?.kind === "dm" ? `@${dmPeer(dest, currentUserHandle())}` : "");
      sendtoMenu.activeAddress = items.some((item) => item.address === currentAddr)
        ? currentAddr
        : (items[0]?.address || "");
      renderSendToControls(true, { revealActive: true });
      if (focusFilter) sendtoFilter?.focus({ preventScroll: true });
    };
    sendtoTrigger?.addEventListener("click", (ev) => {
      if (sendtoMenu.open) {
        closeSendToPopover(false);
        return;
      }
      openSendToMenu({ focusFilter: !isTouchActivation(ev) });
    });
    sendtoTrigger?.addEventListener("keydown", (ev) => {
      if ((ev.key === "ArrowDown" || ev.key === "ArrowUp") && !sendtoMenu.open) {
        ev.preventDefault();
        openSendToMenu({ focusFilter: true });
      }
    });
    sendtoClear?.addEventListener("click", () => {
      actions.clearComposeDestination();
      sendtoTrigger?.focus({ preventScroll: true });
    });
    sendtoFilter?.addEventListener("input", (ev) => {
      sendtoMenu.query = ev.target.value || "";
      if (sendtoList) sendtoList.scrollTop = 0;
      const items = filteredSendtoCandidates(sendtoCandidates());
      if (!items.some((item) => item.address === sendtoMenu.activeAddress)) {
        sendtoMenu.activeAddress = items[0]?.address || "";
      }
      renderSendToControls(true, { revealActive: true });
    });
    sendtoFilter?.addEventListener("keydown", (ev) => {
      if (ev.isComposing) return;
      if (ev.key === "Escape") {
        ev.preventDefault();
        ev.stopPropagation();
        closeSendToPopover(true);
        return;
      }
      const items = sendtoMenu.renderedItems;
      if (ev.key === "Enter") {
        ev.preventDefault();
        ev.stopPropagation();
        const chosen = sendtoMenu.activeAddress
          ? items.find((item) => item.address === sendtoMenu.activeAddress)
          : null;
        if (chosen) selectComposeDestination(chosen.target, { viaTouch: false });
        return;
      }
      if ((ev.key === "ArrowDown" || ev.key === "ArrowUp") && items.length > 0) {
        ev.preventDefault();
        const curIdx = sendtoMenu.activeAddress
          ? items.findIndex((item) => item.address === sendtoMenu.activeAddress)
          : -1;
        const nextIdx = ev.key === "ArrowDown"
          ? (curIdx < 0 ? 0 : (curIdx + 1) % items.length)
          : (curIdx < 0 ? items.length - 1 : (curIdx - 1 + items.length) % items.length);
        sendtoMenu.activeAddress = items[nextIdx].address;
        renderSendToControls(true, { revealActive: true });
      }
    });
    composerForm?.addEventListener("submit", (e) => {
      e.preventDefault();
      if (sendtoMenu.open) return;
      void sendMessage();
    });
    sendText?.addEventListener("input", () => {
      const wasWorkspace = state.selectedTarget?.kind === "workspace";
      // Writing the first post of a new workspace chooses the channel it
      // creates, so clearing the box or a later view update keeps it open.
      if (wasWorkspace) {
        state.selectedTarget = { kind: "channel", name: workspaceChannel() };
        writeHashState();
        renderAll();
      }
      if (sendText.value) keepDraftDestination(effectiveComposeTarget());
      const uncreatedFirstChannel = !wasWorkspace
        && state.selectedTarget?.kind === "channel"
        && state.selectedTarget.name === workspaceChannel()
        && !(state.view?.channels || []).some((c) => c.name === state.selectedTarget.name);
      const hadFirstDraft = uncreatedFirstChannel && Boolean(readComposerDraft(composerDraft.key)?.text);
      composerDraft.edit = ++composerEdits;
      setComposerFeedback("");
      updateTextareaHeight(sendText);
      updateCharCounter(sendText);
      updateSendButtonState();
      // An emptied box shows the question waiting in this conversation now,
      // not at the next view update.
      if (!sendText.value.trim()) syncComposerUI();
      saveVisibleComposerDraft(sendText);
      if (uncreatedFirstChannel && hadFirstDraft !== Boolean(sendText.value)) {
        renderSidebar(effectivePersonHandle());
      }
    });
    // The mention picker changes the box without an input event.
    window.addEventListener("pagehide", () => {
      saveVisibleComposerDraft(sendText);
    });
    sendText?.addEventListener("keydown", (e) => {
      if (e.key === "Enter" && !e.shiftKey) {
        e.preventDefault();
        if (e.isComposing || e.keyCode === 229) return;
        void sendMessage();
      } else if (e.key === "Escape" && !e.isComposing && state.replyTo) {
        e.preventDefault();
        actions.clearReply();
      }
    });

    const streamEl = document.getElementById("message-stream");
    let touchStartY = null;
    streamEl?.addEventListener("wheel", (e) => {
      if (e.deltaY < 0) cancelSmoothBottomScroll(streamEl);
    }, { passive: true });
    streamEl?.addEventListener("touchstart", (e) => {
      touchStartY = e.touches?.[0]?.clientY ?? null;
    }, { passive: true });
    streamEl?.addEventListener("touchmove", (e) => {
      const y = e.touches?.[0]?.clientY;
      if (touchStartY !== null && typeof y === "number" && y > touchStartY + 2) {
        cancelSmoothBottomScroll(streamEl);
      }
    }, { passive: true });
    streamEl?.addEventListener("pointerdown", (e) => {
      if (
        smoothBottomScroll.active &&
        e.target === streamEl &&
        streamEl.clientWidth > 0 &&
        e.offsetX >= streamEl.clientWidth
      ) {
        cancelSmoothBottomScroll(streamEl);
      }
    });
    streamEl?.addEventListener("scroll", () => {
      updateJumpLatestButton({ fromScroll: true });
      scheduleMapFollow();
      scheduleSeen();
    }, { passive: true });
    // The reader's own scrolling ends the way back to an earlier place.
    const readerScrolled = () => {
      scrollInputs += 1;
      hideReturnPlace();
    };
    streamEl?.addEventListener("wheel", readerScrolled, { passive: true });
    streamEl?.addEventListener("touchmove", readerScrolled, { passive: true });
    streamEl?.addEventListener("keydown", (e) => {
      if (e.key === " " && e.target.closest("button, summary")) return;
      if (["ArrowUp", "ArrowDown", "PageUp", "PageDown", "Home", "End", " "].includes(e.key)) readerScrolled();
    });
    streamEl?.addEventListener("pointerdown", (e) => {
      if (e.target === streamEl && streamEl.clientWidth > 0 && e.offsetX >= streamEl.clientWidth) readerScrolled();
    });
    document.getElementById("btn-return-place")?.addEventListener("click", returnToPlace);
    document.getElementById("btn-show-post")?.addEventListener("click", showHiddenPost);
    streamEl?.addEventListener("toggle", scheduleSeen, true);
    streamEl?.addEventListener("animationend", scheduleSeen);
    streamEl?.addEventListener("load", scheduleSeen, true);
    // Keep bottom scroll anchored as #stage-column widens/narrows during Plan slide/resize
    // or changes height during Timeline collapse/expand, skipping intermediate width frames
    // when both widths exceed the centered --reading-max-w column + gutters (>= 1120px).
    if (streamEl && typeof ResizeObserver === "function") {
      let lastStreamW = Math.round(streamEl.clientWidth || 0);
      let lastStreamH = Math.round(streamEl.clientHeight || 0);
      const streamRo = new ResizeObserver(() => {
        const nextW = Math.round(streamEl.clientWidth || 0);
        const nextH = Math.round(streamEl.clientHeight || 0);
        if (nextW === lastStreamW && nextH === lastStreamH) return;
        const heightChanged = nextH !== lastStreamH;
        const measureChanged = Math.min(nextW, 1120) !== Math.min(lastStreamW, 1120);
        lastStreamW = nextW;
        lastStreamH = nextH;
        const detailsEl = document.getElementById("agent-details");
        if (detailsEl && !detailsEl.hidden) {
          window.ChorusStream?.syncAgentPopover?.(detailsEl);
        }
        if (!heightChanged && !measureChanged) return;
        if (state.pinnedToBottom && !smoothBottomScroll.active) {
          scrollStreamToBottom(streamEl, false);
        }
        updateJumpLatestButton({ fromScroll: false });
        scheduleSeen();
      });
      streamRo.observe(streamEl);
    }
    document.getElementById("btn-jump-latest")?.addEventListener("click", () => {
      actions.jumpToLatest();
    });

    // Global light-dismiss for popovers and keyboard shortcuts ("/" to filter, Escape to close overlays)
    document.addEventListener("pointerdown", (e) => {
      lastPointerType = e.pointerType || "";
      if (!(e.target instanceof Element)) return;
      if (!document.getElementById("question-links").contains(e.target)) closeQuestionList();
      if (sendtoMenu.open && !document.getElementById("composer-sendto")?.contains(e.target)) {
        closeSendToPopover(false);
      }
      const detailsEl = document.getElementById("agent-details");
      const isAgentTrigger = Boolean(
        e.target.closest("[data-inspect-handle], [data-sender-handle], .message-sender-btn, .team-row-btn, .map-lane-actor, .member-filter-details")
      );
      if (detailsEl && !detailsEl.hidden && !detailsEl.contains(e.target) && !isAgentTrigger) {
        window.ChorusStream?.closeAgentDrawer?.(detailsEl, false);
      }
    });

    document.addEventListener("keydown", (e) => {
      if (e.defaultPrevented || e.isComposing) return;
      const tag = document.activeElement?.tagName;
      const inEditable = tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || document.activeElement?.isContentEditable;
      if (e.key === "/" && !inEditable && !e.metaKey && !e.ctrlKey && !e.altKey) {
        const toggleBtn = document.getElementById("btn-toggle-search");
        const searchBox = document.getElementById("sidebar-search");
        const totalMsgs = (state.view?.channels || []).reduce((n, c) => n + (c.messages?.length || 0), 0)
          + (state.view?.inboxes || []).reduce((n, i) => n + (i.messages?.length || 0), 0);
        if (!state.view || totalMsgs === 0 || (toggleBtn && toggleBtn.hidden && searchBox?.hidden)) return;
        e.preventDefault();
        clearSlashGuard();
        suppressShortcutSlash = true;
        state.searchOpen = true;
        if ((window.innerWidth || 1280) < 768 && !state.mobileNavOpen) {
          actions.toggleMobileNav(true);
        }
        renderAll();
        document.getElementById("search-input")?.focus();
        return;
      }
      if (
        (e.key === "ArrowUp" || e.key === "PageUp" || e.key === "Home" || (e.key === " " && e.shiftKey)) &&
        !inEditable
      ) {
        cancelSmoothBottomScroll(document.getElementById("message-stream"));
      }
      if (e.key === "Escape") {
        if (sendtoMenu.open) {
          e.preventDefault();
          closeSendToPopover(true);
          return;
        }
        if (!document.getElementById("question-list").hidden) {
          e.preventDefault();
          closeQuestionList();
          document.getElementById("question-link").focus();
          return;
        }
        const detailsEl = document.getElementById("agent-details");
        if (detailsEl && !detailsEl.hidden) {
          e.preventDefault();
          window.ChorusStream?.closeAgentDrawer?.(detailsEl, true);
          return;
        }
        if (state.mobileNavOpen) {
          e.preventDefault();
          actions.toggleMobileNav(false);
          return;
        }
        if (state.searchOpen || state.searchQuery) {
          e.preventDefault();
          closeSearch(true);
          return;
        }
        if (state.terminalHandle) {
          e.preventDefault();
          actions.closeTerminal();
        } else if (state.planOpen) {
          e.preventDefault();
          actions.togglePlan(false, { viaKeyboard: true });
        }
      }
    });
    document.addEventListener("keyup", (e) => {
      if (e.key === "/") clearSlashGuard();
    });

    window.addEventListener("resize", () => {
      syncModalOverlays();
      window.ChorusStream?.syncPlanResizer?.(document.getElementById("plan-pane"));
      const detailsEl = document.getElementById("agent-details");
      if (detailsEl && !detailsEl.hidden) {
        window.ChorusStream?.syncAgentPopover?.(detailsEl);
      }
      const streamEl = document.getElementById("message-stream");
      if (streamEl && state.pinnedToBottom) {
        scrollStreamToBottom(streamEl, false);
      }
      updateJumpLatestButton({ fromScroll: false });
      scheduleSeen();
    });

    // Refresh timestamps when the page resumes, even if the live view is
    // quiet. Only the map needs a redraw to choose its new date breaks.
    const refreshTime = () => {
      if (window.ChorusStream.refreshLocalTime()) window.ChorusStream.syncMapToggle(stageEls(), state, actions);
    };
    const stopSeen = () => tallSeen.clear();
    document.addEventListener("visibilitychange", () => {
      if (document.visibilityState === "visible") {
        refreshTime();
        scheduleSeen();
      } else stopSeen();
    });
    window.addEventListener("focus", () => {
      refreshTime();
      scheduleSeen();
    });
    window.addEventListener("pageshow", refreshTime);
    window.addEventListener("blur", stopSeen);
    window.visualViewport?.addEventListener("resize", scheduleSeen);
    window.visualViewport?.addEventListener("scroll", scheduleSeen);

    // These floating controls can cover a row without resizing the scroller.
    if (typeof MutationObserver === "function") {
      const covers = new MutationObserver(scheduleSeen);
      for (const id of ["question-list", "agent-details", "mention-suggestions", "sendto-popover", "stage-column"]) {
        const node = document.getElementById(id);
        if (node) covers.observe(node, { attributes: true, attributeFilter: ["hidden", "inert", "style"] });
      }
    }
    window.addEventListener("hashchange", () => {
      const h = readHashState();
      const nextSwarm = h.swarm || (state.swarms.includes(state.activeSwarm) ? state.activeSwarm : (state.swarms[0] || ""));
      if (nextSwarm !== state.activeSwarm) {
        state.selectedTarget = null;
        state.selectedMessage = null;
        state.planOpen = false;
        startSwarmLoop(nextSwarm);
        return;
      }
      if (state.view) {
        actions.selectTarget(resolveTarget(h.target, navigationChannels(), state.pairedDMs));
      }
    });
  }

  // ChorusUI exports shared state, actions, and identity/rendering helpers to
  // stream.js and mention.js.
  window.ChorusUI = {
    foldedChannel,
    isPhone,
    state,
    actions,
    el,
    agentColorClass,
    resolveIdentity,
    handleBadge,
    svgIcon,
    matchesSearch,
    composerTarget,
    currentUserHandle,
    dmPeer,
    conversationGroup,
    scrollStreamToBottom,
  };

  // boot initializes listeners, preloads brand icons, starts update checks, and
  // launches the workspace long-polling loop.
  function boot() {
    try {
      const phone = window.matchMedia("(max-width: 767px)");
      const preference = localStorage.getItem("chorus_map_collapsed");
      state.mapCollapsed = preference === null ? phone.matches : preference === "1";
      phone.addEventListener("change", () => {
        if (localStorage.getItem("chorus_map_collapsed") === null) state.mapCollapsed = phone.matches;
        renderAll();
      });
    } catch {
      state.mapCollapsed = false;
    }
    catchUp = window.ChorusCatchUp?.mount({
      el,
      avatar: (agent) => el("span", {
        className: `team-avatar catch-up-avatar ${agentColorClass(agent.handle, agent.model)}`, "aria-hidden": "true",
      }, displayName(state.view, agent.handle).slice(0, 2)),
      localTime: window.ChorusStream.localTime,
      context: () => ({
        view: state.view,
        swarm: state.activeSwarm,
        viewer: currentUserHandle(),
        scope: state.selectedTarget?.kind === "channel" ? state.selectedTarget.name
          : state.selectedTarget?.kind === "conversations" && state.conversationFilter === "all" ? "conversations" : "",
        live: state.connectionState === "live",
      }),
      publish: (swarm, to, text) => publishHumanMessage(swarm, { agent: currentUserHandle(), to, text }),
      notePlace: catchUpPlace,
      onFailed: (swarm, channel, handle) => {
        const target = { kind: "channel", name: channel };
        addSendFailure(swarm, target, `chorus_draft:${targetSigFor(swarm, target)}`,
          `Couldn’t confirm your request to @${displayName(state.view, handle)} in ${channel}.`);
      },
      // The request appears where it was asked, also on All conversations,
      // and comes to the reader once the view shows it (settleRequestReveal,
      // which every render runs, including this one for a view that already
      // holds it).
      onPosted: (swarm, position, place, announce) => {
        if (place) {
          hideHiddenPost();
          requestReveal = { swarm, position, place, announce };
        } else {
          announce();
        }
        if (state.activeSwarm === swarm) void startSwarmLoop(swarm);
        renderAll();
      },
      onShowRequest: (swarm, position) => {
        if (state.activeSwarm === swarm && requestIsInView(position)) {
          bringToMessage(position.target, position.seq, catchUpPlace(), { focusRow: true });
        }
      },
      onOpenLatest: (swarm, channel) => {
        if (state.activeSwarm !== swarm) return;
        actions.selectTarget({ kind: "channel", name: channel });
        actions.jumpToLatest();
      },
    });
    initEvents();
    void preloadBrandIcons();
    window.ChorusUpdate?.start?.();
    const initialSwarm = readHashState().swarm;
    renderAll({ forceBottom: true });
    void startSwarmLoop(initialSwarm);
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", boot);
  } else {
    boot();
  }
})();
