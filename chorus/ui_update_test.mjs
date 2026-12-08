// Exercise dashboard approval, restart readiness, and existing draft/reload behavior.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import vm from 'node:vm';

const source = await readFile(new URL('./ui/update.js', import.meta.url), 'utf8');
const available = {
  current_version: '0.9.0', latest_version: '0.10.0', update_available: true,
  release_url: 'https://github.com/goadesign/chorus/releases/tag/v0.10.0',
};

function response(status, body, headers = {}) {
  return { status, ok: status >= 200 && status < 300,
    json: async () => body, text: async () => typeof body === 'string' ? body : JSON.stringify(body),
    headers: new Headers({ 'Content-Type': 'application/json', ...headers }) };
}

// The fixture implements only browser APIs the served controller uses. Its
// timer advances the accepted 30s restart window without waiting in real time.
// version is the release the page was served by ('' for none), and storage
// is this browser's saved values, shared between harnesses to model a reload;
// localStorage, when given, replaces the storage object to model a browser
// that refuses it.
function harness(reply, { version = '', storage = new Map(), localStorage } = {}) {
  const elements = new Map();
  const ids = ['update-banner', 'update-message', 'update-release', 'btn-update-chorus', 'btn-reload-ui',
    'btn-dismiss-update', 'send-text', 'brand', 'brand-version', 'active-title'];
  let activeElement = null;
  for (const id of ids) {
    const classes = new Set();
    elements.set(id, { hidden: true, disabled: false, textContent: '', value: '', attributes: {}, handlers: {},
      classList: { toggle(name, on) { if (on) classes.add(name); else classes.delete(name); }, contains: name => classes.has(name) },
      setAttribute(key, value) { this.attributes[key] = value; },
      addEventListener(event, callback) { this.handlers[event] = callback; },
      focus() { activeElement = this; } });
  }
  const metas = { 'meta[name="chorus-ui-build"]': 'loaded-build', 'meta[name="chorus-version"]': version };
  const calls = [];
  let reloads = 0;
  let elapsed = 0;
  let deadline;
  const context = {
    document: {
      querySelector: selector => (metas[selector] ? { content: metas[selector] } : null),
      getElementById: id => elements.get(id),
      get activeElement() { return activeElement; },
    },
    localStorage: localStorage
      ?? { getItem: key => storage.get(key) ?? null, setItem: (key, value) => storage.set(key, String(value)) },
    window: { location: { reload() { reloads += 1; } } }, URL, AbortController,
    fetch: async (url, options = {}) => {
      calls.push({ url, options });
      return reply(url, options);
    },
    setTimeout(callback, delay) {
      if (delay === 30000) { deadline = callback; return 1; }
      elapsed += delay;
      if (elapsed >= 30000) deadline?.();
      queueMicrotask(callback);
      return 2;
    },
    clearTimeout() { deadline = undefined; },
  };
  vm.runInNewContext(source, context);
  return { controller: context.window.ChorusUpdate, elements, calls, storage,
    get reloads() { return reloads; },
    get activeElement() { return activeElement; },
    expire() { deadline(); },
    click(id) { return elements.get(id).handlers.click(); } };
}

test('approval installs once, waits through a disconnect and old version, then offers manual Reload without changing a draft', async () => {
  let health = 0;
  const h = harness((url, options) => {
    if (url === '/update' && !options.method) return response(200, available);
    if (url === '/update') return response(202, { status: 'restarting', version: '0.10.0' });
    if (++health === 1) throw new Error('connection refused');
    if (health === 2) {
      h.controller.checkUIBuild(response(304, null, { 'X-Chorus-UI-Build': 'new-build' }));
      assert.equal(h.elements.get('btn-reload-ui').hidden, true);
    }
    return response(200, null, { 'X-Chorus-Version': health < 3 ? '0.9.0' : '0.10.0' });
  });
  h.elements.get('send-text').value = 'Keep this unsent instruction';
  await h.controller.start();
  assert.match(h.elements.get('update-message').textContent, /Chorus v0.10.0 is available/);
  assert.equal(h.elements.get('update-release').href, available.release_url);
  assert.equal(h.calls.filter(call => call.options.method === 'POST').length, 0);
  await h.click('btn-update-chorus');
  assert.equal(health, 3);
  assert.equal(h.calls.filter(call => call.options.method === 'POST').length, 1);
  const approved = h.calls.find(call => call.options.method === 'POST').options;
  assert.equal(approved.headers['Content-Type'], 'application/json');
  assert.deepEqual(JSON.parse(approved.body), { version: '0.10.0' });
  assert.equal(h.elements.get('btn-reload-ui').hidden, false);
  assert.match(h.elements.get('update-message').textContent, /v0.10.0 is running/);
  assert.equal(h.elements.get('send-text').value, 'Keep this unsent instruction');
  assert.equal(h.reloads, 0);
  h.click('btn-reload-ui');
  assert.equal(h.reloads, 1);
});

