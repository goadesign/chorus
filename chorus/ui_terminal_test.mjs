// Exercise the served viewer with an xterm stub at the keyboard boundary.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import vm from 'node:vm';

const source = await readFile(new URL('./ui/terminal.js', import.meta.url), 'utf8');

test('the terminal renderer leaves Tab, Shift+Tab, and Escape to the browser', async () => {
  let keyHandler;
  let terminalOptions;
  class Terminal {
    constructor(options) { terminalOptions = options; }
    parser = { registerOscHandler() {} };
    attachCustomKeyEventHandler(handler) { keyHandler = handler; }
    dispose() {}
  }
  class WebSocket {
    addEventListener() {}
    close() {}
  }
  // Vendor tags load on the next microtask, as they would after the user opens
  // Terminal. The fake socket keeps the test at the renderer boundary.
  const document = {
    head: {
      append(node) { queueMicrotask(node.events.load); },
    },
    createElement() {
      return {
        events: {},
        addEventListener(name, listener) { this.events[name] = listener; },
        setAttribute() {},
        append() {},
      };
    },
  };
  const window = { Terminal, location: { href: 'http://127.0.0.1:9440/' } };
  vm.runInNewContext(source, { document, window, WebSocket, URL });
  const close = window.ChorusTerminal.mount(document.createElement('div'), 'work', 'builder');
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(terminalOptions.disableStdin, true);
  assert.equal(typeof keyHandler, 'function');
  assert.equal(keyHandler({ key: 'Tab', shiftKey: false }), false);
  assert.equal(keyHandler({ key: 'Tab', shiftKey: true }), false);
  assert.equal(keyHandler({ key: 'Escape' }), false);
  close();
});
