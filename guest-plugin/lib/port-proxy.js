/**
 * Container/guest-side TCP port discovery and loopback HTTP/WebSocket reverse proxy
 * for Harness Cloud App Port Preview inside DeepSeek Harness (`@deepseek-ai/dsh-cloud-guest`).
 */
import { execFile } from 'node:child_process';
import { readdirSync, readFileSync, readlinkSync } from 'node:fs';
import http from 'node:http';
import net from 'node:net';

export const DEFAULT_PORTS_PATH = '/_dsh_cloud/ports';
export const DEFAULT_PORT_PROXY_PREFIX = '/_dsh_cloud/port/';
export const DEFAULT_PORT_WS_PATH = '/_dsh_cloud/port-ws';
export const PREVIEW_PORT_HEADER = 'x-dsh-cloud-preview-port';
export const PREVIEW_PATH_HEADER = 'x-dsh-cloud-preview-path';
export const PREVIEW_ERROR_HEADER = 'x-harness-preview-error';

const DEFAULT_BLOCKED_PORTS = new Set([3080, 30141, 8799, 49983]);
const HOP_BY_HOP_HTTP_HEADERS = new Set([
    'connection',
    'keep-alive',
    'proxy-authenticate',
    'proxy-authorization',
    'te',
    'trailers',
    'transfer-encoding',
    'upgrade',
]);

export function parsePreviewPort(raw, extraBlockedPorts) {
    const s = String(raw ?? '').trim();
    if (!/^[1-9][0-9]{3,4}$/u.test(s))
        return null;
    const port = Number(s);
    if (!Number.isInteger(port) || port < 1024 || port > 65535)
        return null;
    if (DEFAULT_BLOCKED_PORTS.has(port))
        return null;
    if (extraBlockedPorts?.has(port))
        return null;
    return port;
}

export function parsePortProxyPath(rawUrl, extraBlockedPorts) {
    const urlStr = typeof rawUrl === 'string' ? rawUrl : '/';
    const qIdx = urlStr.indexOf('?');
    const pathname = qIdx >= 0 ? urlStr.slice(0, qIdx) : urlStr;
    const search = qIdx >= 0 ? urlStr.slice(qIdx) : '';
    if (!pathname.startsWith(DEFAULT_PORT_PROXY_PREFIX))
        return null;
    const rest = pathname.slice(DEFAULT_PORT_PROXY_PREFIX.length);
    const slash = rest.indexOf('/');
    const portStr = slash >= 0 ? rest.slice(0, slash) : rest;
    const port = parsePreviewPort(portStr, extraBlockedPorts);
    if (port === null) {
        return { port: null, forwardPath: '/' };
    }
    let sub = slash >= 0 ? rest.slice(slash) : '/';
    if (!sub.startsWith('/'))
        sub = '/' + sub;
    return { port, forwardPath: sub + search };
}

function parseHexIPv4(hexAddr) {
    if (hexAddr.length !== 8)
        return '';
    const bytes = [];
    for (let i = 6; i >= 0; i -= 2) {
        bytes.push(parseInt(hexAddr.slice(i, i + 2), 16));
    }
    return bytes.join('.');
}

function parseHexIPv6(hexAddr) {
    if (hexAddr.length !== 32)
        return '';
    if (hexAddr === '00000000000000000000000000000000')
        return '::';
    if (hexAddr === '00000000000000000000000001000000')
        return '::1';
    if (hexAddr.startsWith('0000000000000000FFFF0000') || hexAddr.startsWith('0000000000000000ffff0000')) {
        return parseHexIPv4(hexAddr.slice(24));
    }
    return '::';
}