test('the approved version stays bound to the notice when another release appears before the click', async () => {
  let latest = '0.10.0';
  let target;
  const h = harness((_url, options) => {
    if (!options.method) return response(200, { ...available, latest_version: latest });
    target = JSON.parse(options.body).version;
    return response(200, { status: 'up_to_date', version: target });
  });
  await h.controller.start();
  latest = '0.11.0';
  await h.click('btn-update-chorus');
  assert.equal(target, '0.10.0');
});

test('a changed dashboard keeps its existing Reload notice instead of offering installation', async () => {
  const h = harness(() => response(200, available));
  await h.controller.start();
  h.controller.checkUIBuild(response(304, null, { 'X-Chorus-UI-Build': 'new-build' }));
  assert.equal(h.elements.get('update-message').textContent, 'Dashboard updated');
  assert.equal(h.elements.get('btn-update-chorus').hidden, true);
  assert.equal(h.elements.get('btn-reload-ui').hidden, false);
});

for (const status of [404, 502]) {
  test(`availability HTTP ${status} leaves coordination and dashboard reload usable`, async () => {
    const h = harness(() => response(status, { error: 'unavailable' }));
    await h.controller.start();
    assert.equal(h.elements.get('update-banner').hidden, true);
    h.controller.checkUIBuild(response(304, null, { 'X-Chorus-UI-Build': 'new-build' }));
    assert.equal(h.elements.get('btn-reload-ui').hidden, false);
  });
}

test('offline availability checks and up-to-date or unsafe release notices stay quiet', async () => {
  for (const result of [null, { ...available, update_available: false }, { ...available, release_url: 'javascript:alert(1)' }]) {
    const h = harness(() => {
      if (!result) throw new Error('offline');
      return response(200, result);
    });
    await h.controller.start();
    assert.equal(h.elements.get('update-banner').hidden, true);
  }
});

for (const status of [403, 500, 502]) {
  test(`installation HTTP ${status} reports the owner error and requires a fresh click to retry`, async () => {
    const h = harness((_url, options) => options.method
      ? response(status, { error: 'installation is unavailable' }) : response(200, available));
    await h.controller.start();
    await h.click('btn-update-chorus');
    assert.match(h.elements.get('update-message').textContent, /installation is unavailable/);
    assert.equal(h.elements.get('btn-update-chorus').textContent, 'Try again');
    assert.equal(h.elements.get('btn-update-chorus').disabled, false);
    assert.equal(h.calls.filter(call => call.options.method === 'POST').length, 1);
    assert.equal(h.reloads, 0);
  });
}

for (const error of ['an update is already in progress', 'v0.10.0 would downgrade the running v0.11.0']) {
  test(`conflict offers a manual refresh without retrying stale approval: ${error}`, async () => {
    const h = harness((_url, options) => options.method
      ? response(409, { error }) : response(200, available));
    h.elements.get('send-text').value = 'Keep this draft';
    await h.controller.start();
    await h.click('btn-update-chorus');
    assert.ok(h.elements.get('update-message').textContent.includes(error));
    assert.equal(h.elements.get('btn-reload-ui').hidden, false);
    assert.equal(h.elements.get('btn-update-chorus').hidden, true);
    assert.equal(h.elements.get('send-text').value, 'Keep this draft');
    assert.equal(h.calls.filter(call => call.options.method === 'POST').length, 1);
    assert.equal(h.reloads, 0);
  });
}

test('the existing request guard can explain a rejection in plain text', async () => {
  const h = harness((_url, options) => options.method
    ? response(403, 'forbidden: request must be addressed to this machine', { 'Content-Type': 'text/plain' })
    : response(200, available));
  await h.controller.start();
  await h.click('btn-update-chorus');
  assert.match(h.elements.get('update-message').textContent, /request must be addressed to this machine/);
  assert.equal(h.elements.get('btn-update-chorus').disabled, false);
});

