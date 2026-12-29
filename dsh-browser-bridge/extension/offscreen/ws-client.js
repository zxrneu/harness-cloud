/**
 * Offscreen Document WebSocket & HTTPS streaming transfer worker.
 * Strictly follows MV3 Offscreen restrictions: uses ONLY standard Web APIs
 * (WebSocket, fetch, crypto.subtle) and chrome.runtime messaging.
 */
import {
  BridgeErrorCode,
  TRANSFER_TICKET_HEADER,
  TRANSFER_TOKEN_HEADER,
  WS_AUTH_SUBPROTOCOL_PREFIX,
  WS_SUBPROTOCOL,
  createRpcNotification,
} from '../shared/protocol.js';

const HEARTBEAT_INTERVAL_MS = 20_000;
const BASE_BACKOFF_MS = 2_000;
const MAX_BACKOFF_MS = 60_000;
const SLEEPING_BACKOFF_MS = 30_000;

export function createOffscreenTransport({
  WebSocketCtor = globalThis.WebSocket,
  fetchFn = globalThis.fetch.bind(globalThis),
  sendToServiceWorker = (msg) => chrome.runtime.sendMessage(msg),
} = {}) {
  let ws = null;
  let desiredConfig = null;
  let reconnectTimer = null;
  let heartbeatTimer = null;
  let reconnectAttempt = 0;
  let manualDisconnect = false;

  function clearTimers() {
    if (reconnectTimer !== null) {
      clearTimeout(reconnectTimer);
      reconnectTimer = null;
    }
    if (heartbeatTimer !== null) {
      clearInterval(heartbeatTimer);
      heartbeatTimer = null;
    }
  }

  function computeBackoffMs(isSleeping) {
    const base = isSleeping
      ? SLEEPING_BACKOFF_MS
      : Math.min(MAX_BACKOFF_MS, BASE_BACKOFF_MS * Math.pow(2, Math.min(reconnectAttempt, 5)));
    const jitter = Math.floor(Math.random() * 1000);
    return Math.min(MAX_BACKOFF_MS, base + jitter);
  }

  function scheduleReconnect(isSleeping) {
    if (manualDisconnect || !desiredConfig?.autoReconnect) return;
    if (reconnectTimer !== null) clearTimeout(reconnectTimer);
    const delay = computeBackoffMs(isSleeping);
    reconnectAttempt += 1;
    reconnectTimer = setTimeout(() => {
      reconnectTimer = null;
      openSocket();
    }, delay);
  }

  function openSocket() {
    if (!desiredConfig?.wsUrl || !desiredConfig?.token) return;
    clearTimers();
    if (ws) {
      try { ws.close(1000, 'reconnecting'); } catch { /* ignore */ }
      ws = null;
    }

    const protocols = [WS_SUBPROTOCOL, WS_AUTH_SUBPROTOCOL_PREFIX + desiredConfig.token];
    let opened = false;

    const socket = new WebSocketCtor(desiredConfig.wsUrl, protocols);
    ws = socket;

    socket.addEventListener('open', () => {
      if (ws !== socket) return;
      opened = true;
      reconnectAttempt = 0;
      heartbeatTimer = setInterval(() => {
        if (ws && ws.readyState === WebSocketCtor.OPEN) {
          ws.send(JSON.stringify(createRpcNotification('bridge/ping', { ts: Date.now() })));
        }
      }, HEARTBEAT_INTERVAL_MS);
      sendToServiceWorker({ type: 'OFFSCREEN_WS_OPEN' }).catch(() => {});
    });

    socket.addEventListener('message', (event) => {
      if (ws !== socket) return;
      if (typeof event.data === 'string') {
        sendToServiceWorker({ type: 'OFFSCREEN_WS_MESSAGE', text: event.data }).catch(() => {});
      }
    });

    socket.addEventListener('close', (event) => {
      if (ws !== socket) return;
      ws = null;
      clearTimers();
      if (manualDisconnect) {
        sendToServiceWorker({ type: 'OFFSCREEN_WS_STATUS', state: 'disconnected', error: '' }).catch(() => {});
        return;
      }
      // 4001 = replaced by newer connection or token rotated; 1008 = policy/auth error.
      if (event.code === 1008 || event.code === 4003) {
        sendToServiceWorker({
          type: 'OFFSCREEN_WS_STATUS',
          state: 'auth_error',
          error: event.reason || 'Authentication rejected; please re-pair.',
        }).catch(() => {});
        return;
      }
      // If handshake failed before open, treat as potentially sleeping container (503) to avoid aggressive polling.
      const sleeping = !opened;
      sendToServiceWorker({
        type: 'OFFSCREEN_WS_STATUS',
        state: sleeping ? 'sleeping' : 'connecting',
        error: sleeping ? 'Remote DSH instance unreachable or sleeping (waiting to reconnect)' : '',
      }).catch(() => {});
      scheduleReconnect(sleeping);
    });

    socket.addEventListener('error', () => {
      // Browser fires 'close' immediately after 'error'; handle transitions in 'close'.
    });
  }

  function connect({ wsUrl, token, autoReconnect = true }) {
    manualDisconnect = false;
    reconnectAttempt = 0;
    desiredConfig = { wsUrl, token, autoReconnect };
    openSocket();
  }

  function disconnect() {
    manualDisconnect = true;
    desiredConfig = null;
    clearTimers();
    if (ws) {
      try { ws.close(1000, 'user_disconnect'); } catch { /* ignore */ }
      ws = null;
    }
  }

  function sendText(text) {
    if (!ws || ws.readyState !== WebSocketCtor.OPEN) {
      throw new Error('WebSocket is not open');
    }
    ws.send(text);
  }

  async function sha256Hex(bytes) {
    const digest = await crypto.subtle.digest('SHA-256', bytes);
    return [...new Uint8Array(digest)].map((b) => b.toString(16).padStart(2, '0')).join('');
  }

  function bytesToBase64(bytes) {
    let bin = '';
    const step = 0x8000;
    for (let i = 0; i < bytes.length; i += step) {
      bin += String.fromCharCode(...bytes.subarray(i, Math.min(i + step, bytes.length)));
    }
    return btoa(bin);
  }

  function base64ToBytes(b64) {
    const bin = atob(b64);
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i += 1) out[i] = bin.charCodeAt(i);
    return out;
  }

  async function fetchTransfer({ url, ticket, token, expectedSha256, maxBytes }) {
    const resp = await fetchFn(url, {
      method: 'GET',
      credentials: 'omit',
      headers: {
        [TRANSFER_TOKEN_HEADER]: token,
        [TRANSFER_TICKET_HEADER]: ticket,
      },
    });
    if (!resp.ok) {
      return {
        ok: false,
        code: resp.status === 401 ? BridgeErrorCode.UNAUTHORIZED : BridgeErrorCode.TICKET_INVALID,
        error: `transfer GET failed with HTTP ${resp.status}`,
      };
    }
    const buf = new Uint8Array(await resp.arrayBuffer());
    if (typeof maxBytes === 'number' && buf.length > maxBytes) {
      return { ok: false, code: BridgeErrorCode.FILE_TOO_LARGE, error: 'downloaded file exceeds limit' };
    }
    if (expectedSha256) {
      const actual = await sha256Hex(buf);
      if (actual !== expectedSha256.toLowerCase()) {
        return { ok: false, code: BridgeErrorCode.FILE_INTEGRITY_MISMATCH, error: 'SHA-256 mismatch' };
      }
    }
    return { ok: true, size: buf.length, base64: bytesToBase64(buf) };
  }

  async function putTransfer({ url, ticket, token, mimeType, base64 }) {
    const bytes = base64ToBytes(base64);
    const resp = await fetchFn(url, {
      method: 'PUT',
      credentials: 'omit',
      headers: {
        'content-type': mimeType || 'application/octet-stream',
        [TRANSFER_TOKEN_HEADER]: token,
        [TRANSFER_TICKET_HEADER]: ticket,
      },
      body: bytes,
    });
    if (!resp.ok) {
      return {
        ok: false,
        code: resp.status === 401 ? BridgeErrorCode.UNAUTHORIZED : BridgeErrorCode.TICKET_INVALID,
        error: `transfer PUT failed with HTTP ${resp.status}`,
      };
    }
    return { ok: true, size: bytes.length };
  }

  return {
    connect,
    disconnect,
    sendText,
    fetchTransfer,
    putTransfer,
    getState: () => ({ hasSocket: Boolean(ws), reconnectAttempt, manualDisconnect }),
  };
}

// Auto-bind only when running inside Chrome's Offscreen Document.
if (typeof chrome !== 'undefined' && chrome.runtime?.onMessage) {
  const transport = createOffscreenTransport();
  chrome.runtime.onMessage.addListener((message, _sender, sendResponse) => {
    if (!message || message.target !== 'offscreen') return false;
    (async () => {
      switch (message.type) {
        case 'OFFSCREEN_WS_CONNECT':
          transport.connect(message);
          sendResponse({ ok: true });
          return;
        case 'OFFSCREEN_WS_DISCONNECT':
          transport.disconnect();
          sendResponse({ ok: true });
          return;
        case 'OFFSCREEN_WS_SEND':
          transport.sendText(message.text);
          sendResponse({ ok: true });
          return;
        case 'OFFSCREEN_FETCH_TRANSFER':
          sendResponse(await transport.fetchTransfer(message));
          return;
        case 'OFFSCREEN_PUT_TRANSFER':
          sendResponse(await transport.putTransfer(message));
          return;
        default:
          sendResponse({ ok: false, error: `Unknown offscreen message: ${message.type}` });
      }
    })().catch((err) => {
      sendResponse({ ok: false, error: err?.message || String(err) });
    });
    return true;
  });
}
