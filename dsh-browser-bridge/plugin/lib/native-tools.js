/**
 * Mode 1 (`native`, default): registers 16 native DSH Cordis browser tools directly on `ctx.tools`.
 * Features:
 * - Accessibility snapshot with numbered @eN element refs and password redaction
 * - Real trusted input events via CDP (click, type, press_key, select, hover, scroll)
 * - Multimodal screenshots via ToolDefinition.projectContent
 * - Frontend debugging (Console logs, Network requests with header redaction, DOM inspection)
 * - Bidirectional file transfer (browser_upload_file & browser_downloads)
 * - Dual-layer guardrails (extension hard switches + DSH ctx.approval.request)
 * - Per-tab serialized execution & per-Session created-tab tracking
 */
import { BridgeErrorCode, isAllowedTabUrl } from './protocol.js';
import { buildAccessibilitySnapshot } from './ax-snapshot.js';

function getOptionalService(ctx, key) {
  if (!ctx) return undefined;
  if (typeof ctx.get === 'function') {
    const val = ctx.get(key);
    if (val !== undefined) return val;
  }
  return ctx[key];
}

function textOutput(value) {
  return typeof value === 'string' ? value : JSON.stringify(value, null, 2);
}

function makeTool(spec) {
  return {
    name: spec.name,
    description: spec.description,
    parameters: spec.parameters,
    output: {
      schema: { type: 'object', additionalProperties: true },
      render: (_args, value) => [{ type: 'text', text: textOutput(value) }],
    },
    ...(spec.projectContent ? { projectContent: spec.projectContent } : {}),
    execute: spec.execute,
  };
}