test('readiness timeout offers a read-only check and never repeats the accepted installation', async () => {
  let healthy = false;
  const h = harness((url, options) => {
    if (url === '/update' && !options.method) return response(200, available);
    if (url === '/update') return response(202, { status: 'restarting', version: '0.10.0' });
    return response(200, null, { 'X-Chorus-Version': healthy ? '0.10.0' : '0.9.0' });
  });
  await h.controller.start();
  await h.click('btn-update-chorus');
  assert.match(h.elements.get('update-message').textContent, /has not become healthy yet/);
  assert.equal(h.elements.get('btn-update-chorus').textContent, 'Check again');
  healthy = true;
  await h.click('btn-update-chorus');
  assert.equal(h.elements.get('btn-reload-ui').hidden, false);
  assert.equal(h.calls.filter(call => call.options.method === 'POST').length, 1);
});

test('an already-current response offers Reload without waiting for a restart', async () => {
  const h = harness((_url, options) => options.method
    ? response(200, { status: 'up_to_date', version: '0.10.0' }) : response(200, available));
  await h.controller.start();
  await h.click('btn-update-chorus');
  assert.equal(h.elements.get('btn-reload-ui').hidden, false);
  assert.equal(h.calls.some(call => call.url === '/healthz'), false);
});

test('the readiness deadline cancels a health request that never answers', async () => {
  const h = harness((url, options) => {
    if (url === '/update' && !options.method) return response(200, available);
    if (url === '/update') return response(202, { status: 'restarting', version: '0.10.0' });
    return new Promise((_resolve, reject) => options.signal.addEventListener('abort', () => reject(new Error('aborted'))));
  });
  await h.controller.start();
  const pending = h.click('btn-update-chorus');
  await new Promise(resolve => setImmediate(resolve));
  h.expire();
  await pending;
  assert.equal(h.elements.get('btn-update-chorus').textContent, 'Check again');
  assert.equal(h.elements.get('btn-reload-ui').hidden, true);
});

test('duplicate clicks during installation do not send a second POST', async () => {
  let finish;
  const h = harness((_url, options) => options.method
    ? new Promise(resolve => { finish = resolve; }) : response(200, available));
  await h.controller.start();
  const pending = h.click('btn-update-chorus');
  assert.equal(h.elements.get('btn-update-chorus').disabled, true);
  await h.click('btn-update-chorus');
  assert.equal(h.calls.filter(call => call.options.method === 'POST').length, 1);
  finish(response(200, { status: 'up_to_date', version: '0.10.0' }));
  await pending;
});

test('the release that served the page sits under the Chorus name, and a newer one is announced once after it arrives', async () => {
  const upToDate = () => response(200, { ...available, current_version: '1.6.0', latest_version: '1.6.0', update_available: false });
  const storage = new Map();
  const banner = h => h.elements.get('update-banner');

  // First visit: the version is named and linked, recorded, and not announced.
  const first = harness(upToDate, { version: '1.5.1', storage });
  await first.controller.start();
  const link = first.elements.get('brand-version');
  assert.equal(link.textContent, 'v1.5.1');
  assert.equal(link.href, 'https://github.com/goadesign/chorus/releases/tag/v1.5.1');
  assert.equal(link.attributes['aria-label'], 'Chorus v1.5.1 release notes');
  assert.equal(banner(first).hidden, true);
  assert.equal(storage.get('chorus_seen_version'), '1.5.1');

  // After an update, the next page announces the newer release once.
  const updated = harness(upToDate, { version: '1.6.0', storage });
  await updated.controller.start();
  assert.equal(banner(updated).hidden, false);
  assert.equal(updated.elements.get('update-message').textContent, 'Now on Chorus v1.6.0');
  assert.equal(updated.elements.get('update-release').hidden, false);
  assert.equal(updated.elements.get('update-release').textContent, "What's new");
  assert.equal(updated.elements.get('update-release').href, 'https://github.com/goadesign/chorus/releases/tag/v1.6.0');
  assert.equal(updated.elements.get('btn-dismiss-update').hidden, false);
  assert.equal(updated.elements.get('btn-reload-ui').hidden, true);
  assert.equal(updated.elements.get('btn-update-chorus').hidden, true);
  assert.ok(updated.elements.get('brand').classList.contains('is-new'));

  // Dismiss puts it away. A click that did not focus it (some browsers do not
  // focus buttons on click) leaves focus where the reader had it.
  storage.set('chorus_seen_version', '1.5.1');
  const clicked = harness(upToDate, { version: '1.6.0', storage });
  await clicked.controller.start();
  clicked.elements.get('send-text').focus();
  clicked.click('btn-dismiss-update');
  assert.equal(banner(clicked).hidden, true);
  assert.equal(clicked.activeElement, clicked.elements.get('send-text'));

  // From the keyboard, its focus moves to the conversation title.
  updated.elements.get('btn-dismiss-update').focus();
  updated.click('btn-dismiss-update');
  assert.equal(banner(updated).hidden, true);
  assert.equal(updated.elements.get('brand').classList.contains('is-new'), false);
  assert.equal(updated.activeElement, updated.elements.get('active-title'));

  // The next page, and a downgrade, stay quiet.
  for (const version of ['1.6.0', '1.5.1']) {
    const later = harness(upToDate, { version, storage });
    await later.controller.start();
    assert.equal(banner(later).hidden, true, `v${version}`);
    assert.equal(later.elements.get('brand-version').textContent, `v${version}`);
  }
});

