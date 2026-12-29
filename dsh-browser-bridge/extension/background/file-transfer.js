/**
 * Bidirectional file transfer engine inside the Chrome MV3 extension:
 * 1. Remote /workspace -> Local browser webpage:
 *    - Reassembles WSS chunks (<=4MB) or streams from Offscreen HTTPS ticket (>4MB)
 *    - Verifies SHA-256 integrity
 *    - Injects native File + DataTransfer into <input type="file">, Dropzone, or Paste target
 *    - Falls back to chrome.downloads.download into Downloads/dsh-uploads/ when requested
 * 2. Local webpage export/download -> Remote /workspace/default/downloads/:
 *    - Captures HTTP(S) Content-Disposition: attachment responses via CDP Fetch domain
 *    - Captures frontend blob: URL downloads via controlled in-tab fetch(blobUrl)
 *    - Ships bytes back via WSS chunks (<=4MB) or HTTPS PUT ticket (>4MB)
 */
import {
  BridgeErrorCode,
  DEFAULT_MAX_FILE_BYTES,
  WSS_CHUNK_BYTES,
  WSS_INLINE_MAX_BYTES,
  deriveTransferBaseUrl,
  sanitizeDownloadFilename,
} from '../shared/protocol.js';
import { appendRecentTransfer, getLocalConfig } from './storage.js';

function base64ToUint8Array(b64) {
  const bin = atob(b64);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i += 1) {
    out[i] = bin.charCodeAt(i);
  }
  return out;
}

function uint8ArrayToBase64(bytes) {
  let bin = '';
  const step = 0x8000;
  for (let i = 0; i < bytes.length; i += step) {
    const slice = bytes.subarray(i, Math.min(i + step, bytes.length));
    bin += String.fromCharCode(...slice);
  }
  return btoa(bin);
}

async function sha256Hex(bytes) {
  const digest = await crypto.subtle.digest('SHA-256', bytes);
  return [...new Uint8Array(digest)].map((b) => b.toString(16).padStart(2, '0')).join('');
}

function concatChunks(chunks, totalBytes) {
  const merged = new Uint8Array(totalBytes);
  let offset = 0;
  for (const chunk of chunks) {
    merged.set(chunk, offset);
    offset += chunk.length;
  }
  return merged;
}

function parseFilenameFromDisposition(headerVal, fallbackUrl) {
  if (typeof headerVal === 'string') {
    const utf8Match = headerVal.match(/filename\*\s*=\s*UTF-8''([^;\s]+)/i);
    if (utf8Match) {
      try {
        return sanitizeDownloadFilename(decodeURIComponent(utf8Match[1]));
      } catch {
        // Fallback below.
      }
    }
    const quotedMatch = headerVal.match(/filename\s*=\s*"([^"]+)"/i);
    if (quotedMatch) return sanitizeDownloadFilename(quotedMatch[1]);
    const bareMatch = headerVal.match(/filename\s*=\s*([^;\s]+)/i);
    if (bareMatch) return sanitizeDownloadFilename(bareMatch[1]);
  }
  try {
    const parsed = new URL(fallbackUrl);
    const seg = parsed.pathname.split('/').pop();
    if (seg) return sanitizeDownloadFilename(decodeURIComponent(seg));
  } catch {
    // Ignore.
  }
  return 'download.bin';
}