function parseProcNetFile(filePath, isIPv6, outByPort, wantedInodes) {
    let content = '';
    try {
        content = readFileSync(filePath, 'utf8');
    }
    catch {
        return;
    }
    const lines = content.split('\n');
    for (let i = 1; i < lines.length; i++) {
        const cols = lines[i].trim().split(/\s+/u);
        if (cols.length < 10 || cols[3] !== '0A')
            continue;
        const local = cols[1];
        const colon = local.indexOf(':');
        if (colon < 0)
            continue;
        const port = parseInt(local.slice(colon + 1), 16);
        if (!Number.isInteger(port) || port < 1024 || port > 65535)
            continue;
        const addr = isIPv6 ? parseHexIPv6(local.slice(0, colon)) : parseHexIPv4(local.slice(0, colon));
        const inode = cols[9];
        if (!outByPort.has(port)) {
            outByPort.set(port, {
                port,
                address: addr || (isIPv6 ? '::' : '0.0.0.0'),
                inode,
                process: '',
                command: '',
            });
            if (inode && inode !== '0')
                wantedInodes.add(inode);
        }
    }
}

function enrichProcessNamesLinux(entriesByPort, wantedInodes) {
    if (wantedInodes.size === 0)
        return;
    const inodeToInfo = new Map();
    let pids;
    try {
        pids = readdirSync('/proc');
    }
    catch {
        return;
    }
    let scannedPids = 0;
    for (const name of pids) {
        if (!/^[0-9]+$/u.test(name))
            continue;
        if (++scannedPids > 512)
            break;
        let fds;
        try {
            fds = readdirSync(`/proc/${name}/fd`);
        }
        catch {
            continue;
        }
        let matchedInodes = null;
        const maxFds = Math.min(fds.length, 96);
        for (let i = 0; i < maxFds; i++) {
            let target;
            try {
                target = readlinkSync(`/proc/${name}/fd/${fds[i]}`);
            }
            catch {
                continue;
            }
            if (!target.startsWith('socket:[') || !target.endsWith(']'))
                continue;
            const inode = target.slice(8, -1);
            if (wantedInodes.has(inode) && !inodeToInfo.has(inode)) {
                if (!matchedInodes)
                    matchedInodes = [];
                matchedInodes.push(inode);
            }
        }
        if (!matchedInodes)
            continue;
        let comm = '';
        let cmdline = '';
        try {
            comm = readFileSync(`/proc/${name}/comm`, 'utf8').trim();
        }
        catch {
            // ignore
        }
        try {
            cmdline = readFileSync(`/proc/${name}/cmdline`, 'utf8')
                .replace(/\0+/gu, ' ')
                .trim()
                .slice(0, 120);
        }
        catch {
            // ignore
        }
        for (const inode of matchedInodes) {
            inodeToInfo.set(inode, { process: comm, command: cmdline });
        }
        if (inodeToInfo.size >= wantedInodes.size)
            break;
    }
    for (const entry of entriesByPort.values()) {
        const info = inodeToInfo.get(entry.inode);
        if (info) {
            entry.process = info.process;
            entry.command = info.command;
        }
    }
}

function discoverPortsViaLsof(extraBlockedPorts) {
    return new Promise((resolve) => {
        execFile('lsof', ['-nP', '-iTCP', '-sTCP:LISTEN', '-F', 'pcn'], { timeout: 1500, maxBuffer: 512 * 1024 }, (err, stdout) => {
            if (err || !stdout) {
                resolve([]);
                return;
            }
            const byPort = new Map();
            let curCmd = '';
            for (const line of String(stdout).split('\n')) {
                if (!line)
                    continue;
                const tag = line[0];
                const val = line.slice(1);
                if (tag === 'c') {
                    curCmd = val.trim();
                }
                else if (tag === 'n') {
                    const idx = val.lastIndexOf(':');
                    if (idx < 0)
                        continue;
                    const port = parsePreviewPort(val.slice(idx + 1), extraBlockedPorts);
                    if (port === null || byPort.has(port))
                        continue;
                    const addr = val.slice(0, idx).replace(/^\[|\]$/gu, '') || '127.0.0.1';
                    byPort.set(port, {
                        port,
                        address: addr === '*' ? '0.0.0.0' : addr,
                        process: curCmd,
                        command: curCmd,
                    });
                }
            }
            resolve(Array.from(byPort.values()).sort((a, b) => a.port - b.port));
        });
    });
}

