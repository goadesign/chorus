// Exercise the served viewer with an xterm stub at the keyboard boundary.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import vm from 'node:vm';

const source = await readFile(new URL('./ui/terminal.js', import.meta.url), 'utf8');

// mountViewer supplies renderer events, size measurements, and scroll state at
// the same boundaries used by the browser.
async function mountViewer() {
  let terminal;
  let socket;
  let observer;
  class Terminal {
    constructor(options) {
      this.options = { fontFamily: 'monospace', ...options };
      terminal = this;
    }
    parser = { registerOscHandler() {} };
    buffer = { active: { viewportY: 0, baseY: 0 } };
    attachCustomKeyEventHandler(handler) { this.keyHandler = handler; }
    resize(cols, rows) { this.cols = cols; this.rows = rows; }
    open(host) { this.element = host; }
    onScroll(handler) { this.scroll = handler; }
    onRender(handler) { this.render = handler; }
    write(_bytes, after) { after(); }
    scrollToBottom() {
      this.buffer.active.viewportY = this.buffer.active.baseY;
      this.scroll();
    }
    dispose() {}
  }
  class WebSocket {
    constructor() { socket = this; }
    events = {};
    addEventListener(name, listener) { this.events[name] = listener; }
    close() { this.closed = true; }
  }
  class ResizeObserver {
    constructor(handler) { this.resize = handler; observer = this; }
    observe(node) { this.node = node; }
    disconnect() { this.disconnected = true; }
  }
  // Vendor tags load on the next microtask, as they would after the user opens
  // Terminal. The canvas uses fixed cell proportions to check both dimensions.
  const document = {
    head: {
      append(node) { queueMicrotask(node.events.load); },
    },
    createElement() {
      return {
        children: [],
        events: {},
        addEventListener(name, listener) { this.events[name] = listener; },
        setAttribute() {},
        append(...nodes) { this.children.push(...nodes); },
        getContext() {
          return {
            measureText() {
              const size = parseFloat(this.font);
              return { width: 0.6 * size, fontBoundingBoxAscent: size, fontBoundingBoxDescent: 0.15 * size };
            },
          };
        },
      };
    },
  };
  const window = { Terminal, location: { href: 'http://127.0.0.1:9440/' } };
  const getComputedStyle = () => ({
    paddingLeft: '12px', paddingRight: '12px', paddingTop: '10px', paddingBottom: '10px',
  });
  vm.runInNewContext(source, { document, window, WebSocket, URL, ResizeObserver, getComputedStyle });
  const root = document.createElement('div');
  const close = window.ChorusTerminal.mount(root, 'work', 'builder');
  await new Promise((resolve) => setImmediate(resolve));
  return {
    terminal, socket, observer, close, screen: root.children[0], jump: root.children[1].children[1],
    receiveGrid(cols, rows) {
      socket.events.message({ data: JSON.stringify({ event: { kind: 'size', value: { cols, rows } } }) });
    },
  };
}

test('the terminal renderer leaves Tab, Shift+Tab, and Escape to the browser', async () => {
  const { terminal, close } = await mountViewer();
  assert.equal(terminal.options.disableStdin, true);
  assert.equal(typeof terminal.keyHandler, 'function');
  assert.equal(terminal.keyHandler({ key: 'Tab', shiftKey: false }), false);
  assert.equal(terminal.keyHandler({ key: 'Tab', shiftKey: true }), false);
  assert.equal(terminal.keyHandler({ key: 'Escape' }), false);
  close();
});

test('text fits both pane dimensions without changing the Herdr grid', async () => {
  const h = await mountViewer();
  Object.assign(h.screen, { clientWidth: 652, clientHeight: 860, scrollHeight: 860, scrollTop: 0 });
  h.receiveGrid(124, 56);
  assert.equal(h.terminal.options.fontSize, 8);
  assert.equal(h.terminal.cols, 124);
  assert.equal(h.terminal.rows, 56);

  h.receiveGrid(80, 24);
  assert.equal(h.terminal.options.fontSize, 12);
  h.screen.clientWidth = 500;
  h.observer.resize();
  assert.equal(h.terminal.options.fontSize, 9);

  h.screen.clientWidth = 650;
  h.screen.clientHeight = 300;
  h.observer.resize();
  assert.equal(h.terminal.options.fontSize, 9);
  assert.equal(h.terminal.cols, 80);
  assert.equal(h.terminal.rows, 24);
  h.close();
  assert.equal(h.observer.disconnected, true);
  assert.equal(h.socket.closed, true);
});

test('a grid larger than the pane stays at the live edge until the viewer scrolls up', async () => {
  const h = await mountViewer();
  Object.assign(h.screen, { clientWidth: 390, clientHeight: 200, scrollHeight: 600, scrollTop: 0 });
  h.receiveGrid(150, 60);
  assert.equal(h.terminal.options.fontSize, 8);
  assert.equal(h.screen.scrollTop, 400);
  assert.equal(h.jump.hidden, true);

  h.screen.scrollTop = 100;
  h.screen.events.scroll();
  h.terminal.render();
  assert.equal(h.screen.scrollTop, 100);
  assert.equal(h.jump.hidden, false);

  h.terminal.buffer.active.baseY = 25;
  h.jump.events.click();
  assert.equal(h.terminal.buffer.active.viewportY, 25);
  assert.equal(h.screen.scrollTop, 400);
  assert.equal(h.jump.hidden, true);
  h.close();
});