test('the arrival notice waits for the availability check, so an available update never replaces it', async () => {
  let answer;
  const pending = new Promise(resolve => { answer = resolve; });
  const storage = new Map([['chorus_seen_version', '1.5.1']]);
  const h = harness(() => pending, { version: '1.6.0', storage });
  const started = h.controller.start();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(h.elements.get('brand-version').textContent, 'v1.6.0');
  assert.equal(h.elements.get('update-banner').hidden, true);
  assert.equal(h.elements.get('brand').classList.contains('is-new'), false);
  answer(response(200, { ...available, current_version: '1.6.0', latest_version: '1.6.0', update_available: false }));
  await started;
  assert.equal(h.elements.get('update-message').textContent, 'Now on Chorus v1.6.0');
});

test('releases compare by number, not by text', async () => {
  for (const [seen, version, announced] of [['1.9.0', '1.10.0', true], ['1.10.0', '1.9.0', false],
    ['1.6.0', '2.0.0', true], ['1.5', '1.6.0', false], ['', '1.6.0', false]]) {
    const storage = new Map(seen ? [['chorus_seen_version', seen]] : []);
    const h = harness(() => response(404, {}), { version, storage });
    await h.controller.start();
    assert.equal(h.elements.get('update-banner').hidden, !announced, `${seen || 'first visit'} -> ${version}`);
  }
});

test('a browser that refuses to read or save the seen release shows the version and never announces it', async () => {
  const refuse = () => { throw new Error('storage refused'); };
  for (const localStorage of [{ getItem: refuse, setItem: refuse }, { getItem: () => '1.5.1', setItem: refuse }]) {
    const h = harness(() => response(404, {}), { version: '1.6.0', localStorage });
    await h.controller.start();
    assert.equal(h.elements.get('brand-version').textContent, 'v1.6.0');
    assert.equal(h.elements.get('update-banner').hidden, true);
  }
});

test('an available release and a changed dashboard take precedence over the arrival notice', async () => {
  const storage = new Map([['chorus_seen_version', '1.5.1']]);
  const newer = { ...available, current_version: '1.6.0', latest_version: '1.6.1',
    release_url: 'https://github.com/goadesign/chorus/releases/tag/v1.6.1' };
  const h = harness(() => response(200, newer), { version: '1.6.0', storage });
  await h.controller.start();
  assert.equal(h.elements.get('update-message').textContent, 'Chorus v1.6.1 is available');
  assert.equal(h.elements.get('update-release').textContent, 'Release notes');
  assert.equal(h.elements.get('update-release').href, newer.release_url);
  assert.equal(h.elements.get('btn-dismiss-update').hidden, true);

  storage.set('chorus_seen_version', '1.5.1');
  const quiet = harness(() => response(200, { ...newer, latest_version: '1.6.0', update_available: false }), { version: '1.6.0', storage });
  await quiet.controller.start();
  quiet.controller.checkUIBuild(response(304, null, { 'X-Chorus-UI-Build': 'new-build' }));
  assert.equal(quiet.elements.get('update-message').textContent, 'Dashboard updated');
  assert.equal(quiet.elements.get('btn-dismiss-update').hidden, true);
});

test('a page without a named release and a damaged saved value show and announce nothing', async () => {
  const storage = new Map([['chorus_seen_version', 'garbage']]);
  const unnamed = harness(() => response(404, {}), { storage });
  await unnamed.controller.start();
  assert.equal(unnamed.elements.get('brand-version').textContent, '');
  assert.equal(unnamed.elements.get('brand-version').href, undefined);
  assert.equal(storage.get('chorus_seen_version'), 'garbage');

  const damaged = harness(() => response(404, {}), { version: '1.6.0', storage });
  await damaged.controller.start();
  assert.equal(damaged.elements.get('update-banner').hidden, true);
  assert.equal(storage.get('chorus_seen_version'), '1.6.0');
});