export async function discoverListeningPorts(extraBlockedPorts) {
    if (process.platform === 'linux') {
        const byPort = new Map();
        const wantedInodes = new Set();
        parseProcNetFile('/proc/net/tcp', false, byPort, wantedInodes);
        parseProcNetFile('/proc/net/tcp6', true, byPort, wantedInodes);
        for (const port of Array.from(byPort.keys())) {
            if (parsePreviewPort(port, extraBlockedPorts) === null) {
                const removed = byPort.get(port);
                if (removed?.inode)
                    wantedInodes.delete(removed.inode);
                byPort.delete(port);
            }
        }
        enrichProcessNamesLinux(byPort, wantedInodes);
        return Array.from(byPort.values())
            .map(({ port, address, process: proc, command }) => ({ port, address, process: proc, command }))
            .sort((a, b) => a.port - b.port);
    }
    return discoverPortsViaLsof(extraBlockedPorts);
}

function sameHostOrigin(origin, host) {
    if (!origin || !host)
        return false;
    try {
        return new URL(origin).host.toLowerCase() === host.trim().toLowerCase();
    }
    catch {
        return false;
    }
}

function buildUpstreamHeaders(rawHeaders, targetPort, isUpgrade) {
    const out = {};
    const xfh = rawHeaders['x-forwarded-host'];
    const origHost = typeof xfh === 'string' && xfh.trim()
        ? xfh.trim()
        : (typeof rawHeaders.host === 'string' ? rawHeaders.host.trim() : '');
    const xfp = rawHeaders['x-forwarded-proto'];
    const forwardedProto = typeof xfp === 'string' && xfp.trim()
        ? xfp.split(',')[0].trim()
        : 'http';
    for (const [k, v] of Object.entries(rawHeaders)) {
        if (v === undefined)
            continue;
        const lower = k.toLowerCase();
        if (lower.startsWith('x-dsh-cloud-'))
            continue;
        if (!isUpgrade && HOP_BY_HOP_HTTP_HEADERS.has(lower))
            continue;
        out[lower] = v;
    }
    out.host = `localhost:${targetPort}`;
    if (origHost) {
        out['x-forwarded-host'] = origHost;
        out['x-forwarded-proto'] = forwardedProto;
    }
    if (typeof out.origin === 'string' && origHost && sameHostOrigin(out.origin, origHost)) {
        out.origin = `http://localhost:${targetPort}`;
    }
    return { headers: out, origHost, forwardedProto };
}

function rewriteLoopbackLocation(headers, targetPort, origHost, forwardedProto) {
    if (!origHost || typeof headers.location !== 'string')
        return headers;
    const loc = headers.location;
    const prefixes = [
        `http://127.0.0.1:${targetPort}`,
        `http://localhost:${targetPort}`,
        `http://[::1]:${targetPort}`,
    ];
    for (const pref of prefixes) {
        if (loc === pref || loc.startsWith(pref + '/') || loc.startsWith(pref + '?') || loc.startsWith(pref + '#')) {
            return {
                ...headers,
                location: `${forwardedProto}://${origHost}${loc.slice(pref.length) || '/'}`,
            };
        }
    }
    return headers;
}

