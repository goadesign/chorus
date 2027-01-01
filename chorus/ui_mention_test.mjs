// Exercise the message box's mention suggestions: participant ranking and
// channel/DM wake notes, keyboard/pointer selection, ARIA handoff and polite
// status announcements, mid-word/rollover/clear safety, and live swarm updates.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import vm from 'node:vm';

const source = await readFile(new URL('./ui/mention.js', import.meta.url), 'utf8');
const markedSource = await readFile(new URL('./ui/marked.umd.js', import.meta.url), 'utf8');
const streamSource = await readFile(new URL('./ui/stream.js', import.meta.url), 'utf8');
const streamContext = { window: {}, document: { createElement: () => ({}) }, Intl };
streamContext.globalThis = streamContext;
vm.runInNewContext(markedSource, streamContext);
vm.runInNewContext(streamSource, streamContext);
const { compareHandles } = streamContext.window.ChorusStream;

// nodeText concatenates visible text content across simulated DOM children.
function nodeText(node) {
  if (node === null || node === undefined || node === false) return '';
  if (typeof node === 'string') return node;
  return (node.children || []).map(nodeText).join('');
}

// harness builds the minimal composer DOM and ChorusUI contract used by
// mention.js, supporting multiple listeners per event and capture vs bubble.
function harness({ agents, view = { agents }, me = 'richard', target = '#build', withMirror = false } = {}) {
  const listeners = (node) => {
    node.listeners = new Map();
    node.addEventListener = (event, callback, capture = false) => {
      const list = node.listeners.get(event) || [];
      list.push({ callback, capture: Boolean(capture) });
      node.listeners.set(event, list);
    };
    node.emit = (event, payload = {}, phase = 'all') => {
      for (const entry of node.listeners.get(event) || []) {
        if (phase === 'capture' && !entry.capture) continue;
        if (phase === 'bubble' && entry.capture) continue;
        entry.callback(payload);
      }
    };
    return node;
  };

  let draws = 0;
  let scrolls = 0;
  let announcements = 0;
  const box = listeners({
    value: '',
    selectionStart: 0,
    selectionEnd: 0,
    attributes: {},
    setAttribute(key, value) { this.attributes[key] = String(value); },
    removeAttribute(key) { delete this.attributes[key]; },
    setRangeText(text, start, end) {
      if (start > end || start < 0 || end > this.value.length) {
        throw new RangeError(`invalid setRangeText [${start}, ${end}] for length ${this.value.length}`);
      }
      this.value = this.value.slice(0, start) + text + this.value.slice(end);
      this.selectionStart = this.selectionEnd = start + text.length;
    },
  });
  const list = listeners({
    hidden: true,
    children: [],
    replaceChildren(...rows) {
      draws += 1;
      this.children = rows;
    },
  });
  let statusText = '';
  const status = {
    get textContent() { return statusText; },
    set textContent(v) {
      announcements += 1;
      statusText = String(v);
    },
  };
  const card = listeners({});
  // mirror stands in for the layer behind the message box that paints its
  // text; paints counts how often its content is replaced.
  let paints = 0;
  const fieldClasses = new Set();
  const mirror = withMirror ? {
    scrollTop: 0,
    children: [],
    parentElement: { classList: { add: (name) => fieldClasses.add(name) } },
    replaceChildren(...nodes) {
      paints += 1;
      this.children = nodes;
    },
  } : undefined;
  const elements = {
    'send-text': box,
    'mention-suggestions': list,
    'mention-status': status,
    'send-target': { value: target },
    'send-text-mirror': mirror,
  };
  const doc = {
    activeElement: box,
    getElementById: (id) => elements[id],
    querySelector: (sel) => (sel === '.composer-card' ? card : null),
    createElement: (tag) => ({ tag, className: '', textContent: '' }),
    createTextNode: (text) => ({ text }),
  };
  const state = { view };
  // ChorusStream.mentionSpans stands in for stream.js, which draws the
  // mentions of known participants (ui_markdown_test.mjs owns that rule).
  const known = new Set((agents || view?.agents || []).map((a) => a.handle.toLowerCase()));
  const ChorusStream = {
    compareHandles,
    mentionSpans: (text) => [...text.matchAll(/@([a-zA-Z0-9][a-zA-Z0-9_-]*)/g)].map((m) => ({
      start: m.index, end: m.index + m[0].length, handle: m[1], drawn: known.has(m[1].toLowerCase()),
    })),
  };
  const context = {
    document: doc,
    window: {
      ChorusStream,
      ChorusUI: {
        state,
        currentUserHandle: () => me,
        el: (tag, { textContent, ...attrs } = {}, ...children) => {
          const filtered = children.filter((c) => c !== null && c !== undefined && c !== false);
          if (textContent) filtered.unshift(String(textContent));
          const item = {
            tag,
            ...attrs,
            attributes: { ...attrs },
            children: filtered,
            setAttribute(key, value) {
              this[key] = String(value);
              this.attributes[key] = String(value);
            },
            get textContent() { return nodeText(this); },
            scrollIntoView() { scrolls += 1; },
            closest(sel) { return sel === '.mention-suggestion' && attrs.className === 'mention-suggestion' ? item : null; },
          };
          return item;
        },
        handleBadge: (handle) => ({ children: [`@${handle}`] }),
      },
    },
  };
  vm.runInNewContext(source, context);

  return {
    box,
    list,
    status,
    doc,
    elements,
    state,
    mention: context.window.ChorusMention,
    mirror,
    fieldClasses,
    get paints() { return paints; },
    // painted returns the mirror's text, marking each drawn mention [@x].
    get painted() {
      return mirror.children.map((n) => (n.className === 'mention-token' ? `[${n.textContent}]` : n.text)).join('');
    },
    get draws() { return draws; },
    get scrolls() { return scrolls; },
    get announcements() { return announcements; },
    get listed() { return list.hidden ? null : list.children.map((row) => row.dataset.handle); },
    get rows() {
      return list.hidden ? null : list.children.map((row) => ({
        handle: row.dataset.handle,
        selected: row.attributes['aria-selected'],
        text: row.textContent,
        note: row.children.find((c) => c?.className === 'mention-suggestion-note')?.textContent || '',
        childCount: row.children.length,
      }));
    },
    type(text, caret = text.length) {
      doc.activeElement = box;
      box.value = text;
      box.selectionStart = box.selectionEnd = caret;
      box.emit('input');
      box.emit('keyup', { key: text.at(-1) || 'Backspace' });
    },
    moveCaret(start, end = start) {
      doc.activeElement = box;
      box.selectionStart = start;
      box.selectionEnd = end;
      box.emit(start === end ? 'keyup' : 'select', { key: 'ArrowLeft' });
    },
    key(name, extra = {}) {
      let taken = false;
      let prevented = false;
      const ev = {
        key: name,
        target: box,
        isComposing: false,
        shiftKey: false,
        ctrlKey: false,
        metaKey: false,
        altKey: false,
        ...extra,
        preventDefault() { prevented = true; },
        stopPropagation() { taken = true; },
      };
      card.emit('keydown', ev, 'capture');
      if (!taken) box.emit('keydown', ev, 'bubble');
      box.emit('keyup', { key: name });
      return { taken, prevented };
    },
    blur() {
      doc.activeElement = null;
      box.emit('blur');
    },
  };
}