export function mountNativeBrowserTools({
  ctx,
  bridge,
  guard,
  fileTransfer,
  getPublicTransferBaseUrl = () => '',
}) {
  // Per-tab latest snapshot ref map: tabId -> Map<'@e1', { backendDOMNodeId, role, name }>
  const refMaps = new Map();
  // Track tabs opened by each sessionId so multi-Session UIs know ownership.
  const sessionTabs = new Map();

  function getSessionKey(exec) {
    return exec?.agent?.session?.id || exec?.agent?.id || 'default';
  }

  function resolveTabMeta(tabId) {
    return bridge.getTabs().find((t) => t.tabId === tabId) || null;
  }

  async function resolveElementCenter(tabId, { ref, selector }, signal) {
    let backendNodeId = null;
    let label = selector || ref || '';
    if (ref) {
      const refEntry = refMaps.get(tabId)?.get(ref);
      if (!refEntry) {
        const err = new Error(`Unknown element ref "${ref}" on tab ${tabId}. Run browser_snapshot first.`);
        err.code = BridgeErrorCode.INVALID_PARAMS;
        throw err;
      }
      backendNodeId = refEntry.backendDOMNodeId;
      label = refEntry.name || refEntry.role || ref;
    } else if (selector) {
      const doc = await bridge.request('cdp/send', { tabId, method: 'DOM.getDocument', params: { depth: 1 } }, { signal });
      const found = await bridge.request(
        'cdp/send',
        { tabId, method: 'DOM.querySelector', params: { nodeId: doc.root.nodeId, selector } },
        { signal },
      );
      if (!found?.nodeId) {
        const err = new Error(`Selector "${selector}" did not match any element on tab ${tabId}`);
        err.code = BridgeErrorCode.INVALID_PARAMS;
        throw err;
      }
      const desc = await bridge.request('cdp/send', { tabId, method: 'DOM.describeNode', params: { nodeId: found.nodeId } }, { signal });
      backendNodeId = desc?.node?.backendNodeId;
    } else {
      const err = new Error('Either "ref" (from browser_snapshot) or "selector" is required');
      err.code = BridgeErrorCode.INVALID_PARAMS;
      throw err;
    }

    await bridge
      .request('cdp/send', { tabId, method: 'DOM.scrollIntoViewIfNeeded', params: { backendNodeId } }, { signal })
      .catch(() => {});
    const box = await bridge.request('cdp/send', { tabId, method: 'DOM.getBoxModel', params: { backendNodeId } }, { signal });
    const quad = box?.model?.content || box?.model?.border;
    if (!Array.isArray(quad) || quad.length < 8) {
      const err = new Error(`Could not compute clickable coordinates for "${label}"`);
      err.code = BridgeErrorCode.CDP_ERROR;
      throw err;
    }
    const x = (quad[0] + quad[2] + quad[4] + quad[6]) / 4;
    const y = (quad[1] + quad[3] + quad[5] + quad[7]) / 4;
    return { x, y, backendNodeId, label };
  }

  const tools = [
    makeTool({
      name: 'browser_tabs',
      description: 'List connection status and all authorized browser tabs inside the user\'s DSH Chrome tab group.',
      parameters: { type: 'object', properties: {}, additionalProperties: false },
      async execute(_args, exec) {
        if (!bridge.isConnected()) {
          return { connected: false, tabs: [], message: 'Chrome extension not connected.' };
        }
        const res = await bridge.request('tab/list', {}, { signal: exec?.signal });
        const owned = sessionTabs.get(getSessionKey(exec)) || new Set();
        const tabs = (res?.tabs || []).map((t) => ({ ...t, ownedByCurrentSession: owned.has(t.tabId) }));
        return { connected: true, capabilities: bridge.getCapabilities(), tabs };
      },
    }),

    makeTool({
      name: 'browser_open_tab',
      description: 'Open a new HTTP(S) tab inside the user\'s DSH tab group.',
      parameters: {
        type: 'object',
        properties: {
          url: { type: 'string', description: 'HTTP or HTTPS URL to open.' },
          active: { type: 'boolean', description: 'Focus the new tab (default true).' },
        },
        required: ['url'],
        additionalProperties: false,
      },
      async execute(args, exec) {
        await guard.enforceTool({
          capabilities: bridge.getCapabilities(),
          risk: 'low',
          requiredCapability: 'allowNavigation',
          toolName: 'browser_open_tab',
          reason: `Open new tab at ${args.url}`,
          exec,
        });
        const check = isAllowedTabUrl(args.url, bridge.getCapabilities().blockedOriginPatterns);
        if (!check.allowed) {
          const err = new Error(`URL blocked: ${check.reason}`);
          err.code = BridgeErrorCode.FORBIDDEN;
          throw err;
        }
        const created = await bridge.request('tab/create', { url: check.url.toString(), active: args.active ?? true }, { signal: exec?.signal });
        const key = getSessionKey(exec);
        if (!sessionTabs.has(key)) sessionTabs.set(key, new Set());
        sessionTabs.get(key).add(created.tabId);
        return created;
      },
    }),

    makeTool({
      name: 'browser_close_tab',
      description: 'Close an authorized tab in the DSH tab group.',
      parameters: {
        type: 'object',
        properties: { tabId: { type: 'integer' } },
        required: ['tabId'],
        additionalProperties: false,
      },
      async execute(args, exec) {
        return bridge.withTabLock(args.tabId, async () => {
          refMaps.delete(args.tabId);
          return bridge.request('tab/close', { tabId: args.tabId }, { signal: exec?.signal });
        });
      },
    }),

    makeTool({
      name: 'browser_navigate',
      description: 'Navigate an authorized tab to an HTTP(S) URL, or go back/forward/reload.',
      parameters: {
        type: 'object',
        properties: {
          tabId: { type: 'integer' },
          url: { type: 'string', description: 'Target HTTP(S) URL.' },
          action: { type: 'string', enum: ['goto', 'reload', 'back', 'forward'] },
        },
        required: ['tabId'],
        additionalProperties: false,
      },
      async execute(args, exec) {
        const action = args.action || 'goto';
        await guard.enforceTool({
          capabilities: bridge.getCapabilities(),
          risk: 'low',
          requiredCapability: 'allowNavigation',
          toolName: 'browser_navigate',
          reason: `Navigate tab ${args.tabId} (${action} ${args.url || ''})`,
          exec,
        });
        return bridge.withTabLock(args.tabId, async () => {
          if (action === 'reload') {
            await bridge.request('cdp/send', { tabId: args.tabId, method: 'Page.reload', params: {} }, { signal: exec?.signal });
            return { ok: true, tabId: args.tabId, action: 'reload' };
          }
          if (action === 'back' || action === 'forward') {
            const hist = await bridge.request('cdp/send', { tabId: args.tabId, method: 'Page.getNavigationHistory', params: {} }, { signal: exec?.signal });
            const delta = action === 'back' ? -1 : 1;
            const entry = hist?.entries?.[hist.currentIndex + delta];
            if (!entry) return { ok: false, reason: `No ${action} history entry` };
            await bridge.request('cdp/send', { tabId: args.tabId, method: 'Page.navigateToHistoryEntry', params: { entryId: entry.id } }, { signal: exec?.signal });
            return { ok: true, tabId: args.tabId, url: entry.url };
          }
          const check = isAllowedTabUrl(args.url, bridge.getCapabilities().blockedOriginPatterns);
          if (!check.allowed) {
            const err = new Error(`URL blocked: ${check.reason}`);
            err.code = BridgeErrorCode.FORBIDDEN;
            throw err;
          }
          const nav = await bridge.request(
            'cdp/send',
            { tabId: args.tabId, method: 'Page.navigate', params: { url: check.url.toString() } },
            { signal: exec?.signal },
          );
          refMaps.delete(args.tabId);
          return { ok: true, tabId: args.tabId, url: check.url.toString(), frameId: nav?.frameId };
        });
      },
    }),

    makeTool({
      name: 'browser_snapshot',
      description: 'Capture a compact accessibility tree of an authorized tab with numbered interactive element refs (@e1, @e2...). Password values are always redacted.',
      parameters: {
        type: 'object',
        properties: {
          tabId: { type: 'integer' },
          maxLines: { type: 'integer', description: 'Maximum output lines (20-1000, default 400).' },
        },
        required: ['tabId'],
        additionalProperties: false,
      },
      async execute(args, exec) {
        return bridge.withTabLock(args.tabId, async () => {
          const ax = await bridge.request('cdp/send', { tabId: args.tabId, method: 'Accessibility.getFullAXTree', params: {} }, { signal: exec?.signal });
          const maxLines = Math.min(1000, Math.max(20, Number(args.maxLines ?? 400) || 400));
          const { snapshot, refs, truncated } = buildAccessibilitySnapshot(ax?.nodes, { maxLines });
          refMaps.set(args.tabId, refs);
          const tab = resolveTabMeta(args.tabId);
          return {
            tabId: args.tabId,
            title: tab?.title || '',
            url: tab?.url || '',
            refCount: refs.size,
            truncated,
            snapshot,
          };
        });
      },
    }),

    makeTool({
      name: 'browser_click',
      description: 'Click an element on an authorized tab by @eN ref (from browser_snapshot) or CSS selector using real trusted CDP mouse events.',
      parameters: {
        type: 'object',
        properties: {
          tabId: { type: 'integer' },
          ref: { type: 'string' },
          selector: { type: 'string' },
          button: { type: 'string', enum: ['left', 'right', 'middle'] },
          clickCount: { type: 'integer', description: 'Click count (1-3, default 1).' },
        },
        required: ['tabId'],
        additionalProperties: false,
      },
      async execute(args, exec) {
        return bridge.withTabLock(args.tabId, async () => {
          const target = await resolveElementCenter(args.tabId, args, exec?.signal);
          const tab = resolveTabMeta(args.tabId);
          const sens = guard.isSensitiveInteraction({ label: target.label, url: tab?.url || '' });
          await guard.enforceTool({
            capabilities: bridge.getCapabilities(),
            risk: sens.sensitive ? 'medium' : 'low',
            requiredCapability: 'allowInteraction',
            toolName: 'browser_click',
            reason: sens.sensitive
              ? `Click "${target.label}" on ${tab?.url || `tab ${args.tabId}`} (${sens.reason})`
              : `Click "${target.label}"`,
            exec,
          });
          const button = args.button || 'left';
          const clickCount = Math.min(3, Math.max(1, Number(args.clickCount || 1) || 1));
          await bridge.request('cdp/send', { tabId: args.tabId, method: 'Input.dispatchMouseEvent', params: { type: 'mouseMoved', x: target.x, y: target.y } }, { signal: exec?.signal });
          await bridge.request('cdp/send', { tabId: args.tabId, method: 'Input.dispatchMouseEvent', params: { type: 'mousePressed', x: target.x, y: target.y, button, clickCount } }, { signal: exec?.signal });
          await bridge.request('cdp/send', { tabId: args.tabId, method: 'Input.dispatchMouseEvent', params: { type: 'mouseReleased', x: target.x, y: target.y, button, clickCount } }, { signal: exec?.signal });
          return { ok: true, tabId: args.tabId, clicked: target.label, x: Math.round(target.x), y: Math.round(target.y) };
        });
      },
    }),

    makeTool({
      name: 'browser_type',
      description: 'Focus an input element by @eN ref or CSS selector and type text via trusted CDP input.',
      parameters: {
        type: 'object',
        properties: {
          tabId: { type: 'integer' },
          ref: { type: 'string' },
          selector: { type: 'string' },
          text: { type: 'string' },
          submit: { type: 'boolean', description: 'Press Enter after typing.' },
        },
        required: ['tabId', 'text'],
        additionalProperties: false,
      },
      async execute(args, exec) {
        return bridge.withTabLock(args.tabId, async () => {
          const target = await resolveElementCenter(args.tabId, args, exec?.signal);
          const tab = resolveTabMeta(args.tabId);
          const sens = guard.isSensitiveInteraction({ label: target.label, url: tab?.url || '' });
          await guard.enforceTool({
            capabilities: bridge.getCapabilities(),
            risk: sens.sensitive || args.submit ? 'medium' : 'low',
            requiredCapability: 'allowInteraction',
            toolName: 'browser_type',
            reason: `Type text into "${target.label}" on ${tab?.url || `tab ${args.tabId}`}${args.submit ? ' and submit' : ''}`,
            exec,
          });
          await bridge.request('cdp/send', { tabId: args.tabId, method: 'DOM.focus', params: { backendNodeId: target.backendNodeId } }, { signal: exec?.signal });
          await bridge.request('cdp/send', { tabId: args.tabId, method: 'Input.insertText', params: { text: args.text } }, { signal: exec?.signal });
          if (args.submit) {
            await bridge.request('cdp/send', { tabId: args.tabId, method: 'Input.dispatchKeyEvent', params: { type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13 } }, { signal: exec?.signal });
            await bridge.request('cdp/send', { tabId: args.tabId, method: 'Input.dispatchKeyEvent', params: { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13 } }, { signal: exec?.signal });
          }
          return { ok: true, tabId: args.tabId, target: target.label, length: args.text.length, submitted: Boolean(args.submit) };
        });
      },
    }),

    makeTool({
      name: 'browser_press_key',
      description: 'Send a keyboard key press (e.g. Enter, Escape, Tab, ArrowDown) to an authorized tab.',
      parameters: {
        type: 'object',
        properties: {
          tabId: { type: 'integer' },
          key: { type: 'string' },
        },
        required: ['tabId', 'key'],
        additionalProperties: false,
      },
      async execute(args, exec) {
        await guard.enforceTool({
          capabilities: bridge.getCapabilities(),
          risk: 'low',
          requiredCapability: 'allowInteraction',
          toolName: 'browser_press_key',
          reason: `Press key ${args.key}`,
          exec,
        });
        return bridge.withTabLock(args.tabId, async () => {
          await bridge.request('cdp/send', { tabId: args.tabId, method: 'Input.dispatchKeyEvent', params: { type: 'keyDown', key: args.key } }, { signal: exec?.signal });
          await bridge.request('cdp/send', { tabId: args.tabId, method: 'Input.dispatchKeyEvent', params: { type: 'keyUp', key: args.key } }, { signal: exec?.signal });
          return { ok: true, tabId: args.tabId, key: args.key };
        });
      },
    }),

    makeTool({
      name: 'browser_hover',
      description: 'Hover the mouse pointer over an element by @eN ref or CSS selector.',
      parameters: {
        type: 'object',
        properties: {
          tabId: { type: 'integer' },
          ref: { type: 'string' },
          selector: { type: 'string' },
        },
        required: ['tabId'],
        additionalProperties: false,
      },
      async execute(args, exec) {
        await guard.enforceTool({
          capabilities: bridge.getCapabilities(),
          risk: 'low',
          requiredCapability: 'allowInteraction',
          toolName: 'browser_hover',
          reason: 'Hover element',
          exec,
        });
        return bridge.withTabLock(args.tabId, async () => {
          const target = await resolveElementCenter(args.tabId, args, exec?.signal);
          await bridge.request('cdp/send', { tabId: args.tabId, method: 'Input.dispatchMouseEvent', params: { type: 'mouseMoved', x: target.x, y: target.y } }, { signal: exec?.signal });
          return { ok: true, tabId: args.tabId, hovered: target.label };
        });
      },
    }),

    makeTool({
      name: 'browser_scroll',
      description: 'Scroll the viewport of an authorized tab by deltaX / deltaY pixels.',
      parameters: {
        type: 'object',
        properties: {
          tabId: { type: 'integer' },
          deltaX: { type: 'number' },
          deltaY: { type: 'number' },
        },
        required: ['tabId'],
        additionalProperties: false,
      },
      async execute(args, exec) {
        await guard.enforceTool({
          capabilities: bridge.getCapabilities(),
          risk: 'low',
          requiredCapability: 'allowInteraction',
          toolName: 'browser_scroll',
          reason: 'Scroll page',
          exec,
        });
        return bridge.withTabLock(args.tabId, async () => {
          await bridge.request(
            'cdp/send',
            {
              tabId: args.tabId,
              method: 'Input.dispatchMouseEvent',
              params: { type: 'mouseWheel', x: 200, y: 200, deltaX: args.deltaX ?? 0, deltaY: args.deltaY ?? 600 },
            },
            { signal: exec?.signal },
          );
          return { ok: true, tabId: args.tabId, deltaX: args.deltaX ?? 0, deltaY: args.deltaY ?? 600 };
        });
      },
    }),

    makeTool({
      name: 'browser_wait_for',
      description: 'Wait for a short delay or until an authorized tab is responsive.',
      parameters: {
        type: 'object',
        properties: {
          tabId: { type: 'integer' },
          ms: { type: 'integer', description: 'Delay in milliseconds (50-15000, default 1000).' },
        },
        required: ['tabId'],
        additionalProperties: false,
      },
      async execute(args, exec) {
        const delay = Math.min(15_000, Math.max(50, args.ms ?? 1000));
        await new Promise((resolve, reject) => {
          const t = setTimeout(resolve, delay);
          if (exec?.signal) {
            exec.signal.addEventListener('abort', () => { clearTimeout(t); reject(new Error('aborted')); }, { once: true });
          }
        });
        return { ok: true, tabId: args.tabId, waitedMs: delay };
      },
    }),

    makeTool({
      name: 'browser_screenshot',
      description: 'Capture a PNG/JPEG screenshot of an authorized tab (viewport or full page) as a multimodal image.',
      parameters: {
        type: 'object',
        properties: {
          tabId: { type: 'integer' },
          fullPage: { type: 'boolean' },
          format: { type: 'string', enum: ['png', 'jpeg'] },
        },
        required: ['tabId'],
        additionalProperties: false,
      },
      projectContent(_exec, result) {
        if (result?.isError) return undefined;
        const v = result?.value;
        const att = v?.attachment;
        if (!att || typeof att.attachmentId !== 'string' || !att.attachmentId) return undefined;
        return [
          {
            type: 'text',
            text: JSON.stringify({
              tabId: v.tabId,
              format: v.format,
              mediaType: att.mediaType,
              byteLength: v.byteLength,
              attachmentId: att.attachmentId,
              ...(typeof att.width === 'number' ? { width: att.width } : {}),
              ...(typeof att.height === 'number' ? { height: att.height } : {}),
            }),
          },
          { type: 'image', attachment: att },
        ];
      },
      async execute(args, exec) {
        await guard.enforceTool({
          capabilities: bridge.getCapabilities(),
          risk: 'low',
          requiredCapability: 'allowDebugRead',
          toolName: 'browser_screenshot',
          reason: 'Capture screenshot',
          exec,
        });
        return bridge.withTabLock(args.tabId, async () => {
          const format = args.format === 'jpeg' ? 'jpeg' : 'png';
          const mediaType = format === 'jpeg' ? 'image/jpeg' : 'image/png';
          const res = await bridge.request(
            'cdp/send',
            {
              tabId: args.tabId,
              method: 'Page.captureScreenshot',
              params: { format, captureBeyondViewport: Boolean(args.fullPage) },
            },
            { signal: exec?.signal },
          );
          const data = typeof res?.data === 'string' ? res.data : '';
          const bytes = Buffer.from(data, 'base64');
          const attachments = getOptionalService(ctx, 'attachments');
          if (attachments && typeof attachments.saveImage === 'function' && bytes.length > 0) {
            try {
              const ref = await attachments.saveImage({
                data: bytes,
                mediaType,
                name: `browser-tab-${args.tabId}.${format === 'jpeg' ? 'jpg' : 'png'}`,
              });
              const attachment = {
                attachmentId: ref.attachmentId,
                mediaType: ref.mediaType,
                bytes: ref.bytes,
                width: ref.width,
                height: ref.height,
                ...(ref.name !== undefined ? { name: ref.name } : {}),
                ...(ref.originalDimensions !== undefined ? { originalDimensions: { ...ref.originalDimensions } } : {}),
              };
              return {
                ok: true,
                tabId: args.tabId,
                format,
                mediaType,
                byteLength: bytes.length,
                attachment,
              };
            } catch (err) {
              return {
                ok: true,
                tabId: args.tabId,
                format,
                mediaType,
                byteLength: bytes.length,
                warning: `Screenshot captured (${bytes.length} bytes), but attachment storage rejected it: ${err?.message || String(err)}`,
              };
            }
          }
          return {
            ok: true,
            tabId: args.tabId,
            format,
            mediaType,
            byteLength: bytes.length,
            note: 'Screenshot captured; host attachments service is unavailable so only metadata was returned.',
          };
        });
      },
    }),

    makeTool({
      name: 'browser_console_logs',
      description: 'Read buffered browser Console messages (log/warn/error) from an authorized tab.',
      parameters: {
        type: 'object',
        properties: {
          tabId: { type: 'integer' },
          level: { type: 'string', enum: ['log', 'info', 'warning', 'error', 'debug'] },
          limit: { type: 'integer', description: 'Maximum entries to return (1-200, default 100).' },
          clear: { type: 'boolean' },
        },
        required: ['tabId'],
        additionalProperties: false,
      },
      async execute(args, exec) {
        await guard.enforceTool({
          capabilities: bridge.getCapabilities(),
          risk: 'low',
          requiredCapability: 'allowDebugRead',
          toolName: 'browser_console_logs',
          reason: 'Read console logs',
          exec,
        });
        return {
          tabId: args.tabId,
          entries: bridge.getConsoleLogs(args.tabId, args),
        };
      },
    }),

    makeTool({
      name: 'browser_network_requests',
      description: 'Read buffered HTTP/XHR/Fetch network requests from an authorized tab (Authorization and Cookie headers are redacted by default).',
      parameters: {
        type: 'object',
        properties: {
          tabId: { type: 'integer' },
          limit: { type: 'integer', description: 'Maximum requests to return (1-200, default 100).' },
          clear: { type: 'boolean' },
          requestId: { type: 'string', description: 'Optional requestId to fetch response body via Network.getResponseBody.' },
        },
        required: ['tabId'],
        additionalProperties: false,
      },
      async execute(args, exec) {
        await guard.enforceTool({
          capabilities: bridge.getCapabilities(),
          risk: 'low',
          requiredCapability: 'allowDebugRead',
          toolName: 'browser_network_requests',
          reason: 'Inspect network requests',
          exec,
        });
        if (args.requestId) {
          const bodyRes = await bridge.request(
            'cdp/send',
            { tabId: args.tabId, method: 'Network.getResponseBody', params: { requestId: args.requestId } },
            { signal: exec?.signal },
          );
          const rawBody = String(bodyRes?.body || '');
          return {
            tabId: args.tabId,
            requestId: args.requestId,
            base64Encoded: Boolean(bodyRes?.base64Encoded),
            truncated: rawBody.length > 32_768,
            body: rawBody.slice(0, 32_768),
          };
        }
        return {
          tabId: args.tabId,
          requests: bridge.getNetworkRequests(args.tabId, {
            limit: args.limit,
            clear: args.clear,
            includeSensitiveHeaders: false,
          }),
        };
      },
    }),

    makeTool({
      name: 'browser_dom_inspect',
      description: 'Inspect outerHTML snippet and box dimensions of an element by @eN ref or CSS selector.',
      parameters: {
        type: 'object',
        properties: {
          tabId: { type: 'integer' },
          ref: { type: 'string' },
          selector: { type: 'string' },
        },
        required: ['tabId'],
        additionalProperties: false,
      },
      async execute(args, exec) {
        await guard.enforceTool({
          capabilities: bridge.getCapabilities(),
          risk: 'low',
          requiredCapability: 'allowDebugRead',
          toolName: 'browser_dom_inspect',
          reason: 'Inspect DOM element',
          exec,
        });
        return bridge.withTabLock(args.tabId, async () => {
          const target = await resolveElementCenter(args.tabId, args, exec?.signal);
          const html = await bridge.request(
            'cdp/send',
            { tabId: args.tabId, method: 'DOM.getOuterHTML', params: { backendNodeId: target.backendNodeId } },
            { signal: exec?.signal },
          );
          const snippet = String(html?.outerHTML || '');
          return {
            tabId: args.tabId,
            label: target.label,
            x: Math.round(target.x),
            y: Math.round(target.y),
            truncated: snippet.length > 8192,
            outerHTML: snippet.slice(0, 8192),
          };
        });
      },
    }),

    makeTool({
      name: 'browser_upload_file',
      description: 'Transfer a file from remote /workspace and inject it into a local webpage <input type="file">, Dropzone, or paste target (requires allowFileTransfer + user approval).',
      parameters: {
        type: 'object',
        properties: {
          tabId: { type: 'integer' },
          workspacePath: { type: 'string', description: 'Path inside /workspace to upload.' },
          ref: { type: 'string', description: 'Element ref from browser_snapshot.' },
          selector: { type: 'string', description: 'CSS selector for input[type=file] or drop zone.' },
          mode: { type: 'string', enum: ['auto', 'input', 'drop', 'paste', 'download-fallback'] },
        },
        required: ['tabId', 'workspacePath'],
        additionalProperties: false,
      },
      async execute(args, exec) {
        const mode = args.mode || 'auto';
        const tab = resolveTabMeta(args.tabId);
        // Validate workspace containment and size metadata BEFORE prompting or reading file bytes.
        const meta = fileTransfer.resolveWorkspaceFile(args.workspacePath);

        await guard.enforceTool({
          capabilities: bridge.getCapabilities(),
          risk: 'high',
          requiredCapability: 'allowFileTransfer',
          toolName: 'browser_upload_file',
          reason: `Upload workspace file "${meta.filename}" (${meta.size} bytes) to ${tab?.url || `tab ${args.tabId}`}`,
          exec,
        });

        const prepared = fileTransfer.prepareRemoteToLocal(args.workspacePath, {
          forceHttpTicket: mode === 'download-fallback',
          publicTransferBaseUrl: getPublicTransferBaseUrl(),
        });

        return bridge.withTabLock(args.tabId, async () => {
          for (const chunk of prepared.chunks) {
            await bridge.request('file/chunk', chunk, { signal: exec?.signal });
          }

          let backendNodeId;
          if (args.ref) {
            backendNodeId = refMaps.get(args.tabId)?.get(args.ref)?.backendDOMNodeId;
          }

          return bridge.request(
            'file/uploadToElement',
            {
              tabId: args.tabId,
              backendNodeId,
              selector: args.selector,
              mode,
              filename: prepared.meta.filename,
              mimeType: prepared.meta.mimeType,
              size: prepared.meta.size,
              sha256: prepared.sha256,
              transfer: prepared.transfer,
            },
            { signal: exec?.signal, timeoutMs: 60_000 },
          );
        });
      },
    }),

    makeTool({
      name: 'browser_downloads',
      description: 'Enable/disable download capture on an authorized tab or list local webpage exports already captured into /workspace/downloads/.',
      parameters: {
        type: 'object',
        properties: {
          action: { type: 'string', enum: ['list', 'enable_capture', 'disable_capture'] },
          tabId: { type: 'integer' },
        },
        required: ['action'],
        additionalProperties: false,
      },
      async execute(args, exec) {
        if (args.action === 'enable_capture') {
          await guard.enforceTool({
            capabilities: bridge.getCapabilities(),
            risk: 'low',
            requiredCapability: 'allowFileTransfer',
            toolName: 'browser_downloads',
            reason: `Enable download capture on tab ${args.tabId}`,
            exec,
          });
          return bridge.request('file/enableDownloadCapture', { tabId: args.tabId }, { signal: exec?.signal });
        }
        if (args.action === 'disable_capture') {
          return bridge.request('file/disableDownloadCapture', { tabId: args.tabId }, { signal: exec?.signal });
        }
        return {
          downloads: fileTransfer.listCapturedDownloads(args.tabId),
        };
      },
    }),

    makeTool({
      name: 'browser_evaluate',
      description: 'Execute a JavaScript expression inside an authorized tab (HIGH RISK: requires allowEval in extension AND user approval).',
      parameters: {
        type: 'object',
        properties: {
          tabId: { type: 'integer' },
          expression: { type: 'string' },
          awaitPromise: { type: 'boolean' },
        },
        required: ['tabId', 'expression'],
        additionalProperties: false,
      },
      async execute(args, exec) {
        const tab = resolveTabMeta(args.tabId);
        await guard.enforceTool({
          capabilities: bridge.getCapabilities(),
          risk: 'high',
          requiredCapability: 'allowEval',
          toolName: 'browser_evaluate',
          reason: `Execute JavaScript on ${tab?.url || `tab ${args.tabId}`}: ${String(args.expression).slice(0, 120)}`,
          exec,
        });
        return bridge.withTabLock(args.tabId, async () => {
          const res = await bridge.request(
            'cdp/send',
            {
              tabId: args.tabId,
              method: 'Runtime.evaluate',
              params: { expression: args.expression, awaitPromise: Boolean(args.awaitPromise), returnByValue: true },
            },
            { signal: exec?.signal },
          );
          return { ok: true, tabId: args.tabId, result: res?.result?.value, exception: res?.exceptionDetails?.text };
        });
      },
    }),

    makeTool({
      name: 'browser_cookies',
      description: 'Read cookies for an authorized tab origin (HIGH RISK: requires allowCookies in extension AND user approval).',
      parameters: {
        type: 'object',
        properties: { tabId: { type: 'integer' } },
        required: ['tabId'],
        additionalProperties: false,
      },
      async execute(args, exec) {
        const tab = resolveTabMeta(args.tabId);
        await guard.enforceTool({
          capabilities: bridge.getCapabilities(),
          risk: 'high',
          requiredCapability: 'allowCookies',
          toolName: 'browser_cookies',
          reason: `Read cookies on ${tab?.url || `tab ${args.tabId}`}`,
          exec,
        });
        return bridge.withTabLock(args.tabId, async () => {
          const urls = tab?.url ? [tab.url] : undefined;
          const res = await bridge.request('cdp/send', { tabId: args.tabId, method: 'Network.getCookies', params: urls ? { urls } : {} }, { signal: exec?.signal });
          return { tabId: args.tabId, cookies: res?.cookies || [] };
        });
      },
    }),
  ];

  const toolsSvc = getOptionalService(ctx, 'tools');
  const disposers = [];
  for (const tool of tools) {
    if (toolsSvc?.register) {
      const dispose = toolsSvc.register(tool);
      if (typeof dispose === 'function') disposers.push(dispose);
    }
  }

  return {
    tools,
    dispose() {
      for (const d of disposers.splice(0)) {
        try { d(); } catch { /* ignore */ }
      }
      refMaps.clear();
      sessionTabs.clear();
    },
  };
}