export function createExtensionFileTransfer({ chromeApi = chrome, tabManager, debuggerDriver, sendToOffscreen }) {
  // Transient in-flight chunk buffers (cleared immediately once transfer finishes or fails).
  const incomingChunks = new Map();

  function receiveChunk({ transferId, index, total, base64 }) {
    if (!transferId || typeof index !== 'number' || typeof total !== 'number' || typeof base64 !== 'string') {
      const err = new Error('invalid file chunk payload');
      err.code = BridgeErrorCode.INVALID_PARAMS;
      throw err;
    }
    if (total <= 0 || total > 512 || index < 0 || index >= total) {
      const err = new Error('invalid file chunk bounds');
      err.code = BridgeErrorCode.INVALID_PARAMS;
      throw err;
    }
    let state = incomingChunks.get(transferId);
    if (!state) {
      state = { total, parts: new Array(total), received: 0, totalBytes: 0, createdAt: Date.now() };
      incomingChunks.set(transferId, state);
    }
    const bytes = base64ToUint8Array(base64);
    if (!state.parts[index]) {
      state.received += 1;
      state.totalBytes += bytes.length;
    }
    state.parts[index] = bytes;
    return { transferId, received: state.received, total: state.total };
  }

  function consumeInlineChunks(transferId) {
    const state = incomingChunks.get(transferId);
    incomingChunks.delete(transferId);
    if (!state || state.received !== state.total) {
      const err = new Error(`incomplete chunked transfer "${transferId}"`);
      err.code = BridgeErrorCode.FILE_INTEGRITY_MISMATCH;
      throw err;
    }
    return concatChunks(state.parts, state.totalBytes);
  }

  async function resolveBytes(transfer, expectedSha256, maxBytes = DEFAULT_MAX_FILE_BYTES) {
    let bytes;
    if (transfer?.kind === 'inline-chunks') {
      bytes = consumeInlineChunks(transfer.transferId);
    } else if (transfer?.kind === 'http-ticket') {
      const config = await getLocalConfig(chromeApi.storage.local);
      const res = await sendToOffscreen({
        type: 'OFFSCREEN_FETCH_TRANSFER',
        url: transfer.url,
        ticket: transfer.ticket,
        token: config.token,
        expectedSha256,
        maxBytes,
      });
      if (!res?.ok) {
        const err = new Error(res?.error || 'offscreen transfer fetch failed');
        err.code = res?.code || BridgeErrorCode.INTERNAL_ERROR;
        throw err;
      }
      bytes = base64ToUint8Array(res.base64);
    } else {
      const err = new Error('unsupported transfer descriptor');
      err.code = BridgeErrorCode.INVALID_PARAMS;
      throw err;
    }
    if (bytes.length > maxBytes) {
      const err = new Error(`file exceeds maximum transfer size (${bytes.length} > ${maxBytes})`);
      err.code = BridgeErrorCode.FILE_TOO_LARGE;
      throw err;
    }
    if (expectedSha256) {
      const actual = await sha256Hex(bytes);
      if (actual !== expectedSha256.toLowerCase()) {
        const err = new Error(`SHA-256 mismatch: expected ${expectedSha256}, got ${actual}`);
        err.code = BridgeErrorCode.FILE_INTEGRITY_MISMATCH;
        throw err;
      }
    }
    return bytes;
  }

  /**
   * Inject a file from remote /workspace into a webpage input[type=file], Dropzone, or paste target.
   */
  async function uploadToElement(params) {
    const { tabId, selector, backendNodeId, mode = 'auto', filename, mimeType = 'application/octet-stream', sha256, transfer } = params ?? {};
    const { capabilities } = await tabManager.assertTabAuthorized(tabId);
    if (!capabilities.allowFileTransfer) {
      const err = new Error('file transfer is disabled in extension settings');
      err.code = BridgeErrorCode.CAPABILITY_DISABLED;
      throw err;
    }

    const safeName = sanitizeDownloadFilename(filename);
    if (mode === 'download-fallback') {
      return downloadFallback({ filename: safeName, transfer });
    }

    const bytes = await resolveBytes(transfer, sha256);
    const base64 = uint8ArrayToBase64(bytes);

    // Resolve target node via CDP (internalTrustedHelper bypasses arbitrary eval toggle cleanly).
    let objectId = null;
    if (typeof backendNodeId === 'number') {
      const resolved = await debuggerDriver.sendCommand(
        tabId,
        'DOM.resolveNode',
        { backendNodeId },
        { internalTrustedHelper: true },
      );
      objectId = resolved?.object?.objectId ?? null;
    } else if (typeof selector === 'string' && selector.trim()) {
      const doc = await debuggerDriver.sendCommand(tabId, 'DOM.getDocument', { depth: 1 }, { internalTrustedHelper: true });
      const found = await debuggerDriver.sendCommand(
        tabId,
        'DOM.querySelector',
        { nodeId: doc.root.nodeId, selector },
        { internalTrustedHelper: true },
      );
      if (found?.nodeId) {
        const resolved = await debuggerDriver.sendCommand(
          tabId,
          'DOM.resolveNode',
          { nodeId: found.nodeId },
          { internalTrustedHelper: true },
        );
        objectId = resolved?.object?.objectId ?? null;
      }
    }

    if (!objectId) {
      const err = new Error('target upload element not found');
      err.code = BridgeErrorCode.INVALID_PARAMS;
      throw err;
    }

    const fn = `function(b64, name, mime, injectMode) {
      const bin = atob(b64);
      const arr = new Uint8Array(bin.length);
      for (let i = 0; i < bin.length; i++) arr[i] = bin.charCodeAt(i);
      const file = new File([arr], name, { type: mime, lastModified: Date.now() });
      const dt = new DataTransfer();
      dt.items.add(file);

      const isFileInput = this instanceof HTMLInputElement && this.type === 'file';
      const chosen = injectMode === 'auto' ? (isFileInput ? 'input' : 'drop') : injectMode;

      if (chosen === 'input') {
        const input = isFileInput ? this : this.querySelector('input[type="file"]');
        if (!input) {
          return { ok: false, reason: 'no file input element found' };
        }
        input.files = dt.files;
        input.dispatchEvent(new Event('input', { bubbles: true }));
        input.dispatchEvent(new Event('change', { bubbles: true }));
        return { ok: true, mode: 'input', count: input.files.length };
      }

      if (chosen === 'paste') {
        const ev = new ClipboardEvent('paste', { bubbles: true, cancelable: true, clipboardData: dt });
        this.dispatchEvent(ev);
        return { ok: true, mode: 'paste', count: 1 };
      }

      for (const type of ['dragenter', 'dragover', 'drop']) {
        const ev = new DragEvent(type, { bubbles: true, cancelable: true, dataTransfer: dt });
        this.dispatchEvent(ev);
      }
      return { ok: true, mode: 'drop', count: 1 };
    }`;

    const evalRes = await debuggerDriver.sendCommand(
      tabId,
      'Runtime.callFunctionOn',
      {
        objectId,
        functionDeclaration: fn,
        arguments: [{ value: base64 }, { value: safeName }, { value: mimeType }, { value: mode }],
        returnByValue: true,
      },
      { internalTrustedHelper: true },
    );

    const value = evalRes?.result?.value;
    if (!value?.ok) {
      const err = new Error(value?.reason || 'DataTransfer upload injection failed');
      err.code = BridgeErrorCode.CDP_ERROR;
      throw err;
    }

    await appendRecentTransfer(
      { direction: 'upload', filename: safeName, size: bytes.length, mode: value.mode, tabId },
      chromeApi.storage.session,
    );

    return {
      ok: true,
      tabId,
      filename: safeName,
      size: bytes.length,
      injectedMode: value.mode,
    };
  }

  /**
   * Fallback for oversized files or showOpenFilePicker(): download into user's Downloads/dsh-uploads/.
   */
  async function downloadFallback({ filename, transfer }) {
    const config = await getLocalConfig(chromeApi.storage.local);
    if (!config.capabilities.allowFileTransfer) {
      const err = new Error('file transfer is disabled in extension settings');
      err.code = BridgeErrorCode.CAPABILITY_DISABLED;
      throw err;
    }
    if (transfer?.kind !== 'http-ticket' || typeof transfer.url !== 'string' || typeof transfer.ticket !== 'string') {
      const err = new Error('downloadFallback requires an http-ticket transfer');
      err.code = BridgeErrorCode.INVALID_PARAMS;
      throw err;
    }
    const safeName = sanitizeDownloadFilename(filename);
    const downloadId = await chromeApi.downloads.download({
      url: transfer.url,
      filename: `dsh-uploads/${safeName}`,
      conflictAction: 'uniquify',
      headers: [
        { name: 'X-DSH-Bridge-Token', value: config.token },
        { name: 'X-DSH-Bridge-Ticket', value: transfer.ticket },
      ],
    });
    await appendRecentTransfer(
      { direction: 'download-fallback', filename: safeName, downloadId },
      chromeApi.storage.session,
    );
    return {
      ok: true,
      injectedMode: 'download-fallback',
      downloadId,
      suggestedLocalPath: `Downloads/dsh-uploads/${safeName}`,
    };
  }

  /**
   * Enable response-stage download interception on an authorized tab so HTTP attachments
   * are captured cleanly without requiring Chrome "Allow access to file URLs".
   */
  async function enableDownloadCapture(tabId) {
    const { capabilities } = await tabManager.assertTabAuthorized(tabId);
    if (!capabilities.allowFileTransfer) {
      return { enabled: false, reason: 'allowFileTransfer disabled' };
    }
    await debuggerDriver.sendCommand(
      tabId,
      'Fetch.enable',
      { patterns: [{ requestStage: 'Response' }] },
      { internalTrustedHelper: true },
    );
    return { enabled: true, tabId };
  }

  async function disableDownloadCapture(tabId) {
    await tabManager.assertTabAuthorized(tabId);
    await debuggerDriver.sendCommand(tabId, 'Fetch.disable', {}, { internalTrustedHelper: true }).catch(() => {});
    return { enabled: false, tabId };
  }

  /**
   * Inspect a Fetch.requestPaused event; if it is an attachment download on a managed tab,
   * capture its bytes and ship them to remote /workspace/default/downloads/.
   */
  async function handleFetchPaused(tabId, params, notifyRemote, requestRemote) {
    const { requestId, responseHeaders = [], request } = params ?? {};
    const dispHeader = responseHeaders.find((h) => String(h.name).toLowerCase() === 'content-disposition');
    const mimeHeader = responseHeaders.find((h) => String(h.name).toLowerCase() === 'content-type');
    const isAttachment = dispHeader && /attachment/i.test(String(dispHeader.value));

    try {
      if (isAttachment) {
        const config = await getLocalConfig(chromeApi.storage.local);
        if (config.capabilities.allowFileTransfer) {
          const bodyRes = await debuggerDriver.sendCommand(
            tabId,
            'Fetch.getResponseBody',
            { requestId },
            { internalTrustedHelper: true },
          );
          if (bodyRes && typeof bodyRes.body === 'string') {
            const bytes = bodyRes.base64Encoded
              ? base64ToUint8Array(bodyRes.body)
              : new TextEncoder().encode(bodyRes.body);
            const filename = parseFilenameFromDisposition(dispHeader?.value, request?.url);
            const mimeType = mimeHeader ? String(mimeHeader.value).split(';')[0].trim() : 'application/octet-stream';
            await shipCapturedBytesToRemote({
              tabId,
              filename,
              mimeType,
              bytes,
              sourceKind: 'http',
              notifyRemote,
              requestRemote,
            });
          }
        }
      }
    } finally {
      await debuggerDriver
        .sendCommand(tabId, 'Fetch.continueResponse', { requestId }, { internalTrustedHelper: true })
        .catch(() => {});
    }
  }

  /**
   * Capture a frontend-generated blob: URL download directly from inside the authorized tab.
   */
  async function captureBlobDownload(tabId, blobUrl, suggestedFilename, notifyRemote, requestRemote) {
    const { capabilities } = await tabManager.assertTabAuthorized(tabId);
    if (!capabilities.allowFileTransfer) return;
    if (typeof blobUrl !== 'string' || !blobUrl.startsWith('blob:')) return;

    const evalRes = await debuggerDriver.sendCommand(
      tabId,
      'Runtime.evaluate',
      {
        expression: `(async () => {
          const resp = await fetch(${JSON.stringify(blobUrl)});
          const buf = new Uint8Array(await resp.arrayBuffer());
          const mime = resp.headers.get('content-type') || 'application/octet-stream';
          let bin = '';
          const step = 0x8000;
          for (let i = 0; i < buf.length; i += step) {
            bin += String.fromCharCode(...buf.subarray(i, Math.min(i + step, buf.length)));
          }
          return { base64: btoa(bin), mime, size: buf.length };
        })()`,
        awaitPromise: true,
        returnByValue: true,
      },
      { internalTrustedHelper: true },
    );

    const val = evalRes?.result?.value;
    if (!val || typeof val.base64 !== 'string') return;
    const bytes = base64ToUint8Array(val.base64);
    await shipCapturedBytesToRemote({
      tabId,
      filename: sanitizeDownloadFilename(suggestedFilename || 'export.bin'),
      mimeType: val.mime || 'application/octet-stream',
      bytes,
      sourceKind: 'blob',
      notifyRemote,
      requestRemote,
    });
  }

  async function shipCapturedBytesToRemote({ tabId, filename, mimeType, bytes, sourceKind, notifyRemote, requestRemote }) {
    if (bytes.length > DEFAULT_MAX_FILE_BYTES) return;
    const sha256 = await sha256Hex(bytes);
    const transferId = `dl_${Date.now()}_${Math.random().toString(36).slice(2, 10)}`;

    let transfer;
    if (bytes.length <= WSS_INLINE_MAX_BYTES) {
      const total = Math.max(1, Math.ceil(bytes.length / WSS_CHUNK_BYTES));
      for (let i = 0; i < total; i += 1) {
        const slice = bytes.subarray(i * WSS_CHUNK_BYTES, Math.min((i + 1) * WSS_CHUNK_BYTES, bytes.length));
        await notifyRemote('file/chunk', {
          transferId,
          index: i,
          total,
          base64: uint8ArrayToBase64(slice),
        });
      }
      transfer = { kind: 'inline-chunks', transferId };
    } else {
      const config = await getLocalConfig(chromeApi.storage.local);
      const ticketRes = await requestRemote('file/requestUploadTicket', {
        filename,
        mimeType,
        size: bytes.length,
        sha256,
      });
      const baseUrl = deriveTransferBaseUrl(config.wsUrl);
      const putUrl = ticketRes.url || (baseUrl + encodeURIComponent(ticketRes.transferId));
      const putRes = await sendToOffscreen({
        type: 'OFFSCREEN_PUT_TRANSFER',
        url: putUrl,
        ticket: ticketRes.ticket,
        token: config.token,
        mimeType,
        base64: uint8ArrayToBase64(bytes),
      });
      if (!putRes?.ok) {
        throw new Error(putRes?.error || 'offscreen PUT transfer failed');
      }
      transfer = { kind: 'http-ticket', transferId: ticketRes.transferId };
    }

    await notifyRemote('file/capturedDownload', {
      tabId,
      downloadId: transferId,
      filename,
      mimeType,
      size: bytes.length,
      sha256,
      sourceKind,
      transfer,
    });

    await appendRecentTransfer(
      { direction: 'capture-to-remote', filename, size: bytes.length, sourceKind, tabId },
      chromeApi.storage.session,
    );
  }

  return {
    receiveChunk,
    uploadToElement,
    downloadFallback,
    enableDownloadCapture,
    disableDownloadCapture,
    handleFetchPaused,
    captureBlobDownload,
  };
}