export function proxyPortHttp(req, res, port, forwardPath, extraBlockedPorts) {
    const validPort = parsePreviewPort(port, extraBlockedPorts);
    if (validPort === null) {
        const body = JSON.stringify({ error: 'preview port is not allowed' });
        res.writeHead(400, {
            'content-type': 'application/json; charset=utf-8',
            'content-length': String(Buffer.byteLength(body)),
            'cache-control': 'no-store',
        });
        res.end(body);
        return;
    }
    const { headers, origHost, forwardedProto } = buildUpstreamHeaders(req.headers, validPort, false);
    const canRetryIPv6 = req.method === 'GET' || req.method === 'HEAD' || req.method === 'OPTIONS' || req.method === 'DELETE';
    const attemptRequest = (host, allowRetry) => {
        const upstreamReq = http.request({
            hostname: host,
            port: validPort,
            method: req.method,
            path: forwardPath || '/',
            headers,
            agent: false,
        }, (upstreamRes) => {
            upstreamRes.on('error', () => {
                if (!res.destroyed)
                    res.destroy();
            });
            const outHeaders = rewriteLoopbackLocation(upstreamRes.headers, validPort, origHost, forwardedProto);
            if (!res.destroyed && !res.headersSent) {
                res.writeHead(upstreamRes.statusCode || 502, outHeaders);
            }
            upstreamRes.pipe(res);
        });
        upstreamReq.setTimeout(120000, () => {
            upstreamReq.destroy(new Error('upstream preview timeout'));
        });
        upstreamReq.on('error', (err) => {
            if (allowRetry && err?.code === 'ECONNREFUSED') {
                attemptRequest('::1', false);
                return;
            }
            if (res.destroyed)
                return;
            if (!res.headersSent) {
                const isRefused = err?.code === 'ECONNREFUSED';
                const body = JSON.stringify({
                    error: isRefused
                        ? `no service listening on port ${validPort}`
                        : `upstream preview error: ${err instanceof Error ? err.message : String(err)}`,
                });
                const errHeaders = {
                    'content-type': 'application/json; charset=utf-8',
                    'content-length': String(Buffer.byteLength(body)),
                    'cache-control': 'no-store',
                };
                if (isRefused) {
                    errHeaders[PREVIEW_ERROR_HEADER] = 'upstream_refused';
                }
                res.writeHead(502, errHeaders);
                res.end(body);
            }
            else {
                res.end();
            }
        });
        if (canRetryIPv6) {
            upstreamReq.end();
        }
        else {
            req.on('error', () => upstreamReq.destroy());
            res.on('close', () => {
                if (!res.writableEnded)
                    upstreamReq.destroy();
            });
            req.pipe(upstreamReq);
        }
    };
    attemptRequest('127.0.0.1', canRetryIPv6);
}

export function proxyPortUpgrade(req, clientSocket, head, port, forwardPath, extraBlockedPorts) {
    const validPort = parsePreviewPort(port, extraBlockedPorts);
    if (validPort === null) {
        if (!clientSocket.destroyed) {
            clientSocket.write('HTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n');
            clientSocket.destroy();
        }
        return;
    }
    const { headers } = buildUpstreamHeaders(req.headers, validPort, true);
    const pathToSend = typeof forwardPath === 'string' && forwardPath.length > 0 ? forwardPath : '/';
    if (!pathToSend.startsWith('/') || /[\s\r\n\0]/u.test(pathToSend)) {
        if (!clientSocket.destroyed) {
            clientSocket.write('HTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n');
            clientSocket.destroy();
        }
        return;
    }
    const connectUpstream = (host, allowRetry) => {
        let connected = false;
        const upstreamSocket = net.createConnection({ host, port: validPort }, () => {
            if (clientSocket.destroyed) {
                upstreamSocket.destroy();
                return;
            }
            connected = true;
            const lines = [`${req.method || 'GET'} ${pathToSend} HTTP/${req.httpVersion || '1.1'}`];
            for (const [k, v] of Object.entries(headers)) {
                if (Array.isArray(v)) {
                    for (const item of v)
                        lines.push(`${k}: ${item}`);
                }
                else {
                    lines.push(`${k}: ${v}`);
                }
            }
            lines.push('', '');
            upstreamSocket.write(lines.join('\r\n'));
            if (head && head.length > 0) {
                upstreamSocket.write(head);
            }
            upstreamSocket.pipe(clientSocket);
            clientSocket.pipe(upstreamSocket);
        });
        const cleanup = () => {
            if (!clientSocket.destroyed)
                clientSocket.destroy();
            if (!upstreamSocket.destroyed)
                upstreamSocket.destroy();
        };
        upstreamSocket.on('error', (err) => {
            if (!connected && allowRetry && err?.code === 'ECONNREFUSED') {
                upstreamSocket.destroy();
                connectUpstream('::1', false);
                return;
            }
            if (!connected && !clientSocket.destroyed) {
                clientSocket.write('HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\n\r\n');
            }
            cleanup();
        });
        upstreamSocket.on('close', cleanup);
        clientSocket.on('error', cleanup);
        clientSocket.on('close', cleanup);
    };
    connectUpstream('127.0.0.1', true);
}
