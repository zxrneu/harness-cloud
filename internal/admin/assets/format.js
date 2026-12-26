export const MIB = 1024 * 1024;
export const GIB = 1024 * 1024 * 1024;
const rtf = typeof Intl !== 'undefined' && typeof Intl.RelativeTimeFormat === 'function'
    ? new Intl.RelativeTimeFormat('zh-CN', { numeric: 'auto' })
    : null;
export function esc(value) {
    return String(value ?? '').replace(/[&<>"']/g, (c) => {
        switch (c) {
            case '&':
                return '&amp;';
            case '<':
                return '&lt;';
            case '>':
                return '&gt;';
            case '"':
                return '&quot;';
            default:
                return '&#39;';
        }
    });
}
export function errorMessage(err) {
    return err instanceof Error ? err.message : String(err);
}
// Duration & unit helpers
export function parseGoDurationToSeconds(str) {
    if (!str)
        return null;
    const s = String(str).trim();
    const single = s.match(/^(\d+(?:\.\d+)?)(h|m|s|ms)$/);
    if (single) {
        const n = parseFloat(single[1]);
        if (single[2] === 'h')
            return n * 3600;
        if (single[2] === 'm')
            return n * 60;
        if (single[2] === 's')
            return n;
        if (single[2] === 'ms')
            return n / 1000;
    }
    let total = 0;
    let matched = false;
    const rest = s.replace(/(\d+(?:\.\d+)?)(h|m|s)/g, (_m, num, unit) => {
        matched = true;
        const v = parseFloat(num);
        if (unit === 'h')
            total += v * 3600;
        else if (unit === 'm')
            total += v * 60;
        else if (unit === 's')
            total += v;
        return '';
    });
    return matched && rest === '' ? total : null;
}
export function splitDurationDisplay(str) {
    const sec = parseGoDurationToSeconds(str);
    if (sec === null || sec <= 0)
        return { num: 15, unit: 's' };
    if (sec >= 3600 && sec % 3600 === 0)
        return { num: sec / 3600, unit: 'h' };
    if (sec >= 60 && sec % 60 === 0)
        return { num: sec / 60, unit: 'm' };
    return { num: Math.round(sec), unit: 's' };
}
export function formatDurationCanonical(num, unit) {
    const n = Number(num);
    if (!Number.isFinite(n) || n <= 0)
        return '';
    const totalSec = unit === 'h' ? Math.round(n * 3600) : unit === 'm' ? Math.round(n * 60) : Math.round(n);
    if (totalSec <= 0)
        return '';
    if (totalSec % 3600 === 0)
        return `${totalSec / 3600}h`;
    if (totalSec % 60 === 0)
        return `${totalSec / 60}m`;
    return `${totalSec}s`;
}
export function splitBytesDisplay(bytes, preferredUnit) {
    const b = Number(bytes);
    if (!Number.isFinite(b) || b <= 0)
        return { num: 0, unit: preferredUnit ?? 'GiB' };
    if (b >= GIB && b % GIB === 0)
        return { num: b / GIB, unit: 'GiB' };
    if (b >= MIB && b % MIB === 0)
        return { num: b / MIB, unit: 'MiB' };
    if (b >= GIB)
        return { num: Number((b / GIB).toFixed(2)), unit: 'GiB' };
    return { num: Number((b / MIB).toFixed(1)), unit: 'MiB' };
}
export function formatBytesHuman(bytes) {
    const b = Number(bytes) || 0;
    if (b === 0)
        return '0（不限制）';
    if (b >= GIB && b % GIB === 0)
        return `${b / GIB} GiB`;
    if (b >= MIB && b % MIB === 0)
        return `${b / MIB} MiB`;
    if (b >= GIB)
        return `${(b / GIB).toFixed(2)} GiB`;
    return `${(b / MIB).toFixed(1)} MiB`;
}
export function formatBytesCompact(bytes) {
    if (!Number.isFinite(bytes) || bytes <= 0)
        return '0 B';
    if (bytes >= GIB)
        return `${(bytes / GIB).toFixed(bytes % GIB === 0 ? 0 : 2)} GiB`;
    if (bytes >= MIB)
        return `${(bytes / MIB).toFixed(bytes % MIB === 0 ? 0 : 1)} MiB`;
    if (bytes >= 1024)
        return `${(bytes / 1024).toFixed(1)} KiB`;
    return `${Math.round(bytes)} B`;
}
export function formatNodeHeapReadout(memoryBytes, percent) {
    if (!Number.isInteger(percent) || (percent !== 0 && (percent < 10 || percent > 90))) {
        return '无效百分比（需为 0 或 10–90）';
    }
    if (percent === 0) {
        return '自动（不注入 --max-old-space-size）';
    }
    if (!Number.isFinite(memoryBytes) || memoryBytes <= 0) {
        return `${percent}%`;
    }
    const memMB = Math.floor(memoryBytes / MIB);
    let mb = Math.floor((memMB * percent) / 100);
    if (mb < 256)
        mb = memMB >= 256 ? 256 : memMB;
    if (mb > memMB)
        mb = memMB;
    return `≈ --max-old-space-size=${mb} MiB`;
}
export function formatTokensCompact(n) {
    if (!Number.isFinite(n) || n <= 0)
        return '0';
    if (n >= 1000000000)
        return `${(n / 1000000000).toFixed(2)}B`;
    if (n >= 1000000)
        return `${(n / 1000000).toFixed(2)}M`;
    if (n >= 10000)
        return `${(n / 1000).toFixed(1)}K`;
    return Math.round(n).toLocaleString('en-US');
}
export function parseDownloadFilename(contentDisposition, fallback) {
    if (!contentDisposition)
        return fallback;
    const match = contentDisposition.match(/filename="?([^";\r\n]+)"?/i);
    return match && match[1] ? match[1] : fallback;
}
export function formatAbsoluteTime(iso, emptyFallback = '—') {
    if (!iso)
        return emptyFallback;
    const dt = new Date(iso);
    if (Number.isNaN(dt.getTime()) || dt.getUTCFullYear() <= 1970)
        return emptyFallback;
    return dt.toLocaleString('zh-CN', { hour12: false });
}
export function formatRelativeTime(iso, nowMs = Date.now()) {
    if (!iso)
        return '—';
    const dt = new Date(iso);
    if (Number.isNaN(dt.getTime()) || dt.getUTCFullYear() <= 1970)
        return '—';
    const diffSec = Math.round((dt.getTime() - nowMs) / 1000);
    const abs = Math.abs(diffSec);
    if (abs < 15)
        return diffSec <= 0 ? '刚刚' : '即将';
    if (rtf) {
        if (abs < 60)
            return rtf.format(diffSec, 'second');
        if (abs < 3600)
            return rtf.format(Math.round(diffSec / 60), 'minute');
        if (abs < 86400)
            return rtf.format(Math.round(diffSec / 3600), 'hour');
        return rtf.format(Math.round(diffSec / 86400), 'day');
    }
    return formatAbsoluteTime(iso);
}
export function formatUptime(startedAt, nowMs = Date.now()) {
    if (!startedAt)
        return '';
    const dt = new Date(startedAt);
    if (Number.isNaN(dt.getTime()))
        return '';
    const sec = Math.max(0, Math.floor((nowMs - dt.getTime()) / 1000));
    if (sec < 60)
        return `${sec}s`;
    const mins = Math.floor(sec / 60);
    if (mins < 60)
        return `${mins}m`;
    const hours = Math.floor(mins / 60);
    if (hours < 24)
        return `${hours}h ${mins % 60}m`;
    const days = Math.floor(hours / 24);
    return `${days}d ${hours % 24}h`;
}
