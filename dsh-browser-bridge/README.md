# DSH Browser Bridge (`@deepseek-ai/dsh-browser-bridge`)

Connect authorized tabs in your real local Chrome browser (keeping your logged-in sessions, cookies, and intranet access) to either a **standalone `dsh --profile web`** instance or a **remote `harness-cloud` multi-tenant workspace** over an outbound WebSocket (`wss://`).

## Directory Layout

- `packages/protocol/` — `@deepseek-ai/dsh-browser-bridge-protocol`: canonical JSON-RPC 2.0 wire protocol, RFC 6455 subprotocol auth parsers, CDP capability classifier, pairing codec, and filename sanitizer.
- `extension/` — Zero-build Manifest V3 Chrome extension ready for **Load unpacked** directly in `chrome://extensions`.
- `plugin/` — Zero-runtime-dependency DSH Cordis plugin (`@deepseek-ai/dsh-browser-bridge`) with:
  - **Mode 1 (`native`, default)**: 16 native Cordis browser tools (`browser_tabs`, `browser_snapshot` with `@eN` refs & password redaction, `browser_click`, `browser_type`, `browser_screenshot`, `browser_console_logs`, `browser_network_requests`, `browser_upload_file`, `browser_downloads`, guarded `browser_evaluate` / `browser_cookies`).
  - **Mode 2 (`cdp-relay`)**: Loopback virtual Browser-level CDP multiplexer (`127.0.0.1:<port>`) mounting `@playwright/mcp` or `chrome-devtools-mcp` (`mode: attach`), including transparent cross-network `DOM.setFileInputFiles` bridging.
  - **Bidirectional File Transfer**: Remote `/workspace` → local webpage `DataTransfer` injection (+ `chrome.downloads` fallback) and local HTTP/`blob:` export capture → remote `/workspace/downloads/` (WSS chunking ≤4 MiB, 60s single-use HTTPS streaming ticket 4–100 MiB).
  - **Dual-Layer Security**: Extension hard toggles (`allowEval`, `allowCookies`, `allowFileTransfer` default OFF) + DSH `ctx.approval.request()` in-chat approval cards + dedicated blue `DSH` Chrome Tab Group isolation.
  - **DSH Web Client UI (`./client`)**: Connection status badge, one-click pairing, mode switcher, authorized tab list, and token rotation/revocation.

## Quick Start

1. **Install the Chrome Extension (No developer setup needed)**:
   - Open your DSH web UI (standalone `http://127.0.0.1:3080/` or `https://<your-cloud>/u/<tenant>/`), open the **Browser Bridge** panel, and click **「1. 点击下载 Chrome 扩展压缩包 (.zip)」** (served from `/_browser_bridge/admin/extension.zip`).
   - Unzip `dsh-browser-bridge-extension.zip`, open `chrome://extensions`, toggle **Developer mode**, click **Load unpacked**, and select the unzipped `dsh-browser-bridge-extension/` folder.
   - *(Developers with this repo cloned can also load `dsh-browser-bridge/extension/` directly.)*
2. **Pair with DSH**:
   - In the DSH **Browser Bridge** panel, click **开启一键配对 (60s)** or **复制配对码**.
   - Click the **DSH Browser Bridge** toolbar icon in Chrome → **从当前 DSH 页面一键配对** (or paste the pairing code).
3. **Authorize Tabs**:
   - Navigate to any site you want the Agent to help with and click **加入当前页** to place it in the blue **DSH** tab group.

## Running Tests

```bash
node dsh-browser-bridge/scripts/sync-shared.mjs --check
node --test dsh-browser-bridge/packages/protocol/tests/*.test.mjs
node --test dsh-browser-bridge/extension/tests/*.test.mjs
node --test dsh-browser-bridge/plugin/tests/*.test.mjs
go test -race ./internal/gateway/... ./internal/runtime/...
```
