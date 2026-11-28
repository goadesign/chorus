// Chorus Studio Workspace Controller (State, ETag Long-Polling, Left Rail,
// For You Triage, Plan Split Pane, and Context-Locked Composer).
(() => {
  "use strict";

  // ALL_MENTION matches @all as a standalone mention token.
  const ALL_MENTION = /(^|[^A-Za-z0-9_-])@all(?![A-Za-z0-9_-])/i;
  // SWARM_HASH_RE validates workspace identifiers in URL location hashes.
  const SWARM_HASH_RE = /^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$/;
  // TARGET_HASH_RE validates conversation target identifiers in URL location hashes.
  const TARGET_HASH_RE = /^(?:all|for-you|#[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}|@[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}|dm:[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}↔[a-zA-Z0-9][a-zA-Z0-9_-]{0,31})$/;
  // CHAR_COUNTER_THRESHOLD is the Unicode rune count where #char-count becomes visible.
  const CHAR_COUNTER_THRESHOLD = 12000;
  // MAX_MESSAGE_CHARS matches MaxLength(16000) in design/design.go (UTF-8 runes).
  const MAX_MESSAGE_CHARS = 16000;

  // state holds all mutable UI and long-poll state for the active browser tab.
  const state = {
    swarms: [],
    activeSwarm: "",
    view: null,
    pairedDMs: [],
    etag: "",
    connectionState: "connecting", // "live" | "connecting" | "error"
    retryCountdownSec: 0,
    userHandle: "raphael",
    // selectedTarget:
    //   { kind: "channel", name: "#passkeys" }
    //   { kind: "dm", pairKey: "claude↔codex", a: "claude", b: "codex" }
    //   { kind: "for-you" }
    //   { kind: "all" }
    selectedTarget: null,
    selectedMessage: null, // null | { target, seq }
    planOpen: false,
    mobileNavOpen: false,
    identityOpen: false,
    filterAgent: "",
    searchQuery: "",
    replyTo: null, // null | { target, seq, sender, human, model, excerpt }
    dmRecipientOverride: "",
    awaiting: null, // null | { swarm, handle, sentKey, sentAtMs }
    pinnedToBottom: true,
    pollAbort: null,
  };

  // SVG_NS is the XML namespace for inline SVG icons.
  const SVG_NS = "http://www.w3.org/2000/svg";
  // ICON_PATHS maps icon names to 24x24 stroke path definitions.
  const ICON_PATHS = {
    close: ["M18 6 6 18", "m6 6 12 12"],
    reply: ["M9 17 4 12l5-5", "M20 18v-2a4 4 0 0 0-4-4H4"],
    edit: ["M17 3a2.85 2.83 0 1 1 4 4L7.5 20.5 2 22l1.5-5.5Z", "m15 5 4 4"],
    sun: ["M12 3v2", "M12 19v2", "M3 12h2", "M19 12h2", "m5.6 5.6 1.4 1.4", "m17 17 1.4 1.4", "m5.6 18.4 1.4-1.4", "m17 7 1.4-1.4", "M16 12a4 4 0 1 1-8 0 4 4 0 0 1 8 0"],
    moon: ["M20.9 13.3A9 9 0 0 1 10.7 3.1 9 9 0 1 0 20.9 13.3Z"],
    pin: ["M12 17v5", "M9 10.76a2 2 0 0 1-1.11 1.79l-1.78.9A2 2 0 0 0 5 15.24V16a1 1 0 0 0 1 1h12a1 1 0 0 0 1-1v-.76a2 2 0 0 0-1.11-1.79l-1.78-.9A2 2 0 0 1 15 10.76V7a1 1 0 0 1 1-1 1 1 0 0 0 1-1V4a1 1 0 0 0-1-1H8a1 1 0 0 0-1 1v1a1 1 0 0 0 1 1 1 1 0 0 1 1 1z"],
    check: ["M20 6 9 17l-5-5"],
    copy: ["M8 4H6a2 2 0 0 0-2 2v12a2 2 0 0 0 2 2h8a2 2 0 0 0 2-2v-2", "M16 4h2a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2h-6a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2Z"],
    inbox: ["M22 12h-6l-2 3h-4l-2-3H2", "M5.45 5.11 2 12v6a2 2 0 0 0 2 2h16a2 2 0 0 0 2-2v-6l-3.45-6.89A2 2 0 0 0 16.76 4H7.24a2 2 0 0 0-1.79 1.11z"],
    hash: ["M4 9h16", "M4 15h16", "M10 3 8 21", "M16 3l-2 18"],
    layers: ["m12 2 10 5-10 5L2 7l10-5Z", "m2 12 10 5 10-5", "m2 17 10 5 10-5"],
    chevronRight: ["m9 18 6-6-6-6"],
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
    const reg = (state.view?.agents || []).find((a) => a.handle === handle);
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
    if ((state.view.agents || []).some((a) => a.handle === handle)) return true;
    if ((state.view.inboxes || []).some((ib) => ib.recipient === handle || (ib.messages || []).some((m) => m.sender === handle))) return true;
    return (state.view.channels || []).some((ch) => (ch.messages || []).some((m) => m.sender === handle));
  }

  // resolveIdentity maps a participant handle and model string onto its provider
  // brand icon (Claude, OpenAI, Gemini, human, or generic) and presence status.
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
    }
    return { handle: raw, label: `@${raw}`, model: mod, provider: null, iconUrl: null, avatarUrl: null, known };
  }

  // handleBadge builds an inline @handle element with its provider mark when known.
  function handleBadge(handle, model = "", extraClass = "", isHuman = false) {
    const raw = String(handle || "");
    const identity = resolveIdentity(raw, model, isHuman);
    const span = document.createElement("span");
    span.className = `handle-with-logo ${extraClass}`.trim();
    span.title = identity.model && identity.model !== "human" ? `@${raw} · ${identity.model}` : `@${raw}`;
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
    span.appendChild(document.createTextNode(`@${raw}`));
    return span;
  }

  // el constructs a DOM element with attributes, dataset fields, event listeners,
  // and text/Node children without using innerHTML.
  function el(tag, attrs = {}, ...children) {
    const node = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs)) {
      if (v === null || v === undefined || v === false) continue;
      if (k === "className") {
        node.className = v;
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

  // currentUserHandle reads the trimmed human handle from #send-handle or state.userHandle.
  function currentUserHandle() {
    const input = document.getElementById("send-handle");
    const raw = String(input ? input.value : (state.userHandle ?? "raphael")).trim().replace(/^@/, "");
    return raw;
  }

  // effectivePersonHandle returns currentUserHandle() unless that handle is
  // currently claimed by a non-human agent in the active workspace.
  function effectivePersonHandle() {
    const raw = currentUserHandle();
    if (!raw || !state.view) return raw;
    const reg = (state.view.agents || []).find((a) => a.handle === raw);
    return reg && reg.model !== "human" ? "" : raw;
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
        if (x.sent_at_ms !== y.sent_at_ms) return x.sent_at_ms - y.sent_at_ms;
        if (x.seq !== y.seq) return x.seq - y.seq;
        return x.recipient.localeCompare(y.recipient);
      });
      pair.inboxA = inboxByRecipient.get(pair.a) || null;
      pair.inboxB = inboxByRecipient.get(pair.b) || null;
    }
    pairs.sort((x, y) => x.pairKey.localeCompare(y.pairKey));
    return pairs;
  }

  // matchesMessage reports whether message matches optional @agent and search query filters.
  function matchesMessage(target, message, agent, query) {
    if (agent && message.sender !== agent && target !== `@${agent}`
      && ![...message.text.matchAll(/(^|[^A-Za-z0-9_-])@([A-Za-z0-9][A-Za-z0-9_-]{0,31})(?![A-Za-z0-9_-])/g)]
        .some((m) => m[2].toLowerCase() === agent.toLowerCase())) return false;
    return !query || `${target} ${message.sender} #${message.seq} ${message.text}`
      .toLowerCase().includes(query.toLowerCase());
  }

  // dismissedAttentionKeys reads the set of "target:seq" coordinates that the
  // person explicitly dismissed from Needs reply in this workspace.
  function dismissedAttentionKeys(swarm, me) {
    if (!swarm || !me) return new Set();
    try {
      const raw = localStorage.getItem(`chorus_ack:${swarm}:${me.toLowerCase()}`);
      if (!raw) return new Set();
      const parsed = JSON.parse(raw);
      return Array.isArray(parsed) ? new Set(parsed.map(String)) : new Set();
    } catch {
      return new Set();
    }
  }

  // messageAsksForReply distinguishes blocking questions, decision requests, and
  // direct messages from informational @mention status updates.
  function messageAsksForReply(target, text) {
    if (String(target || "").startsWith("@")) return true;
    const prose = String(text || "")
      .replace(/```[\s\S]*?```|~~~[\s\S]*?~~~/g, " ")
      .replace(/`[^`\n]+`/g, " ");
    if (prose.includes("?")) return true;
    return /\b(?:needs?\s+(?:your\s+)?(?:decision|input|approval|sign-?off|review)|blocking\s+on|blocked\s+on|please\s+(?:confirm|approve|choose|decide|advise|let\s+(?:me|us)\s+know)|waiting\s+(?:on|for)\s+@)/i.test(prose);
  }

  // computeAttention summarizes unanswered questions/DMs vs. informational
  // mentions addressed to the person across channels and direct messages,
  // excluding the person's own posts and active channel plan manifests.
  function computeAttention(view, me, swarm = state.activeSwarm) {
    const byChannel = new Map();
    const byDMPair = new Map();
    const incoming = [];
    const unansweredKeys = new Set();
    const forYouKeys = new Set();
    if (!view || !me) {
      return { unansweredTotal: 0, byChannel, byDMPair, incoming, unansweredKeys, forYouKeys };
    }
    const dismissed = dismissedAttentionKeys(swarm || view.swarm || "", me);
    const isMine = (m) => m.sender.toLowerCase() === me.toLowerCase();

    for (const ch of view.channels || []) {
      let lastMineSeq = 0;
      const ownSeqs = new Set();
      for (const m of ch.messages || []) {
        if (isMine(m)) {
          lastMineSeq = Math.max(lastMineSeq, m.seq);
          ownSeqs.add(m.seq);
        }
      }
      let chUnanswered = 0;
      let newestUnansweredMs = 0;
      for (const m of ch.messages || []) {
        if (isMine(m)) continue;
        // Channel pinned plan manifests belong in the Goal bar & Plan pane, not For You.
        if (ch.pin && ch.pin.seq === m.seq) continue;
        const addressed = ownSeqs.has(m.reply_to) || ALL_MENTION.test(m.text)
          || matchesMessage(ch.name, m, me, "");
        if (!addressed) continue;
        const key = `${ch.name}:${m.seq}`;
        incoming.push({ target: ch.name, message: m });
        forYouKeys.add(key);
        if (m.seq > lastMineSeq && !dismissed.has(key) && messageAsksForReply(ch.name, m.text)) {
          unansweredKeys.add(key);
          chUnanswered += 1;
          newestUnansweredMs = Math.max(newestUnansweredMs, m.sent_at_ms);
        }
      }
      if (chUnanswered > 0) {
        byChannel.set(ch.name, { count: chUnanswered, newestMs: newestUnansweredMs });
      }
    }

    const lastMineDMByPeer = new Map();
    for (const ib of view.inboxes || []) {
      for (const m of ib.messages || []) {
        if (isMine(m)) {
          const peer = ib.recipient.toLowerCase();
          lastMineDMByPeer.set(peer, Math.max(lastMineDMByPeer.get(peer) || 0, m.sent_at_ms));
        }
      }
    }
    for (const ib of view.inboxes || []) {
      if (ib.recipient.toLowerCase() !== me.toLowerCase()) continue;
      for (const m of ib.messages || []) {
        if (isMine(m)) continue;
        const key = `@${ib.recipient}:${m.seq}`;
        incoming.push({ target: `@${ib.recipient}`, message: m });
        forYouKeys.add(key);
        const repliedAt = lastMineDMByPeer.get(m.sender.toLowerCase()) || 0;
        if (m.sent_at_ms > repliedAt && !dismissed.has(key)) {
          unansweredKeys.add(key);
          const [a, b] = m.sender <= ib.recipient ? [m.sender, ib.recipient] : [ib.recipient, m.sender];
          const pairKey = `${a}↔${b}`;
          const prev = byDMPair.get(pairKey) || { count: 0, newestMs: 0, a, b };
          byDMPair.set(pairKey, {
            count: prev.count + 1,
            newestMs: Math.max(prev.newestMs, m.sent_at_ms),
            a,
            b,
          });
        }
      }
    }

    let unansweredTotal = 0;
    for (const v of byChannel.values()) unansweredTotal += v.count;
    for (const v of byDMPair.values()) unansweredTotal += v.count;
    incoming.sort((a, b) => a.message.sent_at_ms - b.message.sent_at_ms || a.message.seq - b.message.seq);
    return { unansweredTotal, byChannel, byDMPair, incoming, unansweredKeys, forYouKeys };
  }

  // readHashState parses validated swarm and target parameters from location.hash.
  function readHashState() {
    const params = new URLSearchParams(window.location.hash.replace(/^#/, ""));
    const rawSwarm = params.get("swarm") || "";
    const rawTarget = params.get("target") || "";
    return {
      swarm: SWARM_HASH_RE.test(rawSwarm) ? rawSwarm : "",
      target: TARGET_HASH_RE.test(rawTarget) ? rawTarget : "",
    };
  }

  // writeHashState synchronizes location.hash with activeSwarm and selectedTarget.
  function writeHashState() {
    const params = new URLSearchParams();
    if (state.activeSwarm) params.set("swarm", state.activeSwarm);
    if (state.selectedTarget?.kind === "channel") params.set("target", state.selectedTarget.name);
    else if (state.selectedTarget?.kind === "dm") params.set("target", `dm:${state.selectedTarget.pairKey}`);
    else if (state.selectedTarget?.kind === "for-you") params.set("target", "for-you");
    else if (state.selectedTarget?.kind === "all" && (state.view?.channels?.length || state.pairedDMs?.length)) {
      params.set("target", "all");
    }
    const nextHash = params.toString() ? `#${params.toString()}` : "";
    if (nextHash && window.location.hash !== nextHash) {
      history.replaceState(null, "", nextHash);
    }
  }

  // pairForHandles returns a canonical sorted DM target descriptor for h1 and h2.
  function pairForHandles(h1, h2) {
    const [a, b] = h1 <= h2 ? [h1, h2] : [h2, h1];
    return { kind: "dm", pairKey: `${a}↔${b}`, a, b };
  }

  // resolveTarget chooses the requested hash target or, when none was given,
  // lands on the channel/DM that needs the user's attention, else has an active
  // pinned plan, else has the most recent message (never blindly alphabetical).
  function resolveTarget(hashTarget, channels, pairedDMs, attention) {
    if (hashTarget === "all") return { kind: "all" };
    if (hashTarget === "for-you") return { kind: "for-you" };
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
    if (hashTarget?.startsWith("#") && channels.some((c) => c.name === hashTarget)) {
      return { kind: "channel", name: hashTarget };
    }

    // 1. Channel with the newest unanswered message addressed to the user.
    if (attention && attention.byChannel.size > 0) {
      let bestName = "";
      let bestMs = -1;
      for (const [name, info] of attention.byChannel) {
        if (info.newestMs > bestMs) {
          bestMs = info.newestMs;
          bestName = name;
        }
      }
      if (bestName) return { kind: "channel", name: bestName };
    }

    // 2. DM with an unanswered message to the user.
    if (attention && attention.byDMPair.size > 0) {
      let best = null;
      for (const info of attention.byDMPair.values()) {
        if (!best || info.newestMs > best.newestMs) best = info;
      }
      if (best) return { kind: "dm", pairKey: `${best.a}↔${best.b}`, a: best.a, b: best.b };
    }

    // 3. Channel with an active pinned plan (newest message tie-breaker).
    const pinnedChannels = channels.filter((c) => Boolean(c.pin));
    if (pinnedChannels.length > 0) {
      pinnedChannels.sort((a, b) => latestMsgMs(b.messages) - latestMsgMs(a.messages) || a.name.localeCompare(b.name));
      return { kind: "channel", name: pinnedChannels[0].name };
    }

    // 4. Most recently active channel, then DM, else All Activity.
    if (channels.length > 0) {
      const byRecent = [...channels].sort((a, b) => latestMsgMs(b.messages) - latestMsgMs(a.messages) || a.name.localeCompare(b.name));
      return { kind: "channel", name: byRecent[0].name };
    }
    if (pairedDMs.length > 0) {
      const p = pairedDMs[0];
      return { kind: "dm", pairKey: p.pairKey, a: p.a, b: p.b };
    }
    return { kind: "all" };
  }

  // latestMsgMs returns the sent_at_ms timestamp of the newest message in messages.
  function latestMsgMs(messages) {
    if (!messages || messages.length === 0) return 0;
    return messages.at(-1)?.sent_at_ms || 0;
  }

  // reconcileSelectedTarget preserves a valid user-chosen conversation across
  // live polls, or selects the highest-priority target on initial load.
  function reconcileSelectedTarget(view, pairedDMs, attention) {
    if (!view) return;
    const channels = view.channels || [];
    const hashTarget = readHashState().target;
    if (state.selectedTarget) {
      if (state.selectedTarget.kind === "for-you") return;
      if (state.selectedTarget.kind === "all" && (hashTarget === "all" || (channels.length === 0 && pairedDMs.length === 0))) {
        return;
      }
      if (state.selectedTarget.kind === "channel" && channels.some((c) => c.name === state.selectedTarget.name)) {
        return;
      }
      if (state.selectedTarget.kind === "dm") {
        // Keep an explicitly selected DM conversation even before its first message is sent.
        return;
      }
    }
    state.selectedTarget = resolveTarget(hashTarget, channels, pairedDMs, attention);
    if (state.selectedTarget.kind !== "channel") {
      state.planOpen = false;
    }
    writeHashState();
  }

  // composerTarget derives the concrete destination ("#channel" or "@agent")
  // from the active reply or open conversation.
  function composerTarget() {
    if (state.replyTo?.target) {
      return state.replyTo.target;
    }
    const sel = state.selectedTarget;
    if (sel?.kind === "channel") {
      return sel.name;
    }
    if (sel?.kind === "dm") {
      const me = currentUserHandle().toLowerCase();
      if (sel.a.toLowerCase() === me) return `@${sel.b}`;
      if (sel.b.toLowerCase() === me) return `@${sel.a}`;
      if (state.dmRecipientOverride === sel.b) return `@${sel.b}`;
      return `@${sel.a}`;
    }
    const channels = state.view?.channels || [];
    if (channels.length > 0) {
      const pinned = channels.find((c) => Boolean(c.pin));
      return (pinned || channels[0]).name;
    }
    const pairedDMs = state.pairedDMs || [];
    if (pairedDMs.length > 0) {
      const me = currentUserHandle().toLowerCase();
      return `@${pairedDMs[0].a.toLowerCase() === me ? pairedDMs[0].b : pairedDMs[0].a}`;
    }
    return /^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$/.test(state.activeSwarm) ? `#${state.activeSwarm}` : "";
  }

  // updateSendButtonState disables #btn-send whenever no workspace is active or
  // #send-text contains only whitespace.
  function updateSendButtonState() {
    const sendBtn = document.getElementById("btn-send");
    const textInput = document.getElementById("send-text");
    if (!sendBtn) return;
    const hasText = Boolean(textInput && (textInput.value || "").trim().length > 0);
    sendBtn.disabled = !state.activeSwarm || !hasText;
  }

  // syncComposerUI updates the composer target, placeholder, cross-channel
  // triage safety guard, and reply/DM context bar.
  function syncComposerUI() {
    const dest = composerTarget();
    const hiddenTarget = document.getElementById("send-target");
    if (hiddenTarget) hiddenTarget.value = dest;

    const channels = state.view?.channels || [];
    const pairedDMs = state.pairedDMs || [];
    const hasConversations = channels.length + pairedDMs.length > 0;
    const isCrossChannelTriage = !state.replyTo && (
      state.selectedTarget?.kind === "for-you"
      || (state.selectedTarget?.kind === "all" && hasConversations)
    );

    const composerRow = document.getElementById("composer-row");
    const readonlyHint = document.getElementById("composer-readonly-hint");
    if (composerRow && readonlyHint) {
      const hadFocusInside = Boolean(document.activeElement && composerRow.contains(document.activeElement));
      composerRow.hidden = isCrossChannelTriage;
      readonlyHint.hidden = !isCrossChannelTriage;
      if (isCrossChannelTriage) {
        readonlyHint.textContent = "Click Reply on any message above, or choose a channel on the left to post.";
        if (hadFocusInside) {
          document.getElementById("active-title")?.focus?.({ preventScroll: true });
        }
      }
    }

    const textInput = document.getElementById("send-text");
    const label = document.getElementById("send-text-label");
    if (textInput) {
      const meLower = currentUserHandle().toLowerCase();
      const nonHumanAgents = (state.view?.agents || []).filter(
        (a) => a.model !== "human" && a.handle.toLowerCase() !== meLower
      );
      const isColdStartEmpty = Boolean(state.view) && !hasConversations && nonHumanAgents.length === 0;
      const hint = isColdStartEmpty
        ? "Or queue a kickoff goal here for joining agents…"
        : dest
          ? `Message ${dest}… (@ to mention)`
          : "Write a message…";
      textInput.placeholder = hint;
      if (label) label.textContent = dest ? `Message ${dest}` : "Message";
    }
    updateSendButtonState();
    renderComposerContextBar();
  }

  // renderComposerContextBar renders the active reply banner or agent-pair DM
  // recipient switcher above the message input.
  function renderComposerContextBar() {
    const bar = document.getElementById("composer-context-bar");
    if (!bar) return;

    const nodes = [];
    if (state.replyTo) {
      const reply = state.replyTo;
      nodes.push(
        el("div", { className: "reply-context-row" },
          svgIcon("reply", "icon icon-xs"),
          el("span", { className: "reply-context-label" }, "Replying to "),
          handleBadge(reply.sender, reply.model || "", "", reply.human),
          reply.target.startsWith("#") ? el("span", { className: "reply-context-target" }, ` in ${reply.target}`) : null,
          reply.excerpt ? el("span", { className: "reply-context-excerpt" }, `“${reply.excerpt}”`) : null,
          el("button", {
            type: "button",
            className: "icon-btn icon-btn-sm reply-cancel-btn",
            "aria-label": "Cancel reply",
            onClick: () => actions.clearReply(),
          }, svgIcon("close", "icon icon-xs")))
      );
    } else if (state.selectedTarget?.kind === "dm") {
      const me = currentUserHandle().toLowerCase();
      const { a, b } = state.selectedTarget;
      if (a.toLowerCase() !== me && b.toLowerCase() !== me) {
        const current = state.dmRecipientOverride === b ? b : a;
        nodes.push(
          el("div", { className: "dm-recipient-row" },
            el("span", { className: "reply-context-label" }, "Send direct message to:"),
            el("button", {
              type: "button",
              className: `chip-btn${current === a ? " active" : ""}`,
              onClick: () => {
                state.dmRecipientOverride = a;
                syncComposerUI();
                window.ChorusMention?.refresh();
              },
            }, `@${a}`),
            el("button", {
              type: "button",
              className: `chip-btn${current === b ? " active" : ""}`,
              onClick: () => {
                state.dmRecipientOverride = b;
                syncComposerUI();
                window.ChorusMention?.refresh();
              },
            }, `@${b}`))
        );
      }
    }

    bar.hidden = nodes.length === 0;
    bar.replaceChildren(...nodes);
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

  // actions exposes UI state transitions shared across sidebar, stream, and popovers.
  const actions = {
    // selectTarget switches the active conversation view and updates location.hash.
    selectTarget(targetObj) {
      if (!targetObj) return false;
      const same = isSameTarget(state.selectedTarget, targetObj);
      state.selectedTarget = targetObj;
      state.mobileNavOpen = false;
      if (targetObj.kind !== "channel") {
        state.planOpen = false;
      }
      if (!same) {
        state.selectedMessage = null;
        state.replyTo = null;
        state.dmRecipientOverride = "";
      }
      writeHashState();
      renderAll({ forceBottom: !same });
      return !same;
    },

    // togglePlan opens or closes the channel Plan split pane (or compact/mobile sheet).
    togglePlan(force) {
      const next = typeof force === "boolean" ? force : !state.planOpen;
      state.planOpen = next;
      if (next) state.mobileNavOpen = false;
      renderAll();
      if (next) {
        document.getElementById("plan-pane")?.querySelector("button, textarea")?.focus?.({ preventScroll: true });
      } else {
        document.getElementById("btn-toggle-plan")?.focus?.({ preventScroll: true });
      }
    },

    // toggleMobileNav opens or closes the <768px slide-over workspace navigation drawer.
    toggleMobileNav(force) {
      const next = typeof force === "boolean" ? force : !state.mobileNavOpen;
      state.mobileNavOpen = next;
      if (next) {
        state.planOpen = false;
      } else if (state.identityOpen) {
        setIdentityPopoverOpen(false, false);
      }
      syncModalOverlays();
      if (next) {
        document.getElementById("btn-close-sidebar")?.focus?.({ preventScroll: true });
      } else {
        document.getElementById("btn-open-sidebar")?.focus?.({ preventScroll: true });
      }
    },

    // revealMessage navigates to and highlights a specific parent message coordinate.
    revealMessage(target, seq) {
      state.selectedMessage = { target, seq };
      const msg = findViewMessage(state.view, target, seq);
      if (state.selectedTarget?.kind !== "all") {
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
      }
      if (msg) {
        if (!matchesMessage(target, msg, state.filterAgent, "")) state.filterAgent = "";
        if (!matchesMessage(target, msg, "", state.searchQuery)) {
          state.searchQuery = "";
          const searchEl = document.getElementById("search-input");
          if (searchEl) searchEl.value = "";
        }
      }
      renderAll({ revealSelection: true });
    },

    // jumpToLatest scrolls #message-stream to the live bottom.
    jumpToLatest() {
      state.selectedMessage = null;
      const streamEl = document.getElementById("message-stream");
      if (streamEl) streamEl.scrollTop = streamEl.scrollHeight;
      updateJumpLatestButton();
    },

    // setFilterAgent toggles filtering messages by @handle.
    setFilterAgent(handle) {
      const clean = String(handle || "").replace(/^@/, "");
      state.filterAgent = state.filterAgent === clean ? "" : clean;
      state.mobileNavOpen = false;
      renderAll();
    },

    // setReplyTo attaches a parent channel message to the composer and focuses #send-text.
    setReplyTo(channelName, seq, sender, human = false, model = "") {
      const parentMsg = findViewMessage(state.view, channelName, seq);
      const rawExcerpt = parentMsg
        ? String(parentMsg.text || "").trim().split(/\r?\n/)[0].slice(0, 72)
        : "";
      state.replyTo = {
        target: channelName,
        seq,
        sender,
        human: Boolean(human),
        model: String(model || ""),
        excerpt: rawExcerpt,
      };
      syncComposerUI();
      document.getElementById("send-text")?.focus();
      window.ChorusMention?.refresh();
    },

    // clearReply detaches the active reply parent from the composer.
    clearReply() {
      state.replyTo = null;
      syncComposerUI();
      window.ChorusMention?.refresh();
    },

    // composeDM opens the 1:1 direct-message conversation with @handle and focuses #send-text.
    composeDM(handle) {
      const clean = String(handle || "").replace(/^@/, "");
      if (!clean) return;
      state.replyTo = null;
      state.mobileNavOpen = false;
      state.planOpen = false;
      const me = currentUserHandle() || "you";
      const pair = pairForHandles(me, clean);
      state.selectedTarget = pair;
      state.dmRecipientOverride = clean;
      writeHashState();
      renderAll({ forceBottom: true });
      document.getElementById("send-text")?.focus();
      window.ChorusMention?.refresh();
    },

    // inspectAgent opens or toggles the participant details popover anchored to anchorEl.
    inspectAgent(handle, anchorEl) {
      const clean = String(handle || "").replace(/^@/, "");
      if (!clean) return;
      window.ChorusStream?.inspectAgent?.(document.getElementById("agent-details"), clean, state, actions, anchorEl);
    },

    // dismissAttention marks a "target:seq" question resolved in localStorage.
    dismissAttention(coordKey) {
      const me = effectivePersonHandle();
      const swarm = state.activeSwarm;
      if (!coordKey || !me || !swarm) return;
      const set = dismissedAttentionKeys(swarm, me);
      set.add(String(coordKey));
      try {
        localStorage.setItem(`chorus_ack:${swarm}:${me.toLowerCase()}`, JSON.stringify([...set]));
      } catch {
        // Ignore storage quota failures.
      }
      renderAll();
    },

    // updatePin publishes a replacement pinned channel plan in swarm/channelName.
    async updatePin(swarm, channelName, text) {
      const agent = currentUserHandle();
      await publishHumanMessage(swarm, { agent, to: channelName, text, pin: true });
      if (state.activeSwarm === swarm) startSwarmLoop(swarm);
    },

    // pinExistingMessage promotes an existing channel message to the active plan.
    async pinExistingMessage(channelName, text) {
      const swarm = state.activeSwarm;
      if (!swarm || !channelName.startsWith("#")) return;
      try {
        await actions.updatePin(swarm, channelName, text);
        if (state.activeSwarm === swarm) {
          state.planOpen = true;
          renderAll();
        }
      } catch (err) {
        if (state.activeSwarm === swarm) {
          setComposerFeedback(err.message || "Failed to pin message.");
        }
      }
    },
  };

  // renderLiveStatus updates the sidebar connection status dot and retry countdown.
  function renderLiveStatus() {
    const pill = document.getElementById("live-status");
    const dot = document.getElementById("live-dot");
    const txt = document.getElementById("live-text");
    if (!pill || !dot || !txt) return;
    if (state.connectionState === "error") {
      pill.className = "live-indicator is-reconnecting";
      dot.className = "status-dot warn";
      const label = state.retryCountdownSec > 0 ? `Reconnecting (${state.retryCountdownSec}s)` : "Reconnecting…";
      txt.textContent = label;
      txt.hidden = false;
      pill.title = label;
    } else if (state.connectionState === "connecting") {
      pill.className = "live-indicator is-connecting";
      dot.className = "status-dot warn";
      txt.textContent = "Connecting…";
      txt.hidden = false;
      pill.title = "Connecting…";
    } else {
      pill.className = "live-indicator is-live";
      dot.className = "status-dot";
      txt.textContent = "Live";
      txt.hidden = true;
      pill.title = "Live connection active";
    }
  }

  // updateUnseenAndTitle tracks unseen incoming messages and updates document.title.
  function updateUnseenAndTitle(attention) {
    const me = effectivePersonHandle();
    if (!state.activeSwarm || !state.view || !me) {
      document.title = state.activeSwarm ? `${state.activeSwarm} · Chorus` : "Chorus";
      return 0;
    }
    const seenKey = `chorus_seen:${state.activeSwarm}:${me}`;
    let seenMs = Number(localStorage.getItem(seenKey)) || 0;
    const newestIncoming = attention.incoming.at(-1);
    const newestMs = newestIncoming?.message.sent_at_ms || 0;

    // Seed seenMs on first visit so older retained history does not inflate tab badges,
    // while unanswered questions still appear in For You and channel pills.
    if (seenMs === 0 && newestMs > 0 && attention.unansweredTotal === 0) {
      seenMs = newestMs;
      localStorage.setItem(seenKey, String(seenMs));
    }

    const pageVisible = document.visibilityState === "visible";
    if (pageVisible && newestMs > seenMs) {
      const sel = state.selectedTarget;
      const viewingAllIncoming = sel?.kind === "for-you" || sel?.kind === "all";
      const viewingNewestTarget = newestIncoming && (
        (sel?.kind === "channel" && sel.name === newestIncoming.target) ||
        (sel?.kind === "dm" && newestIncoming.target.startsWith("@"))
      );
      if (viewingAllIncoming || viewingNewestTarget) {
        seenMs = newestMs;
        localStorage.setItem(seenKey, String(seenMs));
      }
    }

    const unseen = attention.incoming.filter((e) => e.message.sent_at_ms > seenMs).length;
    const badgeCount = Math.max(unseen, attention.unansweredTotal);
    document.title = badgeCount > 0
      ? `(${badgeCount}) ${state.activeSwarm} · Chorus`
      : `${state.activeSwarm} · Chorus`;
    return badgeCount;
  }

  // renderSidebar updates the workspace picker, search visibility, For You +
  // channel navigation, live Team roster, Direct Messages, and user identity bar.
  function renderSidebar(attention) {
    const select = document.getElementById("swarm-select");
    updateSendButtonState();

    const allSwarms = new Set(state.swarms);
    if (state.activeSwarm) allSwarms.add(state.activeSwarm);
    const sortedSwarms = Array.from(allSwarms).sort();
    const swarmListKey = sortedSwarms.length > 0 ? sortedSwarms.join(",") : "__empty__";
    if (select) {
      select.disabled = sortedSwarms.length === 0;
      if (select.dataset.swarmListKey !== swarmListKey) {
        select.dataset.swarmListKey = swarmListKey;
        if (sortedSwarms.length === 0) {
          select.replaceChildren(el("option", { value: "", selected: true }, "No workspaces"));
        } else {
          select.replaceChildren(...sortedSwarms.map((s) => el("option", { value: s, selected: s === state.activeSwarm }, s)));
        }
      } else if (state.activeSwarm && select.value !== state.activeSwarm) {
        select.value = state.activeSwarm;
      }
    }
    renderLiveStatus();

    const handle = currentUserHandle();
    const idAvatar = document.getElementById("identity-avatar");
    const idHandle = document.getElementById("identity-handle");
    if (idAvatar) idAvatar.textContent = handle ? handle.slice(0, 2) : "?";
    if (idHandle) idHandle.textContent = handle ? `@${handle}` : "Set handle";

    const channels = state.view?.channels || [];
    const agents = state.view?.agents || [];
    const pairedDMs = state.pairedDMs || [];

    // Hide message search filter on brand-new workspaces with zero messages.
    const searchBox = document.getElementById("sidebar-search") || document.querySelector(".sidebar-search");
    if (searchBox) {
      const totalMsgs = channels.reduce((n, c) => n + (c.messages?.length || 0), 0)
        + (state.view?.inboxes || []).reduce((n, i) => n + (i.messages?.length || 0), 0);
      searchBox.hidden = Boolean(state.view) && totalMsgs === 0 && !state.searchQuery;
    }

    // 1. Primary Conversations Nav (For You + Channels + All Activity)
    const primaryNav = document.getElementById("primary-nav");
    if (primaryNav) {
      const navItems = [];
      const forYouActive = state.selectedTarget?.kind === "for-you";
      const forYouCount = attention.unansweredTotal;
      navItems.push(
        el("button", {
          type: "button",
          className: `nav-item${forYouActive ? " active" : ""}${forYouCount > 0 ? " has-attention" : ""}`,
          dataset: { navKey: "for-you" },
          onClick: () => actions.selectTarget({ kind: "for-you" }),
        },
        svgIcon("inbox", "icon icon-sm nav-icon"),
        el("span", { className: "nav-label" }, "For You"),
        forYouCount > 0
          ? el("span", { className: "attention-pill", "aria-label": `${forYouCount} needs reply` }, String(forYouCount))
          : null)
      );

      for (const ch of channels) {
        const isActive = state.selectedTarget?.kind === "channel" && state.selectedTarget.name === ch.name;
        const chAttn = attention.byChannel.get(ch.name)?.count || 0;
        navItems.push(
          el("button", {
            type: "button",
            className: `nav-item${isActive ? " active" : ""}${chAttn > 0 ? " has-attention" : ""}`,
            dataset: { navKey: `channel:${ch.name}` },
            onClick: () => actions.selectTarget({ kind: "channel", name: ch.name }),
          },
          svgIcon("hash", "icon icon-sm nav-icon"),
          el("span", { className: "nav-label" }, ch.name.replace(/^#/, "")),
          chAttn > 0
            ? el("span", { className: "attention-pill", "aria-label": `${chAttn} needs reply` }, `@${chAttn}`)
            : null)
        );
      }

      if (channels.length + pairedDMs.length > 1) {
        const allActive = state.selectedTarget?.kind === "all";
        navItems.push(
          el("button", {
            type: "button",
            className: `nav-item${allActive ? " active" : ""}`,
            dataset: { navKey: "all" },
            onClick: () => actions.selectTarget({ kind: "all" }),
          },
          svgIcon("layers", "icon icon-sm nav-icon"),
          el("span", { className: "nav-label" }, "All Activity"))
        );
      }
      primaryNav.replaceChildren(...navItems);
    }

    // Mobile hamburger attention dot
    const mobileDot = document.getElementById("mobile-attention-dot");
    if (mobileDot) {
      mobileDot.hidden = attention.unansweredTotal === 0;
    }

    // 2. Team Roster (non-human registered agents + any other human participants)
    const teamList = document.getElementById("team-list");
    const teamCount = document.getElementById("team-count");
    const meLower = handle.toLowerCase();
    const rosterAgents = agents.filter((a) => !(a.model === "human" && a.handle.toLowerCase() === meLower));
    if (teamCount) {
      teamCount.textContent = rosterAgents.length > 0 ? `${rosterAgents.length} online` : "0 online";
    }
    if (teamList) {
      if (rosterAgents.length === 0) {
        teamList.replaceChildren(
          el("li", { className: "team-empty" }, "No agents connected yet")
        );
      } else {
        teamList.replaceChildren(...rosterAgents.map((ag) => {
          const isHuman = ag.model === "human";
          const identity = resolveIdentity(ag.handle, ag.model || "", isHuman);
          const listening = Boolean(ag.watching_on_this_server);
          const statusLabel = isHuman
            ? "Human"
            : listening
              ? "Listening"
              : "Connected";
          const statusClass = isHuman ? "is-human" : (listening ? "is-online" : "is-idle");
          const subtitle = ag.role || (ag.model && ag.model !== "human" ? ag.model : "");
          const filtered = state.filterAgent === ag.handle;

          const avatar = el("span", { className: `team-avatar ${agentColorClass(ag.handle, ag.model)}`, "aria-hidden": "true" });
          if (identity.iconUrl && !isHuman) {
            const img = document.createElement("img");
            img.className = `agent-brand-logo provider-${identity.provider}`.trim();
            img.src = identity.iconUrl;
            img.alt = "";
            img.addEventListener("error", () => { avatar.textContent = ag.handle.slice(0, 2); });
            avatar.appendChild(img);
          } else {
            avatar.textContent = ag.handle.slice(0, 2);
          }

          return el("li", { className: "team-item" },
            el("button", {
              type: "button",
              className: `team-row-btn${filtered ? " is-filtered" : ""}`,
              dataset: { focusKey: `team:${ag.handle}` },
              onClick: (ev) => actions.inspectAgent(ag.handle, ev.currentTarget),
            },
            avatar,
            el("span", { className: "team-row-main" },
              el("span", { className: "team-row-top" },
                el("span", { className: "team-handle" }, `@${ag.handle}`),
                el("span", { className: `team-status ${statusClass}` },
                  el("span", { className: "team-status-dot", "aria-hidden": "true" }),
                  statusLabel)),
              subtitle ? el("span", { className: "team-role", title: subtitle }, subtitle) : null)));
        }));
      }
    }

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
    if (dmSection && dmNav) {
      dmSection.hidden = displayPairs.length === 0;
      if (displayPairs.length > 0) {
        dmNav.replaceChildren(...displayPairs.map((pair) => {
          const isActive = state.selectedTarget?.kind === "dm" && state.selectedTarget.pairKey === pair.pairKey;
          const dmAttn = attention.byDMPair.get(pair.pairKey)?.count || 0;
          const label = pair.a.toLowerCase() === meLower
            ? `@${pair.b}`
            : pair.b.toLowerCase() === meLower
              ? `@${pair.a}`
              : `@${pair.a} ↔ @${pair.b}`;
          return el("button", {
            type: "button",
            className: `nav-item dm-nav-item${isActive ? " active" : ""}${dmAttn > 0 ? " has-attention" : ""}`,
            dataset: { navKey: `dm:${pair.pairKey}` },
            onClick: () => actions.selectTarget({ kind: "dm", pairKey: pair.pairKey, a: pair.a, b: pair.b }),
          },
          el("span", { className: "nav-label", title: label }, label),
          dmAttn > 0 ? el("span", { className: "attention-pill" }, String(dmAttn)) : null);
        }));
      }
    }
  }

  // renderActiveFiltersBar renders active @agent filter chips in the stage header.
  function renderActiveFiltersBar() {
    const filtersBar = document.getElementById("active-filters-bar");
    if (!filtersBar) return;
    const chips = [];
    if (state.filterAgent) {
      chips.push(
        el("button", {
          type: "button",
          className: "chip-btn active",
          "aria-label": `Clear filter @${state.filterAgent}`,
          onClick: () => actions.setFilterAgent(""),
        },
        handleBadge(state.filterAgent),
        svgIcon("close", "icon icon-xs"))
      );
    }
    filtersBar.replaceChildren(...chips);
  }

  // updateJumpLatestButton toggles the floating "↓ Latest" button and bottom-pin state.
  function updateJumpLatestButton() {
    const btn = document.getElementById("btn-jump-latest");
    const streamEl = document.getElementById("message-stream");
    if (!btn || !streamEl) return;
    if (state.selectedTarget?.kind === "for-you") {
      btn.hidden = true;
      streamEl.classList.remove("has-jump-btn");
      return;
    }
    const dist = streamEl.scrollHeight - streamEl.scrollTop - streamEl.clientHeight;
    state.pinnedToBottom = dist <= 56;
    btn.hidden = dist <= 120;
    streamEl.classList.toggle("has-jump-btn", !btn.hidden);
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
    const mobilePlanModal = isSheetPlanViewport && state.planOpen && Boolean(planPane && !planPane.hidden);

    if (sidebar) {
      sidebar.classList.toggle("is-open", mobileNavModal);
      sidebar.inert = isMobileNavViewport ? !mobileNavModal : mobilePlanModal;
    }
    if (openBtn) {
      openBtn.setAttribute("aria-expanded", String(mobileNavModal));
    }
    if (planPane) {
      planPane.classList.toggle("is-sheet", isSheetPlanViewport);
      if (!planPane.hidden) {
        planPane.inert = mobileNavModal;
      }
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
    const meLower = state.awaiting.handle.toLowerCase();
    if (target.startsWith("#")) {
      const ch = (state.view.channels || []).find((c) => c.name === target);
      if (ch && (ch.messages || []).some((m) => m.seq > sentSeq && m.sender.toLowerCase() !== meLower)) {
        state.awaiting = null;
      }
    } else if (target.startsWith("@")) {
      const peer = target.slice(1).toLowerCase();
      const answered = (state.view.inboxes || []).some((ib) =>
        ib.recipient.toLowerCase() === meLower
        && (ib.messages || []).some((m) => m.sender.toLowerCase() === peer && m.sent_at_ms >= (state.awaiting.sentAtMs || 0))
      );
      if (answered) state.awaiting = null;
    }
  }

  // renderAll reconciles state and updates sidebar, composer, stream, and modal overlays.
  function renderAll(opts = {}) {
    state.pairedDMs = buildPairedDMs(state.view?.inboxes || []);
    const attention = computeAttention(state.view, effectivePersonHandle());
    reconcileSelectedTarget(state.view, state.pairedDMs, attention);
    reconcileAwaiting();
    updateUnseenAndTitle(attention);
    renderSidebar(attention);
    renderActiveFiltersBar();
    syncComposerUI();
    window.ChorusMention?.refresh();

    const streamEl = document.getElementById("message-stream");
    const scrollSnapshot = window.ChorusStream?.captureScrollSnapshot
      ? window.ChorusStream.captureScrollSnapshot(streamEl, streamEl)
      : null;

    if (window.ChorusStream?.render) {
      window.ChorusStream.render(
        {
          scrollEl: streamEl,
          streamEl,
          goalBarEl: document.getElementById("goal-bar"),
          planPaneEl: document.getElementById("plan-pane"),
          planToggleBtn: document.getElementById("btn-toggle-plan"),
          detailsEl: document.getElementById("agent-details"),
          titleEl: document.getElementById("active-title"),
          subtitleEl: document.getElementById("active-subtitle"),
          scrollSnapshot,
          forceBottom: Boolean(opts.forceBottom),
          revealSelection: Boolean(opts.revealSelection),
        },
        state,
        actions
      );
    }

    syncModalOverlays();
    updateJumpLatestButton();
  }

  // pickBestInitialSwarm selects the workspace needing the person's reply (or
  // most recently active) rather than blindly landing on alphabetical swarms[0].
  async function pickBestInitialSwarm(swarms, signal) {
    if (!swarms || swarms.length === 0) return "";
    if (swarms.length === 1) return swarms[0];
    const me = currentUserHandle() || "raphael";
    const candidates = swarms.slice(0, 8);
    const inspected = await Promise.all(candidates.map(async (name) => {
      try {
        const res = await fetch(`/swarms/${encodeURIComponent(name)}/view?wait=0`, {
          headers: { Accept: "application/json" },
          signal,
        });
        if (!res.ok) return null;
        const view = await res.json();
        const attn = computeAttention(view, me, name);
        let latestMs = 0;
        for (const ch of view.channels || []) {
          for (const m of ch.messages || []) latestMs = Math.max(latestMs, m.sent_at_ms || 0);
        }
        for (const ib of view.inboxes || []) {
          for (const m of ib.messages || []) latestMs = Math.max(latestMs, m.sent_at_ms || 0);
        }
        return { name, unanswered: attn.unansweredTotal, latestMs };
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
    state.etag = "";
    state.connectionState = "connecting";
    state.retryCountdownSec = 0;

    if (switchedSwarm || !nextSwarm) {
      state.replyTo = null;
      state.dmRecipientOverride = "";
      state.planOpen = false;
      state.awaiting = null;
      setComposerFeedback("");
      state.view = null;
      renderAll({ forceBottom: true });
    } else {
      renderLiveStatus();
    }

    let retryDelaySec = 1;
    while (!abortCtrl.signal.aborted) {
      try {
        if (!nextSwarm) {
          const swarms = await fetchSwarms(abortCtrl.signal);
          if (abortCtrl.signal.aborted) return;
          state.connectionState = "live";
          state.retryCountdownSec = 0;
          retryDelaySec = 1;
          renderLiveStatus();
          const hashSwarm = readHashState().swarm;
          if (hashSwarm || swarms.length > 0) {
            const chosen = hashSwarm || await pickBestInitialSwarm(swarms, abortCtrl.signal);
            if (abortCtrl.signal.aborted) return;
            startSwarmLoop(chosen);
            return;
          }
          await new Promise((r) => setTimeout(r, 2000));
          continue;
        }

        const isUnbound = Boolean(
          state.view &&
          !state.swarms.includes(nextSwarm) &&
          !(state.view.agents?.length || state.view.channels?.length || state.view.inboxes?.length)
        );
        const waitSec = !state.etag ? 0 : (isUnbound ? 2 : 25);
        const headers = { Accept: "application/json" };
        if (state.etag) {
          headers["If-None-Match"] = state.etag;
        }
        const url = `/swarms/${encodeURIComponent(nextSwarm)}/view?wait=${waitSec}`;
        const res = await fetch(url, { headers, signal: abortCtrl.signal });
        window.ChorusUpdate?.checkUIBuild(res);

        if (res.status === 304) {
          state.connectionState = "live";
          state.retryCountdownSec = 0;
          retryDelaySec = 1;
          renderLiveStatus();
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
        if (!newEtag) {
          throw new Error("Missing ETag header");
        }
        const firstLoadForSwarm = !state.view;
        state.etag = newEtag;
        state.view = viewData;
        state.connectionState = "live";
        state.retryCountdownSec = 0;
        retryDelaySec = 1;

        try {
          await fetchSwarms(abortCtrl.signal);
        } catch {
          // Render view even if swarm list refresh fails
        }
        if (abortCtrl.signal.aborted) return;
        renderAll({ forceBottom: firstLoadForSwarm });
      } catch {
        if (abortCtrl.signal.aborted) return;
        state.connectionState = "error";
        for (let rem = retryDelaySec; rem > 0; rem--) {
          if (abortCtrl.signal.aborted) return;
          state.retryCountdownSec = rem;
          renderLiveStatus();
          await new Promise((r) => setTimeout(r, 1000));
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
  // returning both the message coordinate and server-assigned sent_at_ms timestamp.
  async function publishHumanMessage(swarm, args) {
    const { agent, to, text, pin, reply_to } = args;
    if (!swarm) throw new Error("Select a workspace before sending.");
    if (state.activeSwarm !== swarm || state.view?.swarm !== swarm) {
      throw new Error(`Return to workspace ${swarm} and wait for it to load before sending.`);
    }
    if (!/^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$/.test(agent)) {
      throw new Error("Set a valid handle under You in the left sidebar (1–32 letters, digits, dashes, or underscores).");
    }
    if (!/^(#|@)[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$/.test(to)) {
      throw new Error("Select a channel or participant before sending.");
    }
    if (!text.trim()) throw new Error("Write a message before sending.");
    if ([...text].length > MAX_MESSAGE_CHARS) {
      throw new Error(`Message exceeds ${MAX_MESSAGE_CHARS.toLocaleString()} character limit.`);
    }

    const res = await fetch(`/swarms/${encodeURIComponent(swarm)}/messages`, {
      method: "POST",
      headers: { "Content-Type": "application/json", Accept: "application/json" },
      body: JSON.stringify({ sender: agent, kind: "human", to, text, pin: Boolean(pin), reply_to }),
    });
    const payload = await res.json().catch(() => null);
    if (!res.ok) {
      throw new Error(payload?.message || `Failed to send message (HTTP ${res.status}).`);
    }
    localStorage.setItem("chorus_handle", agent);
    return {
      sentKey: `${payload.target}:${payload.message.seq}`,
      sentAtMs: Number(payload.message.sent_at_ms) || 0,
    };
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

  // sendMessage publishes the composer draft, transitions agent-pair DM views to
  // the user's own 1:1 thread when sending a DM, and arms the waiting indicator.
  async function sendMessage() {
    const textInput = document.getElementById("send-text");
    const sendBtn = document.getElementById("btn-send");
    const agent = currentUserHandle();
    const to = composerTarget();
    const text = (textInput.value || "").trim();
    const swarm = state.activeSwarm;
    if (!text) return;

    sendBtn.disabled = true;
    setComposerFeedback("");
    try {
      const sendArgs = { agent, to, text, pin: false };
      if (state.replyTo && to === state.replyTo.target) {
        sendArgs.reply_to = state.replyTo.seq;
      }
      const { sentKey, sentAtMs } = await publishHumanMessage(swarm, sendArgs);

      if (state.activeSwarm === swarm) {
        textInput.value = "";
        updateTextareaHeight(textInput);
        updateCharCounter(textInput);
        window.ChorusMention?.refresh();
        state.replyTo = null;
        if (to.startsWith("@") && state.selectedTarget?.kind === "dm") {
          const peer = to.slice(1);
          state.selectedTarget = pairForHandles(agent, peer);
          state.dmRecipientOverride = peer;
          writeHashState();
        }
        state.awaiting = { swarm, handle: agent, sentKey, sentAtMs };
        syncComposerUI();
        startSwarmLoop(swarm);
      }
    } catch (err) {
      if (state.activeSwarm === swarm) {
        setComposerFeedback(err.message || "Failed to send message.");
      }
    } finally {
      updateSendButtonState();
    }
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
    button.replaceChildren(svgIcon(dark ? "sun" : "moon", "icon"));
    button.setAttribute("aria-label", label);
    button.title = label;
  }

  // setIdentityPopoverOpen opens or closes #identity-popover, restoring focus
  // to #btn-identity only on explicit keyboard/button dismissal.
  function setIdentityPopoverOpen(next, restoreFocus = true) {
    const popover = document.getElementById("identity-popover");
    const btn = document.getElementById("btn-identity");
    if (!popover || !btn) return;
    state.identityOpen = next;
    popover.hidden = !next;
    btn.setAttribute("aria-expanded", String(next));
    if (next) {
      document.getElementById("send-handle")?.focus();
      document.getElementById("send-handle")?.select?.();
    } else if (restoreFocus) {
      btn.focus?.({ preventScroll: true });
    }
  }

  // initEvents wires DOM, keyboard, resize, visibility, and hashchange listeners.
  function initEvents() {
    const handleInput = document.getElementById("send-handle");
    const savedHandle = localStorage.getItem("chorus_handle");
    if (savedHandle && handleInput) {
      handleInput.value = savedHandle;
      state.userHandle = savedHandle;
    } else if (handleInput) {
      state.userHandle = handleInput.value.trim();
    }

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

    document.getElementById("search-input")?.addEventListener("input", (e) => {
      state.searchQuery = e.target.value || "";
      renderAll();
    });

    document.getElementById("btn-toggle-plan")?.addEventListener("click", () => {
      actions.togglePlan();
    });

    document.getElementById("btn-open-sidebar")?.addEventListener("click", () => {
      actions.toggleMobileNav(true);
    });
    document.getElementById("btn-close-sidebar")?.addEventListener("click", () => {
      actions.toggleMobileNav(false);
    });
    document.getElementById("sheet-backdrop")?.addEventListener("click", () => {
      if (state.mobileNavOpen) actions.toggleMobileNav(false);
      else if (state.planOpen) actions.togglePlan(false);
    });

    document.getElementById("btn-identity")?.addEventListener("click", () => {
      setIdentityPopoverOpen(!state.identityOpen);
    });
    document.getElementById("btn-identity-done")?.addEventListener("click", () => {
      setIdentityPopoverOpen(false);
    });
    handleInput?.addEventListener("input", () => {
      const clean = handleInput.value.trim().replace(/^@/, "");
      state.userHandle = clean;
      if (clean) localStorage.setItem("chorus_handle", clean);
      setComposerFeedback("");
      renderAll();
    });
    handleInput?.addEventListener("keydown", (e) => {
      if (e.key === "Enter" && !e.isComposing && e.keyCode !== 229) {
        e.preventDefault();
        setIdentityPopoverOpen(false);
      } else if (e.key === "Escape" && !e.isComposing) {
        e.preventDefault();
        setIdentityPopoverOpen(false);
      }
    });

    const composerForm = document.getElementById("composer-form");
    const sendText = document.getElementById("send-text");
    composerForm?.addEventListener("submit", (e) => {
      e.preventDefault();
      void sendMessage();
    });
    sendText?.addEventListener("input", () => {
      setComposerFeedback("");
      updateTextareaHeight(sendText);
      updateCharCounter(sendText);
      updateSendButtonState();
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
    streamEl?.addEventListener("scroll", () => {
      updateJumpLatestButton();
    }, { passive: true });
    document.getElementById("btn-jump-latest")?.addEventListener("click", () => {
      actions.jumpToLatest();
    });

    // Global light-dismiss for popovers and keyboard shortcuts ("/" to filter, Escape to close overlays)
    document.addEventListener("pointerdown", (e) => {
      if (!(e.target instanceof Element)) return;
      const detailsEl = document.getElementById("agent-details");
      const isAgentTrigger = Boolean(
        e.target.closest("[data-inspect-handle], .message-sender-btn, .team-row-btn")
      );
      if (detailsEl && !detailsEl.hidden && !detailsEl.contains(e.target) && !isAgentTrigger) {
        window.ChorusStream?.closeAgentDrawer?.(detailsEl, false);
      }
      if (state.identityOpen && !e.target.closest("#identity-popover, #btn-identity")) {
        setIdentityPopoverOpen(false, false);
      }
    });

    document.addEventListener("keydown", (e) => {
      if (e.defaultPrevented || e.isComposing) return;
      const tag = document.activeElement?.tagName;
      const inEditable = tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || document.activeElement?.isContentEditable;
      if (e.key === "/" && !inEditable && !e.metaKey && !e.ctrlKey && !e.altKey) {
        e.preventDefault();
        if ((window.innerWidth || 1280) < 768 && !state.mobileNavOpen) {
          actions.toggleMobileNav(true);
        }
        document.getElementById("search-input")?.focus();
        return;
      }
      if (e.key === "Escape") {
        const detailsEl = document.getElementById("agent-details");
        if (detailsEl && !detailsEl.hidden) {
          e.preventDefault();
          window.ChorusStream?.closeAgentDrawer?.(detailsEl, true);
          return;
        }
        if (state.identityOpen) {
          e.preventDefault();
          setIdentityPopoverOpen(false);
          return;
        }
        if (state.mobileNavOpen) {
          e.preventDefault();
          actions.toggleMobileNav(false);
          return;
        }
        if (state.planOpen) {
          const pinEditor = document.getElementById("plan-pane")?.querySelector(".pin-editor");
          if (pinEditor) {
            if (pinEditor.getAttribute("aria-busy") !== "true") {
              e.preventDefault();
              pinEditor.querySelector('[data-focus-key^="pin-cancel:"]')?.click();
            }
            return;
          }
          e.preventDefault();
          actions.togglePlan(false);
        }
      }
    });

    window.addEventListener("resize", () => {
      syncModalOverlays();
      const streamEl = document.getElementById("message-stream");
      if (streamEl && state.pinnedToBottom && state.selectedTarget?.kind !== "for-you") {
        streamEl.scrollTop = streamEl.scrollHeight;
      }
      updateJumpLatestButton();
    });

    document.addEventListener("visibilitychange", () => {
      if (document.visibilityState === "visible" && state.view) {
        const attention = computeAttention(state.view, effectivePersonHandle());
        updateUnseenAndTitle(attention);
      }
    });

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
        const attention = computeAttention(state.view, effectivePersonHandle());
        const nextTarget = resolveTarget(h.target, state.view.channels || [], state.pairedDMs, attention);
        actions.selectTarget(nextTarget);
      }
    });
  }

  // ChorusUI exports shared state, actions, and identity/rendering helpers to
  // stream.js and mention.js.
  window.ChorusUI = {
    state,
    actions,
    el,
    agentColorClass,
    resolveIdentity,
    handleBadge,
    svgIcon,
    matchesMessage,
    composerTarget,
    computeAttention,
  };

  // boot initializes listeners, preloads brand icons, starts update checks, and
  // launches the workspace long-polling loop.
  function boot() {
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
