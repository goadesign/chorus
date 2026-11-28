// Exercise the Chorus Studio workspace controller (app.js + stream.js):
// attention-first channel landing, For You inbox triage and tab badges,
// read-only Plan split pane, inline waiting-row lifecycle, long-message
// clamping, and IME-safe Enter / 16,000-char limits.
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
function createWorkspaceHarness({ initialView, swarms = ['passkey-rollout'], handle = 'raphael', hash = '' } = {}) {
  let currentView = initialView;
  let currentEtag = '"v1"';
  const posted = [];
  const storage = new Map([['chorus_handle', handle]]);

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
      if (k === 'type') this.type = String(v);
      if (k === 'value') this.value = String(v);
      if (k === 'hidden') this.hidden = true;
    }
    removeAttribute(k) {
      delete this.attributes[k];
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
  makeId('button', 'btn-close-sidebar');
  makeId('search', 'sidebar-search');
  makeId('input', 'search-input');
  makeId('nav', 'primary-nav');
  makeId('span', 'team-count');
  makeId('ul', 'team-list');
  makeId('div', 'dm-section', { hidden: true });
  makeId('nav', 'dm-nav');
  makeId('button', 'btn-identity');
  makeId('span', 'identity-avatar');
  makeId('strong', 'identity-handle');
  makeId('button', 'theme-toggle');
  makeId('div', 'identity-popover', { hidden: true });
  makeId('input', 'send-handle', { value: handle });
  makeId('button', 'btn-identity-done');
  makeId('div', 'stage-column');
  makeId('button', 'btn-open-sidebar');
  makeId('span', 'mobile-attention-dot', { hidden: true });
  makeId('h1', 'active-title');
  makeId('span', 'active-subtitle');
  makeId('button', 'btn-toggle-plan', { hidden: true });
  makeId('div', 'goal-bar', { hidden: true });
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

test('attention-first landing picks #passkeys with human blocker over alphabetical #benchmarks and populates For You', async () => {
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
        head_seq: 2,
        positions: [
          { handle: 'claude', read_seq: 2, behind: 0, mentioned: false },
          { handle: 'codex', read_seq: 2, behind: 0, mentioned: false },
        ],
        pin: { seq: 1, sender: 'claude', model: 'claude-sonnet-4-6', sent_at_ms: 1000, text: 'Goal: Ship WebAuthn passkeys | Owners: @claude auth | Verify: go test ./...' },
        messages: [
          { seq: 1, sender: 'claude', model: 'claude-sonnet-4-6', sent_at_ms: 1000, text: 'Goal: Ship WebAuthn passkeys | Owners: @claude auth | Verify: go test ./...' },
          { seq: 2, sender: 'codex', model: 'gpt-5.4', sent_at_ms: 2000, text: '@raphael Should residentKey default to required or preferred?' },
        ],
      },
    ],
    inboxes: [],
  };

  const h = createWorkspaceHarness({ initialView });
  await h.flush();

  // Lands on #passkeys (not alphabetical #benchmarks) because @raphael has an unanswered mention there.
  assert.equal(h.window.ChorusUI.state.selectedTarget.name, '#passkeys');
  assert.equal(h.byId.get('active-title').textContent, '#passkeys');
  assert.equal(h.document.title, '(1) passkey-rollout · Chorus');
  assert.equal(h.byId.get('goal-bar').hidden, false);
  assert.equal(h.byId.get('goal-bar').querySelector('.goal-bar-text')?.textContent, 'Ship WebAuthn passkeys');

  // Left rail highlights For You (1) and #passkeys (@1), omits All Activity, and uses static label for single workspace.
  const forYouBtn = h.byId.get('primary-nav').querySelector('[data-nav-key="for-you"]');
  assert.equal(forYouBtn.querySelector('.attention-pill')?.textContent, '1');
  const passkeysBtn = h.byId.get('primary-nav').querySelector('[data-nav-key="channel:#passkeys"]');
  assert.equal(passkeysBtn.querySelector('.attention-pill')?.textContent, '@1');
  assert.equal(h.byId.get('primary-nav').querySelector('[data-nav-key="all"]'), null);
  assert.equal(h.byId.get('swarm-single').hidden, false);
  assert.equal(h.byId.get('swarm-single').textContent, 'passkey-rollout');
  assert.equal(h.byId.get('swarm-picker').hidden, true);

  // Switching to For You shows only the message addressed to @raphael with a channel jump tag.
  await forYouBtn.click();
  const forYouRows = h.byId.get('message-stream').querySelectorAll('article.message-row');
  assert.equal(forYouRows.length, 1);
  assert.equal(forYouRows[0].dataset.messageKey, '#passkeys:2');
  assert.equal(forYouRows[0].querySelector('.needs-reply-pill')?.textContent, 'Needs reply');

  // Unpinned #benchmarks hides the Plan button altogether (never offering human "Add plan").
  await h.byId.get('primary-nav').querySelector('[data-nav-key="channel:#benchmarks"]').click();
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
      messages: [{ seq: 1, sender: 'codex', sent_at_ms: 1000, text: '@raphael Ready for instructions?' }],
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