const agents = [
  { handle: 'codex-c', model: 'arn:aws:bedrock:us-east-1:123456789012:inference-profile/gpt', channels: ['#docs'] },
  { handle: 'claude-lead', model: 'Claude', channels: ['#build'] },
  { handle: 'richard', model: 'human', channels: ['#build'] },
  { handle: 'alice', model: 'Claude', channels: ['#build'] },
];

test('ranks channel members and exact-case DM recipients first, puts wake/visibility warnings ahead of model, prioritizes @all over substring matches, strips leading @ on currentUserHandle, reserves @all, and rejects @-/@_', () => {
  const unloaded = harness({ view: null });
  unloaded.type('ask @');
  assert.equal(unloaded.listed, null);

  const channel = harness({
    agents: [
      ...agents,
      { handle: 'marshall', model: '', channels: ['#build'] },
      { handle: 'all', model: 'GPT', channels: ['#build'] },
    ],
    me: '@richard',
  });
  channel.type('ask @');
  assert.deepEqual(channel.rows, [
    { handle: 'alice', selected: 'true', text: '@alice Claude', note: 'Claude', childCount: 3 },
    { handle: 'claude-lead', selected: 'false', text: '@claude-lead Claude', note: 'Claude', childCount: 3 },
    { handle: 'marshall', selected: 'false', text: '@marshall', note: '', childCount: 1 },
    {
      handle: 'codex-c',
      selected: 'false',
      text: '@codex-c not in #build · arn:aws:bedrock:us-east-1:123456789012:inference-profile/gpt',
      note: 'not in #build · arn:aws:bedrock:us-east-1:123456789012:inference-profile/gpt',
      childCount: 3,
    },
    { handle: 'all', selected: 'false', text: '@all everyone in the channel', note: 'everyone in the channel', childCount: 3 },
  ]);

  channel.type('ask @c');
  assert.deepEqual(channel.listed, ['claude-lead', 'codex-c', 'alice']);
  channel.type('ask @AL');
  assert.deepEqual(channel.listed, ['alice', 'all', 'marshall']);
  channel.type('ask @all');
  assert.deepEqual(channel.listed, ['all', 'marshall']);
  channel.type('mail me@c');
  assert.equal(channel.listed, null);
  channel.type('flag @-');
  assert.equal(channel.listed, null);
  channel.type('var @_init');
  assert.equal(channel.listed, null);

  // Exact-case DM recipient (@codex-c) ranks ahead of @claude-lead; wrong-case @Codex-c warns on all handles.
  const direct = harness({ agents, target: '@codex-c' });
  direct.type('@c');
  assert.deepEqual(direct.rows.map((r) => ({ handle: r.handle, note: r.note })), [
    { handle: 'codex-c', note: 'arn:aws:bedrock:us-east-1:123456789012:inference-profile/gpt' },
    { handle: 'claude-lead', note: 'only @codex-c sees this · Claude' },
    { handle: 'alice', note: 'only @codex-c sees this · Claude' },
  ]);

  const wrongCaseDirect = harness({ agents, target: '@Codex-c' });
  wrongCaseDirect.type('@codex');
  assert.deepEqual(wrongCaseDirect.rows.map((r) => ({ handle: r.handle, note: r.note })), [
    { handle: 'codex-c', note: 'only @Codex-c sees this · arn:aws:bedrock:us-east-1:123456789012:inference-profile/gpt' },
  ]);
  // Only the person's exact handle is left out: Sam is someone else to sam.
  const lookalike = harness({
    agents: [
      { handle: 'Sam', model: 'human', channels: ['#build'] },
      { handle: 'sam', model: 'human', channels: ['#build'] },
      { handle: 'Samantha', model: 'Claude', channels: ['#build'] },
    ],
    me: 'sam',
  });
  lookalike.type('ask @Sa');
  assert.deepEqual(lookalike.listed, ['Sam', 'Samantha']);
});

