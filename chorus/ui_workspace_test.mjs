// Exercise the Chorus Studio workspace controller (app.js + stream.js):
// attention-first channel landing, compact scrubber-free SVG discussion map,
// single-header goal + read-only Plan split pane, tucked search, flat
// badge-free message rows, inline waiting-row lifecycle, and 16,000-char limits.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import vm from 'node:vm';

const markedSource = await readFile(new URL('./ui/marked.umd.js', import.meta.url), 'utf8');
const streamSource = await readFile(new URL('./ui/stream.js', import.meta.url), 'utf8');
const appSource = await readFile(new URL('./ui/app.js', import.meta.url), 'utf8');

// classSet simulates DOMTokenList for classList checks.
function classSet(initial = '') {
  const set = new Set(String(initial).split(/\s+/).filter(Boolean));
  return {
    add: (...names) => names.forEach((n) => set.add(n)),
    remove: (...names) => names.forEach((n) => set.delete(n)),
    contains: (n) => set.has(n),
    toggle: (n, force) => {
      const next = force === undefined ? !set.has(n) : Boolean(force);
      if (next) set.add(n);
      else set.delete(n);
      return next;
    },
    toString: () => [...set].join(' '),
  };
}

// matchesPart evaluates one compound CSS selector (tag, classes, attributes).
function matchesPart(node, raw) {
  let s = raw.trim();
  if (!s) return false;
  const attrs = [];
  s = s.replace(/\[([^\]^=]+)(?:(\^?=)["']([^"']*)["'])?\]/g, (_, name, op, val) => {
    attrs.push([name, op || '=', val]);
    return '';
  });
  const parts = s.split(/(?=[.#])/);
  for (const part of parts) {
    if (!part) continue;
    if (part.startsWith('.')) {
      if (!node.classList.contains(part.slice(1))) return false;
    } else if (part.startsWith('#')) {
      if (node.id !== part.slice(1)) return false;
    } else if (node.tagName !== part.toUpperCase()) {
      return false;
    }
  }
  for (const [name, op, val] of attrs) {
    if (name === 'hidden') {
      if (!node.hidden) return false;
    } else if (name === 'inert') {
      if (!node.inert) return false;
    } else if (name.startsWith('data-')) {
      const camel = name.slice(5).replace(/-([a-z])/g, (_, c) => c.toUpperCase());
      if (!(camel in node.dataset)) return false;
      if (val !== undefined) {
        const actual = String(node.dataset[camel]);
        if (op === '^=' ? !actual.startsWith(val) : actual !== val) return false;
      }
    } else {
      const actual = name === 'type' ? (node.type || node.attributes.type) : node.attributes[name];
      if (actual === undefined) return false;
      if (val !== undefined) {
        const str = String(actual);
        if (op === '^=' ? !str.startsWith(val) : str !== val) return false;
      }
    }
  }
  return true;
}

// matchesSelector evaluates simple and descendant CSS selectors used in tests.
function matchesSelector(node, selector) {
  return String(selector).split(',').some((branch) => {
    const chain = branch.trim().split(/\s+/).filter(Boolean);
    if (chain.length === 0 || !matchesPart(node, chain.at(-1))) return false;
    let cur = node.parentElement;
    for (let i = chain.length - 2; i >= 0; i--) {
      while (cur && cur.nodeType === 1 && !matchesPart(cur, chain[i])) {
        cur = cur.parentElement;
      }
      if (!cur || cur.nodeType !== 1) return false;
      cur = cur.parentElement;
    }
    return true;
  });
}

// nodeText concatenates visible text content across simulated DOM children.
function nodeText(node) {
  if (node === null || node === undefined) return '';
  if (typeof node === 'string') return node;
  if (node.nodeType === 3) return node.nodeValue;
  return (node.childNodes || []).map(nodeText).join('');
}

// createWorkspaceHarness boots marked.umd.js, stream.js, and app.js inside an
// isolated vm context with deterministic fetch/long-poll control.
function createWorkspaceHarness({ initialView, swarms = ['passkey-rollout'], handle = '', hash = '', conflictSender = '' } = {}) {
  let currentView = initialView;
  let currentEtag = '"v1"';
  const posted = [];
  const storage = new Map(handle ? [['chorus_handle', handle]] : []);

  class FakeNode {
    constructor(tag, isFragment = false) {
      this.nodeType = isFragment ? 11 : 1;
      this.tagName = isFragment ? '#FRAGMENT' : tag.toUpperCase();
      this.id = '';
      this.hidden = false;
      this.inert = false;
      this.open = false;
      this.disabled = false;
      this.readOnly = false;
      this.checked = false;
      this.value = '';
      this.placeholder = '';
      this.type = '';
      this.rows = 1;
      this.scrollTop = 0;
      this.scrollHeight = 400;
      this.clientHeight = 400;
      this.isConnected = true;
      this.dataset = {};
      this.attributes = {};
      this.style = {};
      this._className = '';
      this.classList = classSet('');
      this.childNodes = [];
      this.parentElement = null;
      this._listeners = new Map();
    }
    get className() { return this._className; }
    set className(v) {
      this._className = String(v || '');
      this.classList = classSet(this._className);
    }
    get children() { return this.childNodes.filter((c) => c.nodeType === 1); }
    get lastChild() { return this.childNodes.at(-1) || null; }
    get textContent() { return nodeText(this); }
    set textContent(v) {
      this.childNodes = [];
      if (v !== '' && v !== null && v !== undefined) {
        this.append({ nodeType: 3, nodeValue: String(v), parentElement: this });
      }
    }
    setAttribute(k, v) {
      this.attributes[k] = String(v);
      if (k === 'id') this.id = String(v);
      if (k === 'class') this.className = String(v);
      if (k === 'type') this.type = String(v);
      if (k === 'value') this.value = String(v);
      if (k === 'hidden') this.hidden = true;
    }
    removeAttribute(k) {
      delete this.attributes[k];
      if (k === 'class') this.className = '';
      if (k === 'hidden') this.hidden = false;
    }
    getAttribute(k) { return this.attributes[k] ?? null; }
    addEventListener(type, cb) {
      const list = this._listeners.get(type) || [];
      list.push(cb);
      this._listeners.set(type, list);
    }
    async dispatch(type, init = {}) {
      let prevented = false;
      const ev = {
        type,
        target: init.target || this,
        currentTarget: this,
        key: init.key || '',
        keyCode: init.keyCode || 0,
        shiftKey: Boolean(init.shiftKey),
        metaKey: Boolean(init.metaKey),
        ctrlKey: Boolean(init.ctrlKey),
        altKey: Boolean(init.altKey),
        isComposing: Boolean(init.isComposing),
        get defaultPrevented() { return prevented; },
        preventDefault() { prevented = true; },
        stopPropagation() {},
      };
      for (const cb of this._listeners.get(type) || []) {
        await cb(ev);
      }
      return ev;
    }
    async click() {
      return this.dispatch('click');
    }
    append(...items) {
      for (const item of items) {
        if (item === null || item === undefined || item === false) continue;
        if (typeof item === 'string' || typeof item === 'number') {
          this.childNodes.push({ nodeType: 3, nodeValue: String(item), parentElement: this });
        } else if (item.nodeType === 11) {
          for (const ch of item.childNodes.splice(0)) {
            ch.parentElement = this;
            this.childNodes.push(ch);
          }
        } else {
          item.parentElement = this;
          this.childNodes.push(item);
        }
      }
    }
    appendChild(item) { this.append(item); return item; }
    replaceChildren(...items) {
      this.childNodes = [];
      this.append(...items);
    }
    remove() {
      if (!this.parentElement) return;
      this.parentElement.childNodes = this.parentElement.childNodes.filter((c) => c !== this);
      this.parentElement = null;
    }
    contains(other) {
      let cur = other;
      while (cur) {
        if (cur === this) return true;
        cur = cur.parentElement;
      }
      return false;
    }
    matches(sel) { return matchesSelector(this, sel); }
    closest(sel) {
      let cur = this;
      while (cur && cur.nodeType === 1) {
        if (cur.matches(sel)) return cur;
        cur = cur.parentElement;
      }
      return null;
    }
    querySelectorAll(sel) {
      const out = [];
      const walk = (root) => {
        for (const ch of root.childNodes) {
          if (ch.nodeType === 1) {
            if (ch.matches(sel)) out.push(ch);
            walk(ch);
          }
        }
      };
      walk(this);
      return out;
    }
    querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
    getBoundingClientRect() { return { top: 0, bottom: 32, left: 0, right: 200, width: 200, height: 32 }; }
    focus() { document.activeElement = this; }
    select() {}
    scrollIntoView() {}
  }

  const root = new FakeNode('body');
  const byId = new Map();
  const makeId = (tag, id, props = {}) => {
    const n = new FakeNode(tag);
    n.id = id;
    Object.assign(n, props);
    byId.set(id, n);
    root.append(n);
    return n;
  };

  makeId('aside', 'sidebar');
  makeId('div', 'sidebar-workspace-bar');
  makeId('div', 'swarm-single', { hidden: true });
  makeId('div', 'swarm-picker');
  makeId('select', 'swarm-select');
  makeId('span', 'live-status');
  makeId('span', 'live-dot');
  makeId('span', 'live-text');
  makeId('button', 'btn-toggle-search', { hidden: true });
  makeId('button', 'btn-close-sidebar');
  const sidebarSearch = makeId('search', 'sidebar-search', { hidden: true });
  sidebarSearch.append(
    makeId('input', 'search-input'),
    makeId('button', 'btn-clear-search'),
  );
  makeId('nav', 'primary-nav');
  makeId('ul', 'team-list');
  makeId('div', 'dm-section', { hidden: true });
  makeId('nav', 'dm-nav');
  makeId('button', 'theme-toggle');
  makeId('div', 'stage-column');
  makeId('button', 'btn-open-sidebar');
  makeId('span', 'mobile-attention-dot', { hidden: true });
  makeId('h1', 'active-title');
  makeId('span', 'active-subtitle');
  makeId('button', 'btn-toggle-plan', { hidden: true });
  makeId('section', 'discussion-map', { hidden: true });
  makeId('div', 'message-stream');
  makeId('button', 'btn-jump-latest', { hidden: true });
  const composerDock = makeId('footer', 'composer-dock');
  const composerForm = makeId('form', 'composer-form');
  composerDock.append(composerForm);
  composerForm.append(
    makeId('div', 'composer-context-bar', { hidden: true }),
    makeId('input', 'send-target', { value: '' }),
    makeId('div', 'composer-readonly-hint', { hidden: true }),
    makeId('div', 'composer-row'),
    makeId('div', 'composer-feedback', { hidden: true }),
  );
  byId.get('composer-row').append(
    makeId('label', 'send-text-label'),
    makeId('textarea', 'send-text'),
    makeId('span', 'char-count', { hidden: true }),
    makeId('button', 'btn-send'),
  );
  makeId('aside', 'plan-pane', { hidden: true });
  makeId('div', 'sheet-backdrop', { hidden: true });
  makeId('div', 'agent-details', { hidden: true });

  const documentListeners = new Map();
  const document = {
    readyState: 'complete',
    visibilityState: 'visible',
    title: 'Chorus',
    activeElement: null,
    documentElement: { dataset: {} },
    getElementById(id) { return byId.get(id) || root.querySelector(`#${id}`); },
    querySelector(sel) { return root.querySelector(sel); },
    querySelectorAll(sel) { return root.querySelectorAll(sel); },
    createElement(tag) { return new FakeNode(tag); },
    createElementNS(_, tag) { return new FakeNode(tag); },
    createTextNode(v) { return { nodeType: 3, nodeValue: String(v), parentElement: null }; },
    createDocumentFragment() { return new FakeNode('#fragment', true); },
    addEventListener(type, cb) {
      const list = documentListeners.get(type) || [];
      list.push(cb);
      documentListeners.set(type, list);
    },
  };

  const location = { hash };
  const window = {
    innerWidth: 1280,
    innerHeight: 820,
    location,
    addEventListener() {},
    matchMedia() { return { matches: true, addEventListener() {} }; },
  };

  let pendingLongPolls = [];
  async function fetch(url, opts = {}) {
    if (url === '/swarms') {
      return { ok: true, status: 200, headers: new Map(), async json() { return { swarms }; } };
    }
    if (url.includes('/messages') && opts.method === 'POST') {
      const body = JSON.parse(opts.body);
      const blocked = Array.isArray(conflictSender) ? conflictSender.includes(body.sender) : (conflictSender && body.sender === conflictSender);
      if (blocked) {
        return {
          ok: false,
          status: 409,
          headers: new Map(),
          async json() { return { message: `agent "${body.sender}" is already registered in another swarm` }; },
        };
      }
      posted.push(body);
      const seq = 99 + posted.length;
      // Use a server clock intentionally far earlier than Date.now() to verify
      // awaiting compares Redis sent_at_ms to Redis sent_at_ms without skew.
      const serverSentAtMs = 10000 + posted.length * 100;
      if (body.to.startsWith('#')) {
        const ch = currentView.channels.find((c) => c.name === body.to);
        if (ch) {
          const msg = { seq, sender: body.sender, human: true, sent_at_ms: serverSentAtMs, text: body.text, reply_to: body.reply_to };
          ch.messages.push(msg);
          if (body.pin) ch.pin = msg;
        }
      } else if (body.to.startsWith('@')) {
        const recipient = body.to.slice(1);
        let ib = currentView.inboxes.find((i) => i.recipient === recipient);
        if (!ib) {
          ib = { recipient, head_seq: 0, read_seq: 0, messages: [] };
          currentView.inboxes.push(ib);
        }
        ib.head_seq = seq;
        ib.messages.push({ seq, sender: body.sender, human: true, sent_at_ms: serverSentAtMs, text: body.text });
      }
      currentEtag = `"v${1 + posted.length}"`;
      return {
        ok: true,
        status: 200,
        headers: new Map(),
        async json() { return { target: body.to, message: { seq, sent_at_ms: serverSentAtMs } }; },
      };
    }
    if (url.includes('/view?wait=0')) {
      return {
        ok: true,
        status: 200,
        headers: { get: (k) => (k.toLowerCase() === 'etag' ? currentEtag : null) },
        async json() { return currentView; },
      };
    }
    // Hold long-polls until explicitly settled or aborted so tests stay deterministic.
    return new Promise((resolve, reject) => {
      if (opts.signal?.aborted) {
        reject(new DOMException('Aborted', 'AbortError'));
        return;
      }
      opts.signal?.addEventListener('abort', () => reject(new DOMException('Aborted', 'AbortError')));
      pendingLongPolls.push(resolve);
    });
  }

  const context = {
    window,
    document,
    globalThis: null,
    Node: FakeNode,
    Element: FakeNode,
    AbortController,
    DOMException,
    URL,
    URLSearchParams,
    Intl,
    CSS: { supports: () => false },
    history: {
      replaceState(_, __, nextHash) { location.hash = nextHash; },
    },
    localStorage: {
      getItem: (k) => (storage.has(k) ? storage.get(k) : null),
      setItem: (k, v) => storage.set(k, String(v)),
    },
    navigator: { clipboard: { async writeText() {} } },
    fetch,
    setTimeout: (fn, ms) => setTimeout(fn, ms).unref(),
    clearTimeout,
  };
  context.globalThis = context;
  vm.runInNewContext(markedSource, context);
  vm.runInNewContext(streamSource, context);
  vm.runInNewContext(appSource, context);

  const flush = () => new Promise((r) => setTimeout(r, 15));

  return {
    window,
    document,
    byId,
    posted,
    storage,
    flush,
    async dispatchDocument(type, init = {}) {
      let prevented = false;
      const ev = {
        type,
        target: init.target || root,
        key: init.key || '',
        keyCode: init.keyCode || 0,
        shiftKey: Boolean(init.shiftKey),
        metaKey: Boolean(init.metaKey),
        ctrlKey: Boolean(init.ctrlKey),
        altKey: Boolean(init.altKey),
        isComposing: Boolean(init.isComposing),
        get defaultPrevented() { return prevented; },
        preventDefault() { prevented = true; },
        stopPropagation() {},
      };
      for (const cb of documentListeners.get(type) || []) {
        await cb(ev);
      }
      return ev;
    },
    pushLiveView(nextView, nextEtag = `"v-${Date.now()}"`) {
      currentView = nextView;
      currentEtag = nextEtag;
      const resolvers = pendingLongPolls.splice(0);
      for (const resolve of resolvers) {
        resolve({
          ok: true,
          status: 200,
          headers: { get: (k) => (k.toLowerCase() === 'etag' ? currentEtag : null) },
          async json() { return currentView; },
        });
      }
    },
  };
}

test('attention-first landing picks #passkeys with human blocker, folds goal into #active-subtitle, and renders compact SVG discussion map', async () => {
  const initialView = {
    swarm: 'passkey-rollout',
    agents: [
      { handle: 'claude', model: 'claude-sonnet-4-6', role: 'Lead', channels: ['#passkeys'], last_seen_unix: Math.floor(Date.now() / 1000), watching_on_this_server: true },
      { handle: 'codex', model: 'gpt-5.4', role: 'Verifier', channels: ['#passkeys', '#benchmarks'], last_seen_unix: Math.floor(Date.now() / 1000), watching_on_this_server: true },
    ],
    channels: [
      {
        name: '#benchmarks',
        head_seq: 1,
        positions: [{ handle: 'codex', read_seq: 1, behind: 0, mentioned: false }],
        pin: null,
        messages: [{ seq: 1, sender: 'codex', model: 'gpt-5.4', sent_at_ms: 5000, text: 'Routine p99 benchmark check complete.' }],
      },
      {
        name: '#passkeys',
        head_seq: 3,
        positions: [
          { handle: 'claude', read_seq: 1, behind: 2, mentioned: true },
          { handle: 'codex', read_seq: 3, behind: 0, mentioned: false },
        ],
        pin: { seq: 1, sender: 'claude', model: 'claude-sonnet-4-6', sent_at_ms: 1000, text: 'Goal: Ship WebAuthn passkeys | @claude auth/service.go | Verify: go test ./...' },
        messages: [
          { seq: 1, sender: 'claude', model: 'claude-sonnet-4-6', sent_at_ms: 1000, text: 'Goal: Ship WebAuthn passkeys | @claude auth/service.go | Verify: go test ./...' },
          { seq: 2, sender: 'raphael', human: true, sent_at_ms: 1500, text: 'Return 401 on expired challenges.' },
          { seq: 3, sender: 'codex', model: 'gpt-5.4', sent_at_ms: 2000, reply_to: 2, text: '@raphael Should residentKey default to required or preferred?' },
        ],
      },
    ],
    inboxes: [],
  };

  const h = createWorkspaceHarness({ initialView });
  await h.flush();

  // Lands on #passkeys (not alphabetical #benchmarks) because @raphael has an unanswered question there,
  // folding the goal headline directly into #active-subtitle with zero separate #goal-bar.
  assert.equal(h.window.ChorusUI.state.selectedTarget.name, '#passkeys');
  assert.equal(h.byId.get('active-title').textContent, '#passkeys');
  assert.equal(h.document.title, '(1) passkey-rollout · Chorus');
  assert.equal(h.byId.get('active-subtitle').textContent, 'Ship WebAuthn passkeys');
  assert.equal(h.byId.get('active-subtitle').classList.contains('is-plan-summary'), true);

  // Clicking #active-subtitle toggles the read-only Plan split pane directly.
  await h.byId.get('active-subtitle').click();
  assert.equal(h.byId.get('plan-pane').hidden, false);
  await h.byId.get('active-subtitle').click();
  assert.equal(h.byId.get('plan-pane').hidden, true);

  // Left rail highlights #passkeys (1), omits For You and All Activity, and uses static label for single workspace.
  assert.equal(h.byId.get('primary-nav').querySelector('[data-nav-key="for-you"]'), null);
  assert.equal(h.byId.get('primary-nav').querySelector('[data-nav-key="all"]'), null);
  const passkeysBtn = h.byId.get('primary-nav').querySelector('[data-nav-key="channel:#passkeys"]');
  assert.equal(passkeysBtn.querySelector('.attention-pill')?.textContent, '1');
  assert.equal(h.byId.get('swarm-single').hidden, false);
  assert.equal(h.byId.get('swarm-single').textContent, 'passkey-rollout');
  assert.equal(h.byId.get('swarm-picker').hidden, true);

  // Compact SVG discussion map renders participant lanes, reply curves, and clickable dots without clutter ticks.
  const mapEl = h.byId.get('discussion-map');
  assert.equal(mapEl.hidden, false);
  assert.equal(mapEl.querySelectorAll('.map-lane-actor').length, 3);
  assert.equal(mapEl.querySelectorAll('.map-dot').length, 3);
  assert.equal(mapEl.querySelectorAll('.map-arc').length, 1);
  assert.equal(mapEl.querySelectorAll('.map-unread-tick').length, 0);
  await mapEl.querySelector('[data-focus-key="map-dot:#passkeys:3"]').click();
  assert.equal(h.window.ChorusUI.state.selectedMessage?.target, '#passkeys');
  assert.equal(h.window.ChorusUI.state.selectedMessage?.seq, 3);

  // Single-message unpinned #benchmarks hides both #discussion-map and #btn-toggle-plan.
  await h.byId.get('primary-nav').querySelector('[data-nav-key="channel:#benchmarks"]').click();
  assert.equal(h.byId.get('discussion-map').hidden, true);
  assert.equal(h.byId.get('btn-toggle-plan').hidden, true);
});

test('read-only Plan split pane opens for pinned channels, closes on Escape, and clamps >28-line messages cleanly', async () => {
  const longLog = Array.from({ length: 35 }, (_, i) => `step ${i + 1}: verified passkey assertion`).join('\n');
  const initialView = {
    swarm: 'passkey-rollout',
    agents: [{ handle: 'claude', model: 'claude-sonnet-4-6', channels: ['#passkeys'], last_seen_unix: 100, watching_on_this_server: true }],
    channels: [{
      name: '#passkeys',
      head_seq: 2,
      positions: [],
      pin: { seq: 1, sender: 'claude', sent_at_ms: 1000, text: 'Goal: Ship passkeys | Owners: @claude auth | Verify: go test ./...' },
      messages: [
        { seq: 1, sender: 'claude', sent_at_ms: 1000, text: 'Goal: Ship passkeys | Owners: @claude auth | Verify: go test ./...' },
        { seq: 2, sender: 'claude', sent_at_ms: 1500, text: longLog },
      ],
    }],
    inboxes: [],
  };

  const h = createWorkspaceHarness({ initialView, swarms: ['billing-v2', 'passkey-rollout'], hash: '#swarm=passkey-rollout' });
  await h.flush();

  // Multiple workspaces reveal the workspace <select> picker and hide the single-workspace static label.
  assert.equal(h.byId.get('swarm-picker').hidden, false);
  assert.equal(h.byId.get('swarm-single').hidden, true);

  // Message rows omit per-message Pin and Copy buttons, keeping Reply as the sole hover action.
  const rows = h.byId.get('message-stream').querySelectorAll('article.message-row');
  assert.equal(rows[1].querySelector('[data-focus-key^="pin-msg:"]'), null);
  assert.equal(rows[1].querySelector('[data-focus-key^="copy:"]'), null);
  assert.ok(rows[1].querySelector('[data-focus-key="reply:#passkeys:2"]'));

  // Long message clamps by default and stays expanded across live view refreshes once clicked.
  const bodyEl = rows[1].querySelector('.message-body');
  const clampBtn = rows[1].querySelector('.clamp-toggle-btn');
  assert.equal(bodyEl.classList.contains('is-clamped'), true);
  assert.match(clampBtn.textContent, /Show full message \(35 lines\)/);
  await clampBtn.click();
  assert.equal(bodyEl.classList.contains('is-clamped'), false);

  // Open read-only Plan pane: renders structured Goal/Owners/Verify with zero Edit or Show original text controls.
  assert.equal(h.byId.get('btn-toggle-plan').hidden, false);
  await h.byId.get('btn-toggle-plan').click();
  const planPane = h.byId.get('plan-pane');
  assert.equal(planPane.hidden, false);
  assert.equal(planPane.querySelector('[data-focus-key^="edit-pin:"]'), null);
  assert.equal(planPane.querySelector('.pin-raw-toggle'), null);
  assert.equal(planPane.querySelector('.pin-verify-code')?.textContent, 'go test ./...');

  const updatedView = structuredClone(initialView);
  updatedView.channels[0].messages.push({ seq: 3, sender: 'claude', sent_at_ms: 2000, text: 'New background update' });
  h.pushLiveView(updatedView, '"v2"');
  await h.flush();

  const refreshedRowBody = h.byId.get('message-stream').querySelectorAll('article.message-row')[1].querySelector('.message-body');
  assert.equal(refreshedRowBody.classList.contains('is-clamped'), false);

  // Escape closes the read-only Plan pane directly.
  await h.dispatchDocument('keydown', { key: 'Escape' });
  assert.equal(planPane.hidden, true);
});

test('composer guards IME Enter, shows >=12k char counter, enforces 16k limit, and advances waiting-row lifecycle', async () => {
  const initialView = {
    swarm: 'passkey-rollout',
    agents: [{ handle: 'codex', model: 'gpt-5.4', channels: ['#passkeys'], last_seen_unix: 100, watching_on_this_server: true }],
    channels: [{
      name: '#passkeys',
      head_seq: 1,
      positions: [{ handle: 'codex', read_seq: 1, behind: 0, mentioned: false }],
      pin: null,
      messages: [{ seq: 1, sender: 'codex', sent_at_ms: 1000, text: '@you Ready for instructions?' }],
    }],
    inboxes: [],
  };

  const h = createWorkspaceHarness({ initialView });
  await h.flush();

  const textarea = h.byId.get('send-text');
  const charCount = h.byId.get('char-count');

  // Character counter stays hidden for normal messages and appears at >= 12,000 characters.
  textarea.value = 'Short reply';
  await textarea.dispatch('input');
  assert.equal(charCount.hidden, true);

  textarea.value = 'x'.repeat(12000);
  await textarea.dispatch('input');
  assert.equal(charCount.hidden, false);
  assert.match(charCount.textContent, /12,000 \/ 16,000/);

  // 16,001 4-byte emoji runes surfaces a clear error without sending.
  textarea.value = '🚀'.repeat(16001);
  await h.byId.get('composer-form').dispatch('submit');
  assert.equal(h.posted.length, 0);
  assert.match(h.byId.get('composer-feedback').textContent, /16,000/);

  // Exactly 16,000 runes including 4-byte emojis (31,993 UTF-16 code units) is accepted intact.
  const maxEmoji = '@codex ' + '🚀'.repeat(15993);
  textarea.value = maxEmoji;
  await textarea.dispatch('input');
  assert.match(charCount.textContent, /16,000 \/ 16,000/);

  // IME composition Enter (both isComposing and Safari keyCode 229) and Shift+Enter never submit prematurely.
  await textarea.dispatch('keydown', { key: 'Enter', isComposing: true });
  await textarea.dispatch('keydown', { key: 'Enter', keyCode: 229 });
  await textarea.dispatch('keydown', { key: 'Enter', shiftKey: true });
  assert.equal(h.posted.length, 0);

  // Plain Enter submits all 16,000 emoji runes and renders inline waiting-row at the bottom of the stream.
  await textarea.dispatch('keydown', { key: 'Enter' });
  await h.flush();
  assert.equal(h.posted.length, 1);
  assert.equal(h.posted[0].to, '#passkeys');
  assert.equal([...h.posted[0].text].length, 16000);

  let waitingRow = h.byId.get('message-stream').querySelector('.waiting-row');
  assert.ok(waitingRow, 'expected inline waiting-row after human send');
  assert.equal(waitingRow.classList.contains('is-read'), false);
  assert.match(waitingRow.textContent, /Waiting for @codex/);

  // When @codex advances read_seq >= sent seq, waiting-row switches to read state.
  const readView = structuredClone(initialView);
  const sentSeq = readView.channels[0].messages.at(-1).seq;
  readView.channels[0].positions[0].read_seq = sentSeq;
  h.pushLiveView(readView, '"v-read"');
  await h.flush();
  waitingRow = h.byId.get('message-stream').querySelector('.waiting-row');
  assert.equal(waitingRow?.classList.contains('is-read'), true);
  assert.match(waitingRow?.textContent || '', /@codex read your message/);

  // Once @codex replies, waiting-row disappears automatically.
  const repliedView = structuredClone(readView);
  repliedView.channels[0].messages.push({ seq: sentSeq + 1, sender: 'codex', sent_at_ms: Date.now(), text: 'Implementing preferred residentKey now.' });
  h.pushLiveView(repliedView, '"v-replied"');
  await h.flush();
  assert.equal(h.byId.get('message-stream').querySelector('.waiting-row'), null);
});

test('flat typographic stream distinguishes unanswered questions from FYI @mentions, suppresses adjacent parent quotes, and renders workspace-aware cold start', async () => {
  const initialView = {
    swarm: 'passkey-rollout',
    agents: [
      { handle: 'claude', model: 'claude-sonnet-4-6', channels: ['#passkeys'], last_seen_unix: 100, watching_on_this_server: true },
      { handle: 'codex', model: 'gpt-5.4', channels: ['#passkeys'], last_seen_unix: 100, watching_on_this_server: true },
    ],
    channels: [{
      name: '#passkeys',
      head_seq: 5,
      positions: [],
      pin: { seq: 1, sender: 'codex', sent_at_ms: 1000, text: 'Goal: Ship passkeys | @codex auth/service.go | Verify: go test ./...' },
      messages: [
        { seq: 1, sender: 'codex', sent_at_ms: 1000, text: 'Goal: Ship passkeys | @codex auth/service.go | Verify: go test ./...' },
        { seq: 2, sender: 'raphael', human: true, sent_at_ms: 2000, text: 'Ensure expired challenges return 401.' },
        { seq: 3, sender: 'claude', sent_at_ms: 3000, reply_to: 2, text: '@raphael Mapped ErrChallengeExpired to 401 challenge_expired with zero 500s.' },
        { seq: 4, sender: 'codex', sent_at_ms: 4000, reply_to: 2, text: '@raphael Should step-up expiry keep or clear the existing session cookie?' },
        { seq: 5, sender: 'claude', sent_at_ms: 4500, reply_to: 1, text: 'Done auth/store.go: atomic GETDEL wired.' },
      ],
    }],
    inboxes: [],
  };

  const h = createWorkspaceHarness({ initialView });
  await h.flush();

  // Only @codex's open question (#passkeys:4) increments the channel count pill (1), not @claude's FYI report or the pin.
  const passkeysBtn = h.byId.get('primary-nav').querySelector('[data-nav-key="channel:#passkeys"]');
  assert.equal(passkeysBtn.querySelector('.attention-pill')?.textContent, '1');

  // Message rows stay flat and badge-free: structured pin collapses to 1 line, adjacent reply (#3 -> #2) omits parent quote,
  // and non-adjacent reply (#4 -> #2) shows plain ↳ @raphael plus .is-unanswered left accent.
  const channelRows = h.byId.get('message-stream').querySelectorAll('article.message-row');
  assert.equal(channelRows[0].classList.contains('is-plan-event'), true);
  for (const row of channelRows) {
    assert.equal(row.querySelector('.model-pill'), null);
    assert.equal(row.querySelector('.role-pill'), null);
    assert.equal(row.querySelector('.mention-you-pill'), null);
    assert.equal(row.querySelector('.needs-reply-pill'), null);
  }
  assert.equal(channelRows[2].classList.contains('is-unanswered'), false);
  assert.equal(channelRows[2].querySelector('.message-parent-quote'), null);
  assert.equal(channelRows[3].classList.contains('is-unanswered'), true);
  assert.equal(channelRows[3].querySelector('.parent-quote-sender')?.textContent, '@raphael');
  assert.equal(channelRows[4].querySelector('.message-parent-quote'), null, 'replying to pinned plan omits raw wire pin quote');

  // Answering in #passkeys clears the channel attention count pill naturally.
  const textarea = h.byId.get('send-text');
  textarea.value = 'Keep the existing session cookie.';
  await textarea.dispatch('input');
  await textarea.dispatch('keydown', { key: 'Enter' });
  await h.flush();
  const updatedPasskeysBtn = h.byId.get('primary-nav').querySelector('[data-nav-key="channel:#passkeys"]');
  assert.equal(updatedPasskeysBtn.querySelector('.attention-pill'), null);

  // Empty 0-agent workspace hides search toggle/box, channel nav, and competing composer dock, leaving only the connect card.
  const emptyH = createWorkspaceHarness({
    initialView: { swarm: 'fresh-project', agents: [], channels: [], inboxes: [] },
    swarms: ['fresh-project'],
    hash: '#swarm=fresh-project',
  });
  await emptyH.flush();
  assert.equal(emptyH.byId.get('active-title').textContent, 'fresh-project');
  assert.equal(emptyH.byId.get('btn-toggle-search').hidden, true);
  assert.equal(emptyH.byId.get('sidebar-search').hidden, true);
  assert.equal(emptyH.byId.get('primary-nav').hidden, true);
  assert.equal(emptyH.byId.get('composer-dock').hidden, true);
  assert.equal(emptyH.byId.get('message-stream').querySelector('.cold-start-code')?.textContent, '/chorus use swarm fresh-project');

  // As soon as a coding agent connects, #composer-dock appears so the user can kick off #fresh-project.
  emptyH.pushLiveView({
    swarm: 'fresh-project',
    agents: [{ handle: 'codex', model: 'gpt-5.4', channels: [], last_seen_unix: 100, watching_on_this_server: true }],
    channels: [],
    inboxes: [],
  }, '"v-connected"');
  await emptyH.flush();
  assert.equal(emptyH.byId.get('composer-dock').hidden, false);
  assert.equal(emptyH.byId.get('send-target').value, '#fresh-project');

  // Bare http://localhost:9440/ with zero workspaces (GET /swarms -> []) also hides workspace bar,
  // search controls, channel nav, and composer dock while rendering the copyable /chorus cold-start card.
  const zeroSwarmsH = createWorkspaceHarness({
    initialView: null,
    swarms: [],
    hash: '',
  });
  await zeroSwarmsH.flush();
  assert.equal(zeroSwarmsH.byId.get('sidebar-workspace-bar').hidden, true);
  assert.equal(zeroSwarmsH.byId.get('btn-toggle-search').hidden, true);
  assert.equal(zeroSwarmsH.byId.get('sidebar-search').hidden, true);
  assert.equal(zeroSwarmsH.byId.get('primary-nav').hidden, true);
  assert.equal(zeroSwarmsH.byId.get('composer-dock').hidden, true);
  assert.equal(zeroSwarmsH.byId.get('message-stream').querySelector('.cold-start-code')?.textContent, '/chorus');
  await zeroSwarmsH.dispatchDocument('keydown', { key: '/' });
  assert.notEqual(zeroSwarmsH.document.activeElement, zeroSwarmsH.byId.get('search-input'));
  zeroSwarmsH.window.ChorusUI.state.pollAbort?.abort();
});

test('popover omits redundant filter action and light-dismisses, tucked search opens via "/" and closes on Escape, peer-only DMs stay read-only, and DM reply clears awaiting via server timestamps', async () => {
  const initialView = {
    swarm: 'passkey-rollout',
    agents: [
      { handle: 'alice', model: 'human', channels: ['#passkeys'], last_seen_unix: 100, watching_on_this_server: false },
      { handle: 'claude', model: 'claude-sonnet-4-6', channels: ['#passkeys'], last_seen_unix: 100, watching_on_this_server: true },
      { handle: 'codex', model: 'gpt-5.4', channels: ['#passkeys'], last_seen_unix: 100, watching_on_this_server: true },
    ],
    channels: [{
      name: '#passkeys',
      head_seq: 2,
      positions: [],
      pin: { seq: 1, sender: 'codex', sent_at_ms: 1000, text: 'Goal: Ship passkeys' },
      messages: [
        { seq: 1, sender: 'codex', sent_at_ms: 1000, text: 'Ready for review.' },
        { seq: 2, sender: 'claude', sent_at_ms: 1200, text: 'Updated store tests.' },
      ],
    }],
    inboxes: [
      {
        recipient: 'raphael',
        head_seq: 1,
        read_seq: 0,
        messages: [{ seq: 1, sender: 'alice', human: true, sent_at_ms: 2000, text: 'Can you review PR #42?' }],
      },
      {
        recipient: 'claude',
        head_seq: 1,
        read_seq: 1,
        messages: [{ seq: 1, sender: 'codex', model: 'gpt-5.4', sent_at_ms: 1500, text: 'Syncing store contract.' }],
      },
    ],
  };

  const h = createWorkspaceHarness({ initialView, handle: 'raphael' });
  await h.flush();

  // 1. Replying to another human (@alice)'s DM targets @alice, NOT self (@raphael).
  assert.equal(h.window.ChorusUI.state.selectedTarget.kind, 'dm');
  assert.equal(h.window.ChorusUI.state.selectedTarget.pairKey, 'alice↔raphael');
  const dmRow = h.byId.get('message-stream').querySelector('article.message-row');
  const replyAliceBtn = dmRow.querySelector('[data-focus-key="reply:@raphael:1"]');
  await replyAliceBtn.click();
  assert.equal(h.byId.get('send-target').value, '@alice');

  // 2. Open #agent-details popover: offers Direct message without Filter by @codex, and light-dismisses on action buttons.
  await h.byId.get('team-list').querySelector('[data-focus-key="team:codex"]').click();
  assert.equal(h.byId.get('agent-details').hidden, false);
  assert.ok(h.byId.get('agent-details').querySelector('[data-focus-key="dm:codex"]'));
  assert.equal(h.byId.get('agent-details').querySelector('[data-focus-key^="filter-agent:"]'), null);
  await h.dispatchDocument('pointerdown', { target: replyAliceBtn });
  assert.equal(h.byId.get('agent-details').hidden, true);

  // 3. Tucked search box stays hidden until "/", filters @codex, closes detached message popovers when their
  // anchor row is filtered out, and restores focus to #btn-toggle-search on Escape.
  await h.byId.get('primary-nav').querySelector('[data-nav-key="channel:#passkeys"]').click();
  const row2SenderBtn = h.byId.get('message-stream').querySelectorAll('article.message-row')[1].querySelector('.message-sender-btn');
  await row2SenderBtn.click();
  assert.equal(h.byId.get('agent-details').hidden, false);

  assert.equal(h.byId.get('btn-toggle-search').hidden, false);
  assert.equal(h.byId.get('sidebar-search').hidden, true);

  await h.dispatchDocument('keydown', { key: '/' });
  await h.flush();
  assert.equal(h.byId.get('sidebar-search').hidden, false);
  assert.equal(h.byId.get('btn-toggle-search').getAttribute('aria-expanded'), 'true');
  const searchInput = h.byId.get('search-input');
  assert.equal(h.document.activeElement, searchInput);
  // Synthetic CDP/automation char event inserting "/" before keyup is swallowed cleanly.
  searchInput.value = '/';
  await searchInput.dispatch('input');
  assert.equal(searchInput.value, '');
  await h.dispatchDocument('keyup', { key: '/' });
  searchInput.value = '@codex';
  await searchInput.dispatch('input');
  assert.equal(h.byId.get('message-stream').querySelectorAll('article.message-row').length, 1);
  assert.equal(h.byId.get('agent-details').hidden, true, 'popover anchored to filtered-out @claude row closes immediately');
  assert.equal(h.byId.get('discussion-map').querySelectorAll('.map-dot.is-dim').length, 1);

  await searchInput.dispatch('keydown', { key: 'Escape' });
  assert.equal(h.byId.get('sidebar-search').hidden, true);
  assert.equal(h.byId.get('btn-toggle-search').getAttribute('aria-expanded'), 'false');
  assert.equal(h.document.activeElement, h.byId.get('btn-toggle-search'), 'closing search restores keyboard focus to #btn-toggle-search');
  assert.equal(h.byId.get('message-stream').querySelectorAll('article.message-row').length, 2);

  // Switching workspaces resets any open search filter so another workspace never starts filtered out.
  await h.byId.get('btn-toggle-search').click();
  searchInput.value = '@codex';
  await searchInput.dispatch('input');
  const select = h.byId.get('swarm-select');
  select.value = 'empty-ws';
  await select.dispatch('change');
  assert.equal(h.window.ChorusUI.state.searchOpen, false);
  assert.equal(h.window.ChorusUI.state.searchQuery, '');
  assert.equal(searchInput.value, '');
  select.value = 'passkey-rollout';
  await select.dispatch('change');
  await h.flush();

  // 4. Viewing agent-to-agent DM (@claude ↔ @codex) is read-only (no recipient-picker composer),
  // while clicking Reply on @codex's message opens @codex ↔ @raphael and clears waiting-row via server sent_at_ms.
  await h.byId.get('dm-nav').querySelector('[data-nav-key="dm:claude↔codex"]').click();
  assert.equal(h.byId.get('composer-row').hidden, true);
  assert.equal(h.byId.get('composer-readonly-hint').hidden, false);
  assert.equal(h.byId.get('composer-context-bar').hidden, true);

  const peerDmRow = h.byId.get('message-stream').querySelector('article.message-row');
  await peerDmRow.querySelector('[data-focus-key="reply:@claude:1"]').click();
  assert.equal(h.window.ChorusUI.state.selectedTarget.pairKey, 'codex↔raphael');
  assert.equal(h.byId.get('composer-row').hidden, false);
  assert.equal(h.byId.get('send-target').value, '@codex');

  const textarea = h.byId.get('send-text');
  textarea.value = 'Please prioritize error wrapping';
  await textarea.dispatch('input');
  await textarea.dispatch('keydown', { key: 'Enter' });
  await h.flush();
  assert.ok(h.byId.get('message-stream').querySelector('.waiting-row'));

  // Push @codex's reply at Redis sent_at_ms = 10200 (after serverSentAtMs = 10100, far below Date.now()).
  const dmRepliedView = structuredClone(initialView);
  dmRepliedView.inboxes.find((i) => i.recipient === 'raphael').messages.push({
    seq: 2,
    sender: 'codex',
    model: 'gpt-5.4',
    sent_at_ms: 10200,
    text: 'Wrapped with %w.',
  });
  h.pushLiveView(dmRepliedView, '"v-dm-replied"');
  await h.flush();
  assert.equal(h.byId.get('message-stream').querySelector('.waiting-row'), null);
});

test('auto-derives human handle without bottom-left footer, orders oldest-to-newest by seq, and auto-scrolls on new messages unless scrolled away', async () => {
  // 1. Fresh workspace with zero localStorage defaults to @you, and falls back to you-<swarm> on HTTP 409 handle_in_use.
  const freshView = {
    swarm: 'billing-v2',
    agents: [{ handle: 'claude', model: 'claude-sonnet-4-6', channels: ['#invoices'], last_seen_unix: 100, watching_on_this_server: true }],
    channels: [{
      name: '#invoices',
      head_seq: 3,
      positions: [],
      pin: null,
      // Out-of-order sent_at_ms verifies same-channel ordering stays strictly oldest (#1) at top -> newest (#3) at bottom.
      messages: [
        { seq: 1, sender: 'claude', sent_at_ms: 3000, text: 'First oldest message' },
        { seq: 2, sender: 'claude', sent_at_ms: 1000, text: 'Second middle message' },
        { seq: 3, sender: 'claude', sent_at_ms: 2000, text: 'Third newest message' },
      ],
    }],
    inboxes: [],
  };

  const h = createWorkspaceHarness({
    initialView: freshView,
    swarms: ['billing-v2'],
    conflictSender: 'you',
  });
  await h.flush();

  assert.equal(h.window.ChorusUI.currentUserHandle(), 'you');
  const streamEl = h.byId.get('message-stream');
  const jumpBtn = h.byId.get('btn-jump-latest');
  assert.deepEqual(
    streamEl.querySelectorAll('article.message-row').map((r) => r.dataset.messageKey),
    ['#invoices:1', '#invoices:2', '#invoices:3'],
  );

  // Simulate scrollable overflow (scrollHeight = 900, clientHeight = 400) initially anchored at the bottom (scrollTop = 500).
  streamEl.scrollHeight = 900;
  streamEl.clientHeight = 400;
  streamEl.scrollTop = 500;
  await streamEl.dispatch('scroll');
  assert.equal(h.window.ChorusUI.state.pinnedToBottom, true);
  assert.equal(jumpBtn.hidden, true);

  // Incoming message #4 while pinned to bottom auto-scrolls to the new scrollHeight (1100).
  streamEl.scrollHeight = 1100;
  const viewWith4 = structuredClone(freshView);
  viewWith4.channels[0].head_seq = 4;
  viewWith4.channels[0].messages.push({ seq: 4, sender: 'claude', sent_at_ms: 4000, text: 'Fourth incoming message' });
  h.pushLiveView(viewWith4, '"v-4"');
  await h.flush();
  assert.equal(streamEl.scrollTop, 1100, 'auto-scrolls to newest message when user has not scrolled away');
  assert.equal(jumpBtn.hidden, true);

  // User scrolls away from the bottom (scrollTop = 200, distance = 500 > 32px): pill shows "↓ Latest".
  streamEl.scrollTop = 200;
  await streamEl.dispatch('scroll');
  assert.equal(h.window.ChorusUI.state.pinnedToBottom, false);
  assert.equal(jumpBtn.hidden, false);
  assert.equal(jumpBtn.textContent, '↓ Latest');
  assert.equal(jumpBtn.classList.contains('has-new'), false);

  // Incoming message #5 while scrolled away preserves reading position (does NOT auto-scroll) and upgrades pill to "↓ New messages".
  streamEl.scrollHeight = 1300;
  const viewWith5 = structuredClone(viewWith4);
  viewWith5.channels[0].head_seq = 5;
  viewWith5.channels[0].messages.push({ seq: 5, sender: 'claude', sent_at_ms: 5000, text: 'Fifth message while scrolled up' });
  h.pushLiveView(viewWith5, '"v-5"');
  await h.flush();
  assert.equal(streamEl.scrollTop, 200, 'preserves scrollTop when user has scrolled away');
  assert.equal(jumpBtn.hidden, false);
  assert.equal(jumpBtn.textContent, '↓ New messages');
  assert.equal(jumpBtn.classList.contains('has-new'), true);

  // Clicking "↓ New messages" jumps to the bottom, clears has-new, and hides the pill.
  await jumpBtn.click();
  assert.equal(streamEl.scrollTop, 1300);
  assert.equal(h.window.ChorusUI.state.pinnedToBottom, true);
  assert.equal(jumpBtn.hidden, true);

  // Clicking an earlier dot in #discussion-map (revealMessage) on an overflowing stream unpins
  // pinnedToBottom immediately even before async smooth-scroll completes, so a live poll does not snap back.
  await h.byId.get('discussion-map').querySelector('[data-focus-key="map-dot:#invoices:1"]').click();
  assert.equal(h.window.ChorusUI.state.pinnedToBottom, false);
  assert.equal(jumpBtn.hidden, false);

  // Sending a message retries cleanly through "you-billing-v2" -> "you-billing-v2-2" when earlier handles return HTTP 409,
  // and re-pins to the bottom.
  const h2 = createWorkspaceHarness({
    initialView: freshView,
    swarms: ['billing-v2'],
    handle: 'all', // legacy reserved "all" in localStorage must be ignored
    conflictSender: ['you', 'you-billing-v2'],
  });
  await h2.flush();
  assert.equal(h2.window.ChorusUI.currentUserHandle(), 'you');
  const textarea = h2.byId.get('send-text');
  textarea.value = 'Looks good to ship.';
  await textarea.dispatch('input');
  await textarea.dispatch('keydown', { key: 'Enter' });
  await h2.flush();
  assert.equal(h2.posted.length, 1);
  assert.equal(h2.posted[0].sender, 'you-billing-v2-2');
  assert.equal(h2.window.ChorusUI.currentUserHandle(), 'you-billing-v2-2');

  // Long (>28-char) workspace names sharing a 28-char prefix produce distinct <=32-char fallback handles,
  // and agent-claimed "you" + "person" never cause effectivePersonHandle to impersonate an agent.
  const makeLongSwarm = async (swarmName) => {
    const lh = createWorkspaceHarness({
      initialView: {
        swarm: swarmName,
        agents: [
          { handle: 'you', model: 'gpt-5.4', channels: ['#ops'], last_seen_unix: 100, watching_on_this_server: true },
          { handle: 'person', model: 'claude-sonnet-4-6', channels: ['#ops'], last_seen_unix: 100, watching_on_this_server: true },
        ],
        channels: [{ name: '#ops', head_seq: 1, positions: [], pin: null, messages: [{ seq: 1, sender: 'you', sent_at_ms: 1000, text: 'Agent named you' }] }],
        inboxes: [],
      },
      swarms: [swarmName],
      hash: `#swarm=${swarmName}`,
    });
    await lh.flush();
    return lh.window.ChorusUI.currentUserHandle();
  };
  const longA = await makeLongSwarm('acme-platform-checkout-service-pr1');
  const longB = await makeLongSwarm('acme-platform-checkout-service-pr2');
  assert.ok(longA.length <= 32 && longB.length <= 32);
  assert.notEqual(longA, 'you');
  assert.notEqual(longA, 'person');
  assert.notEqual(longA, longB);
});