test('triage distinguishes Needs reply questions from FYI @mentions, supports 1-click Dismiss, guards For You composer, and renders workspace-aware cold start', async () => {
  const initialView = {
    swarm: 'passkey-rollout',
    agents: [
      { handle: 'claude', model: 'claude-sonnet-4-6', channels: ['#passkeys'], last_seen_unix: 100, watching_on_this_server: true },
      { handle: 'codex', model: 'gpt-5.4', channels: ['#passkeys'], last_seen_unix: 100, watching_on_this_server: true },
    ],
    channels: [{
      name: '#passkeys',
      head_seq: 4,
      positions: [],
      pin: { seq: 1, sender: 'codex', sent_at_ms: 1000, text: 'Goal: Ship passkeys | Owners: @codex (blocked on @raphael) | Verify: go test ./...' },
      messages: [
        { seq: 1, sender: 'codex', sent_at_ms: 1000, text: 'Goal: Ship passkeys | Owners: @codex (blocked on @raphael) | Verify: go test ./...' },
        { seq: 2, sender: 'raphael', human: true, sent_at_ms: 2000, text: 'Ensure expired challenges return 401.' },
        { seq: 3, sender: 'claude', sent_at_ms: 3000, reply_to: 2, text: '@raphael Mapped ErrChallengeExpired to 401 challenge_expired with zero 500s.' },
        { seq: 4, sender: 'codex', sent_at_ms: 4000, reply_to: 2, text: '@raphael Should step-up expiry keep or clear the existing session cookie?' },
      ],
    }],
    inboxes: [],
  };

  const h = createWorkspaceHarness({ initialView });
  await h.flush();

  // Only @codex's actual question (#passkeys:4) counts as Needs reply (1), not @claude's FYI report or the pin.
  const forYouBtn = h.byId.get('primary-nav').querySelector('[data-nav-key="for-you"]');
  assert.equal(forYouBtn.querySelector('.attention-pill')?.textContent, '1');

  // Structured pinned manifest collapses into a 1-line .is-plan-event row in #passkeys.
  const channelRows = h.byId.get('message-stream').querySelectorAll('article.message-row');
  assert.equal(channelRows[0].classList.contains('is-plan-event'), true);
  assert.equal(channelRows[2].querySelector('.mention-you-pill')?.textContent, 'Mentioned you');
  assert.equal(channelRows[2].querySelector('.needs-reply-pill'), null);
  assert.equal(channelRows[3].querySelector('.needs-reply-pill')?.textContent, 'Needs reply');

  // For You excludes pinned manifests and own sent posts, guards the composer until Reply is clicked, and supports 1-click Dismiss.
  await forYouBtn.click();
  assert.equal(h.byId.get('composer-row').hidden, true);
  assert.equal(h.byId.get('composer-readonly-hint').hidden, false);

  const forYouRows = h.byId.get('message-stream').querySelectorAll('article.message-row');
  assert.deepEqual(forYouRows.map((r) => r.dataset.messageKey), ['#passkeys:4', '#passkeys:3']);

  // Clicking Reply to @codex unlocks the composer targeted at #passkeys.
  await forYouRows[0].querySelector('[data-focus-key="quick-reply:#passkeys:4"]').click();
  assert.equal(h.byId.get('composer-row').hidden, false);
  assert.equal(h.byId.get('send-target').value, '#passkeys');

  // Clicking Dismiss clears the Needs reply badge without requiring a chat post.
  await forYouRows[0].querySelector('[data-focus-key="dismiss:#passkeys:4"]').click();
  const updatedForYouBtn = h.byId.get('primary-nav').querySelector('[data-nav-key="for-you"]');
  assert.equal(updatedForYouBtn.querySelector('.attention-pill'), null);

  // Empty 0-agent workspace hides search box, For You nav, and competing composer dock, leaving only the connect card.
  const emptyH = createWorkspaceHarness({
    initialView: { swarm: 'fresh-project', agents: [], channels: [], inboxes: [] },
    swarms: ['fresh-project'],
    hash: '#swarm=fresh-project',
  });
  await emptyH.flush();
  assert.equal(emptyH.byId.get('active-title').textContent, 'fresh-project');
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
  // search box, For You, and composer dock while rendering the copyable /chorus cold-start card.
  const zeroSwarmsH = createWorkspaceHarness({
    initialView: null,
    swarms: [],
    hash: '',
  });
  await zeroSwarmsH.flush();
  assert.equal(zeroSwarmsH.byId.get('sidebar-workspace-bar').hidden, true);
  assert.equal(zeroSwarmsH.byId.get('sidebar-search').hidden, true);
  assert.equal(zeroSwarmsH.byId.get('primary-nav').hidden, true);
  assert.equal(zeroSwarmsH.byId.get('composer-dock').hidden, true);
  assert.equal(zeroSwarmsH.byId.get('message-stream').querySelector('.cold-start-code')?.textContent, '/chorus');
  await zeroSwarmsH.dispatchDocument('keydown', { key: '/' });
  assert.notEqual(zeroSwarmsH.document.activeElement, zeroSwarmsH.byId.get('search-input'));
  zeroSwarmsH.window.ChorusUI.state.pollAbort?.abort();
});