test('Arrow keys update highlight and polite status without rebuilding DOM or overriding textbox role, Tab/Enter pick, and close clears combobox ARIA', () => {
  const h = harness({ agents });
  h.type('@c');
  assert.equal(h.draws, 1);
  assert.equal(h.box.attributes.role, undefined);
  assert.equal(h.box.attributes['aria-multiline'], undefined);
  assert.equal(h.box.attributes['aria-activedescendant'], undefined);
  assert.equal(h.box.attributes['aria-autocomplete'], 'list');
  assert.equal(h.box.attributes['aria-controls'], 'mention-suggestions');
  assert.equal(h.box.attributes['aria-expanded'], 'true');
  assert.equal(h.status.textContent, '@claude-lead Claude (1 of 3)');

  for (const mod of [{ metaKey: true }, { ctrlKey: true }, { altKey: true }, { shiftKey: true }, { isComposing: true }]) {
    assert.equal(h.key('ArrowDown', mod).taken, false);
  }
  assert.equal(h.status.textContent, '@claude-lead Claude (1 of 3)');

  assert.equal(h.key('ArrowDown').taken, true);
  assert.equal(h.draws, 1);
  assert.equal(h.rows[0].selected, 'false');
  assert.equal(h.rows[1].selected, 'true');
  assert.match(h.status.textContent, /^@codex-c not in #build .* \(2 of 3\)$/);

  assert.equal(h.key('Tab').taken, true);
  assert.equal(h.box.value, '@codex-c ');
  assert.equal(h.listed, null);
  assert.equal(h.status.textContent, '');
  assert.equal(h.box.attributes['aria-autocomplete'], undefined);
  assert.equal(h.box.attributes['aria-controls'], undefined);
  assert.equal(h.box.attributes['aria-expanded'], undefined);
  assert.equal(h.key('Enter').taken, false);
});

test('mid-handle carets, key rollover before keyup, and programmatic composer clears never corrupt text or throw', () => {
  const h = harness({ agents });
  h.type('ask @codex-c about this', 7);
  assert.equal(h.listed, null);

  h.type('ask @c about this', 6);
  assert.deepEqual(h.listed, ['claude-lead', 'codex-c', 'alice']);
  assert.equal(h.key('Enter').taken, true);
  assert.equal(h.box.value, 'ask @claude-lead about this');
  assert.equal(h.box.selectionStart, 'ask @claude-lead '.length);
  assert.equal(h.listed, null);

  h.type('hi @c');
  assert.equal(h.listed.length, 3);
  h.box.selectionStart = h.box.selectionEnd = 0;
  assert.equal(h.key('Enter').taken, false);
  assert.equal(h.listed, null);
  assert.equal(h.box.value, 'hi @c');

  h.type('hi @c');
  h.box.value = '';
  h.box.selectionStart = h.box.selectionEnd = 0;
  h.mention.refresh();
  assert.equal(h.listed, null);
  assert.equal(h.key('Enter').taken, false);

  h.type('@c');
  assert.equal(h.key('Escape').taken, true);
  h.box.value = '';
  h.box.selectionStart = h.box.selectionEnd = 0;
  h.mention.refresh();
  h.type('@');
  assert.deepEqual(h.listed, ['alice', 'claude-lead', 'codex-c', 'all']);

  let downPrevented = false;
  const firstRow = h.list.children[0];
  h.list.emit('mousedown', { button: 0, target: firstRow, preventDefault() { downPrevented = true; } });
  assert.equal(downPrevented, true);
  assert.equal(h.box.value, '@');

  h.list.emit('click', { button: 2, target: firstRow });
  assert.equal(h.box.value, '@');

  h.list.emit('click', { button: 0, target: firstRow });
  assert.equal(h.box.value, '@alice ');
  assert.equal(h.listed, null);
});

test('passive heartbeat polls preserve DOM nodes, scroll position, and live-region quietness, while membership changes rebuild cleanly', () => {
  const h = harness({ agents });
  h.type('hi @c');
  assert.equal(h.key('Escape').taken, true);
  h.type('hi @co');
  assert.equal(h.listed, null);
  assert.equal(h.key('Escape').taken, false);

  h.moveCaret(3, 6);
  h.type('hi @al');
  assert.deepEqual(h.listed, ['alice', 'all']);

  h.key('ArrowDown'); // highlight 'all'
  const firstNodeBeforePoll = h.list.children[0];
  const drawsBeforePoll = h.draws;
  const scrollsBeforePoll = h.scrolls;
  const announcementsBeforePoll = h.announcements;

  // Heartbeat poll changes only last_seen_unix: DOM nodes stay attached, scroll does not jump, and live region stays quiet.
  h.state.view = {
    agents: agents.map((a) => ({ ...a, last_seen_unix: 9999 })),
  };
  h.mention.refresh();
  assert.equal(h.draws, drawsBeforePoll);
  assert.equal(h.scrolls, scrollsBeforePoll);
  assert.equal(h.announcements, announcementsBeforePoll);
  assert.equal(h.list.children[0], firstNodeBeforePoll);

  // Roster change adds 'alex': list rebuilds and preserves highlighted 'all' at index 2.
  h.state.view = {
    agents: [...agents, { handle: 'alex', model: 'Gemini', channels: ['#build'] }],
  };
  h.mention.refresh();
  assert.equal(h.draws, drawsBeforePoll + 1);
  assert.equal(h.scrolls, scrollsBeforePoll);
  assert.equal(h.announcements, announcementsBeforePoll);
  assert.deepEqual(h.listed, ['alex', 'alice', 'all']);
  assert.equal(h.rows[2].selected, 'true');

  h.blur();
  assert.equal(h.listed, null);
  assert.equal(h.status.textContent, '');
});

test('the message box draws mentions of participants as sent messages do, and stays in step with its text', () => {
  const h = harness({ agents, withMirror: true });
  // mention.js marks the field once it can paint it, so the box's own text
  // turns transparent only then.
  assert.ok(h.fieldClasses.has('has-mirror'));

  // Known participants are drawn; an unknown handle stays plain text. The
  // painted copy keeps every letter, and ends with a zero width space so a
  // trailing line break still gets its line.
  h.type('Ping @alice and @nobody\n');
  assert.equal(h.painted, 'Ping [@alice] and @nobody\n​');

  // Moving the caret does not repaint; scrolling the box scrolls the copy.
  const paints = h.paints;
  h.moveCaret(2);
  assert.equal(h.paints, paints);
  h.box.scrollTop = 48;
  h.box.emit('scroll');
  assert.equal(h.mirror.scrollTop, 48);

  // Picking a suggestion inserts text without an input event; the copy
  // follows. So does a programmatic clear after a send.
  h.type('Ask @clau');
  h.key('Enter');
  assert.equal(h.box.value, 'Ask @claude-lead ');
  assert.equal(h.painted, 'Ask [@claude-lead] ​');
  h.box.value = '';
  h.mention.refresh();
  assert.equal(h.painted, '​');
});

test('a renamed participant appears once and choosing the old handle inserts its current name', () => {
  const h = harness({
    agents: [{ handle: 'reviewer-1', name: 'release-reviewer', channels: ['#build'] }],
    target: '#build',
  });
  h.type('Ask @reviewer-1');
  assert.deepEqual(h.listed, ['release-reviewer']);
  h.key('Enter');
  assert.equal(h.box.value, 'Ask @release-reviewer ');
});

test('ranks exact handle ahead of prefix, contains, and role, sorts numbered ties numerically, preserves warnings, and never silently switches @peer-1 to @peer-10', () => {
  const numbered = [
    { handle: 'peer-10', role: 'Build worker', model: 'GPT-6', channels: ['#build'] },
    { handle: 'peer-2', role: 'Security review', model: 'Claude', channels: ['#docs'] },
    { handle: 'peer-1', role: 'Auth migrations', model: 'Claude', channels: ['#docs'] },
    { handle: 'peer-11', role: 'UI polish', model: 'Gemini', channels: ['#build'] },
    { handle: 'peer-3', role: 'Design review', model: 'Claude', channels: ['#build'] },
    { handle: 'reviewer-10', role: 'Docs', model: 'GPT-6', channels: ['#docs'] },
    { handle: 'reviewer-2', role: 'Claude', model: 'Claude', channels: ['#build'] },
    { handle: 'my-review', role: 'QA', model: 'GPT-6', channels: ['#docs'] },
  ];

  // Bare @ sorts channel members first, then non-members, using natural numeric order within each group.
  const bare = harness({ agents: numbered, target: '#build' });
  bare.type('@');
  assert.deepEqual(bare.listed, [
    'peer-3', 'peer-10', 'peer-11', 'reviewer-2',
    'my-review', 'peer-1', 'peer-2', 'reviewer-10',
    'all',
  ]);
  // Role appears after any wake warning, ahead of model; identical role and model are not duplicated.
  assert.equal(bare.rows.find((r) => r.handle === 'peer-3').note, 'Design review · Claude');
  assert.equal(bare.rows.find((r) => r.handle === 'peer-1').note, 'not in #build · Auth migrations · Claude');
  assert.equal(bare.rows.find((r) => r.handle === 'reviewer-2').note, 'Claude');

  // Typing @peer-1 character-by-character with peer-10 in #build and peer-1 outside #build:
  // at @peer-, peer-10 leads as an in-channel prefix match; completing @peer-1 promotes exact
  // peer-1 to row 0 with its warning intact so Enter and Tab never silently switch to peer-10.
  for (const confirmKey of ['Enter', 'Tab']) {
    const exact = harness({ agents: numbered, target: '#build' });
    exact.type('check @p');
    exact.type('check @peer-');
    assert.deepEqual(exact.listed, ['peer-3', 'peer-10', 'peer-11', 'peer-1', 'peer-2']);
    assert.equal(exact.rows[0].handle, 'peer-3');
    assert.equal(exact.rows[0].selected, 'true');

    exact.type('check @peer-1');
    assert.deepEqual(exact.listed, ['peer-1', 'peer-10', 'peer-11']);
    assert.equal(exact.rows[0].handle, 'peer-1');
    assert.equal(exact.rows[0].selected, 'true');
    assert.equal(exact.rows[0].note, 'not in #build · Auth migrations · Claude');

    assert.equal(exact.key(confirmKey).taken, true);
    assert.equal(exact.box.value, 'check @peer-1 ');
    assert.equal(exact.listed, null);
  }

  // Exact > prefix > contains > role, with channel members prioritized within each tier.
  const tiered = harness({ agents: numbered, target: '#build' });
  tiered.type('ask @review');
  assert.deepEqual(tiered.listed, ['reviewer-2', 'reviewer-10', 'my-review', 'peer-3', 'peer-2']);
  assert.equal(tiered.rows[3].note, 'Design review · Claude');
  assert.equal(tiered.rows[4].note, 'not in #build · Security review · Claude');

  // Role-only query picks the exact immutable handle.
  tiered.type('ask @migrations');
  assert.deepEqual(tiered.listed, ['peer-1']);
  assert.equal(tiered.rows[0].note, 'not in #build · Auth migrations · Claude');
  assert.equal(tiered.key('Enter').taken, true);
  assert.equal(tiered.box.value, 'ask @peer-1 ');

  // @all stays ahead of role matches containing "all".
  const allTier = harness({
    agents: [
      { handle: 'peer-1', role: 'All hands coordinator', model: 'Claude', channels: ['#build'] },
      { handle: 'marshall', role: 'Backend', model: 'GPT-6', channels: ['#build'] },
    ],
    target: '#build',
  });
  allTier.type('ping @all');
  assert.deepEqual(allTier.listed, ['all', 'marshall', 'peer-1']);
  allTier.type('ping @ll');
  assert.deepEqual(allTier.listed, ['marshall', 'all', 'peer-1']);

  // Exact-case handle stays ahead of a case-variant even if the variant is in the channel.
  const caseExact = harness({
    agents: [
      { handle: 'Sam', role: 'Lead', model: 'Claude', channels: ['#build'] },
      { handle: 'sam', role: 'Docs', model: 'GPT-6', channels: ['#docs'] },
    ],
    me: 'richard',
    target: '#build',
  });
  caseExact.type('ask @sam');
  assert.deepEqual(caseExact.listed, ['sam', 'Sam']);
  assert.equal(caseExact.rows[0].note, 'not in #build · Docs · GPT-6');
});

test('intentional selection and role changes during live refresh keep the chosen recipient and redraw updated role and warnings', () => {
  const initial = [
    { handle: 'peer-1', role: 'Auth migrations', model: 'Claude', channels: ['#docs'] },
    { handle: 'peer-10', role: 'Build worker', model: 'GPT-6', channels: ['#build'] },
  ];
  const h = harness({ agents: initial, target: '#build' });
  h.type('ping @peer-1');
  assert.deepEqual(h.listed, ['peer-1', 'peer-10']);
  assert.equal(h.rows[0].selected, 'true');

  // Intentionally move highlight to peer-10, then refresh with a role update on peer-1 and a new peer-11.
  h.key('ArrowDown');
  assert.equal(h.rows[1].selected, 'true');
  const drawsBefore = h.draws;
  const scrollsBefore = h.scrolls;
  const announcementsBefore = h.announcements;

  h.state.view = {
    agents: [
      { handle: 'peer-1', role: 'Billing review', model: 'Claude', channels: ['#docs'] },
      { handle: 'peer-10', role: 'Build worker', model: 'GPT-6', channels: ['#build'] },
      { handle: 'peer-11', role: 'Release check', model: 'Gemini', channels: ['#build'] },
    ],
  };
  h.mention.refresh();
  assert.equal(h.draws, drawsBefore + 1);
  assert.equal(h.scrolls, scrollsBefore);
  assert.equal(h.announcements, announcementsBefore);
  assert.deepEqual(h.listed, ['peer-1', 'peer-10', 'peer-11']);
  assert.equal(h.rows[0].note, 'not in #build · Billing review · Claude');
  assert.equal(h.rows[1].selected, 'true');

  // Confirming inserts the intentionally chosen peer-10, not peer-1.
  assert.equal(h.key('Enter').taken, true);
  assert.equal(h.box.value, 'ping @peer-10 ');

  // When peer-1 itself is highlighted and its role changes during refresh, its updated role renders
  // and its warning stays preserved ahead of the role without switching recipient.
  h.type('ping @peer-1');
  assert.equal(h.rows[0].handle, 'peer-1');
  assert.equal(h.rows[0].selected, 'true');
  const drawsBeforeRoleEdit = h.draws;
  h.state.view = {
    agents: [
      { handle: 'peer-1', role: 'Docs audit', model: 'Claude', channels: ['#docs'] },
      { handle: 'peer-10', role: 'Build worker', model: 'GPT-6', channels: ['#build'] },
    ],
  };
  h.mention.refresh();
  assert.equal(h.draws, drawsBeforeRoleEdit + 1);
  assert.equal(h.rows[0].handle, 'peer-1');
  assert.equal(h.rows[0].selected, 'true');
  assert.equal(h.rows[0].note, 'not in #build · Docs audit · Claude');
  assert.equal(h.key('Tab').taken, true);
  assert.equal(h.box.value, 'ping @peer-1 ');
});
