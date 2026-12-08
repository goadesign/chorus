// Render a participant's read-only Herdr stream in the dashboard side pane.
(() => {
  "use strict";

  // All panes share the vendor asset load. A failed load can be retried.
  let terminalAssets;
  function loadTerminal() {
    if (terminalAssets) return terminalAssets;
    const script = document.createElement("script");
    script.src = "/ui/xterm/xterm.js";
    const style = document.createElement("link");
    style.rel = "stylesheet";
    style.href = "/ui/xterm/xterm.css";
    terminalAssets = Promise.all([script, style].map((node) => new Promise((resolve, reject) => {
      node.addEventListener("load", resolve, { once: true });
      node.addEventListener("error", reject, { once: true });
      document.head.append(node);
    }))).catch((err) => {
      script.remove();
      style.remove();
      terminalAssets = null;
      throw err;
    });
    return terminalAssets;
  }

  // The pinned renderer creates its geometry and theme styles synchronously
  // in open(). Add the page's style nonce before those styles enter the DOM.
  function openScreen(terminal, host) {
    const nonce = document.querySelector('meta[name="chorus-terminal-style-nonce"]').content;
    const createElement = document.createElement;
    document.createElement = function (tag, options) {
      const node = createElement.call(this, tag, options);
      if (tag === "style") node.nonce = nonce;
      return node;
    };
    try {
      terminal.open(host);
    } finally {
      document.createElement = createElement;
    }
  }

  // mount owns exactly one connection until the pane closes or reconnects.
  function mount(root, swarm, handle) {
    const screen = document.createElement("div");
    screen.className = "terminal-screen";
    const host = document.createElement("div");
    host.className = "terminal-host";
    screen.append(host);
    const footer = document.createElement("div");
    footer.className = "terminal-footer";
    const status = document.createElement("span");
    status.setAttribute("role", "status");
    const jump = document.createElement("button");
    jump.className = "stream-action";
    jump.type = "button";
    jump.textContent = "Jump to live";
    jump.hidden = true;
    const retry = document.createElement("button");
    retry.className = "stream-action";
    retry.type = "button";
    retry.textContent = "Reconnect";
    retry.hidden = true;
    footer.append(status, jump, retry);
    root.append(screen, footer);

    let disposed = false;
    let connection;
    let terminal;

    jump.addEventListener("click", () => terminal.scrollToBottom());
    retry.addEventListener("click", connect);

    // Connect after xterm loads. Reconnecting starts at Herdr's latest paint.
    async function connect() {
      status.textContent = "Opening terminal…";
      jump.hidden = true;
      retry.hidden = true;
      try {
        await loadTerminal();
        if (disposed) return;
        terminal?.dispose();
        const renderedTerminal = new window.Terminal({
          disableStdin: true,
          cursorBlink: false,
          scrollback: 5000,
          fontSize: 12,
          theme: { background: "#14181f", foreground: "#e8edf4" },
        });
        terminal = renderedTerminal;
        // Leave Tab and Escape to the dashboard and the browser.
        renderedTerminal.attachCustomKeyEventHandler(() => false);
        // OSC 52 can ask a local terminal to change the system clipboard.
        renderedTerminal.parser.registerOscHandler(52, () => true);
        renderedTerminal.parser.registerOscHandler(8, () => true);
        const url = new URL(`/swarms/${encodeURIComponent(swarm)}/agents/${encodeURIComponent(handle)}/terminal`, window.location.href);
        url.protocol = url.protocol === "https:" ? "wss:" : "ws:";
        const socket = new WebSocket(url);
        connection = socket;
        let opened = false;
        socket.addEventListener("message", ({ data }) => {
          if (disposed || connection !== socket) return;
          const { kind, value } = JSON.parse(data).event;
          if (kind === "size") {
            if (!opened) {
              renderedTerminal.resize(value.cols, value.rows);
              openScreen(renderedTerminal, host);
              renderedTerminal.onScroll(() => {
                const { viewportY, baseY } = renderedTerminal.buffer.active;
                jump.hidden = viewportY >= baseY;
              });
              opened = true;
              status.textContent = "";
            } else {
              // Apply a new size after xterm has drawn the preceding output.
              renderedTerminal.write("", () => renderedTerminal.resize(value.cols, value.rows));
            }
          } else if (kind === "output") {
            const bytes = Uint8Array.from(atob(value), (byte) => byte.charCodeAt(0));
            renderedTerminal.write(bytes, () => {
              if (connection === socket && socket.readyState === WebSocket.OPEN) {
                socket.send(JSON.stringify({ bytes: bytes.length }));
              }
            });
          }
        });
        socket.addEventListener("close", (event) => {
          if (!disposed && connection === socket) showReconnect(event.code === 1000);
        });
      } catch {
        if (!disposed) showReconnect();
      }
    }

    // The rendered output remains visible if the connection is lost.
    function showReconnect(ended = false) {
      status.textContent = ended ? "Terminal closed." : "Terminal connection lost.";
      retry.hidden = false;
    }

    void connect();
    return () => {
      disposed = true;
      connection?.close();
      terminal?.dispose();
    };
  }

  window.ChorusTerminal = { mount };
})();