test('popover omits redundant filter action and light-dismisses, peer-only DMs stay read-only, @handle search works, and DM reply clears awaiting via server timestamps', async () => {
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

  const h = createWorkspaceHarness({ initialView });
  await h.flush();

  // 1. Replying to another human (@alice)'s DM targets @alice, NOT self (@raphael).
  assert.equal(h.window.ChorusUI.state.selectedTarget.kind, 'dm');
  assert.equal(h.window.ChorusUI.state.selectedTarget.pairKey, 'alice↔raphael');
  const dmRow = h.byId.get('message-stream').querySelector('article.message-row');
  await dmRow.querySelector('[data-focus-key="quick-reply:@raphael:1"]').click();
  assert.equal(h.byId.get('send-target').value, '@alice');

  // 2. Open #agent-details popover: offers Direct message without Filter by @codex, and light-dismisses on action buttons.
  await h.byId.get('team-list').querySelector('[data-focus-key="team:codex"]').click();
  assert.equal(h.byId.get('agent-details').hidden, false);
  assert.ok(h.byId.get('agent-details').querySelector('[data-focus-key="dm:codex"]'));
  assert.equal(h.byId.get('agent-details').querySelector('[data-focus-key^="filter-agent:"]'), null);
  const dismissBtn = dmRow.querySelector('[data-focus-key="dismiss:@raphael:1"]');
  await h.dispatchDocument('pointerdown', { target: dismissBtn });
  assert.equal(h.byId.get('agent-details').hidden, true);

  // 3. Sidebar search box matches @codex by handle directly without needing a separate filter pill bar.
  await h.byId.get('primary-nav').querySelector('[data-nav-key="channel:#passkeys"]').click();
  const searchInput = h.byId.get('search-input');
  searchInput.value = '@codex';
  await searchInput.dispatch('input');
  assert.equal(h.byId.get('message-stream').querySelectorAll('article.message-row').length, 1);
  searchInput.value = '';
  await searchInput.dispatch('input');
  assert.equal(h.byId.get('message-stream').querySelectorAll('article.message-row').length, 2);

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
