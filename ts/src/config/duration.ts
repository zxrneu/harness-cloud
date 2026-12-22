const UNIT_MS: Record<string, number> = {
  ns: 1e-6,
  us: 1e-3,
  'µs': 1e-3,
  'μs': 1e-3,
  ms: 1,
  s: 1000,
  m: 60_000,
  h: 3_600_000,
};

const TOKEN_RE = /^(\d+(?:\.\d+)?|\.\d+)(ns|us|µs|μs|ms|s|m|h)/;

/**
 * Parses a Go time.ParseDuration string (e.g. "10m", "15s", "1h30m", "250ms") into milliseconds.
 */
export function parseGoDuration(raw: string): number {
  const input = raw.trim();
  if (input === '') {
    throw new Error(`invalid duration ${JSON.stringify(raw)}`);
  }
  if (input === '0' || input === '+0' || input === '-0') {
    return 0;
  }

  let rest = input;
  let neg = false;
  if (rest.startsWith('-')) {
    neg = true;
    rest = rest.slice(1);
  } else if (rest.startsWith('+')) {
    rest = rest.slice(1);
  }

  if (rest === '') {
    throw new Error(`invalid duration ${JSON.stringify(raw)}`);
  }

  let totalMs = 0;
  while (rest.length > 0) {
    const match = TOKEN_RE.exec(rest);
    if (!match) {
      throw new Error(`invalid duration ${JSON.stringify(raw)}`);
    }
    const value = Number(match[1]);
    const unit = match[2];
    if (!Number.isFinite(value)) {
      throw new Error(`invalid duration ${JSON.stringify(raw)}`);
    }
    totalMs += value * UNIT_MS[unit];
    rest = rest.slice(match[0].length);
  }

  const result = neg ? -totalMs : totalMs;
  if (!Number.isFinite(result)) {
    throw new Error(`invalid duration ${JSON.stringify(raw)}`);
  }
  return result;
}

/**
 * Formats milliseconds into a compact Go duration string (e.g. "20m", "1h", "15s"),
 * matching Go's config.FormatDuration output.
 */
export function formatGoDuration(ms: number): string {
  if (ms === 0) {
    return '0s';
  }
  if (ms < 0) {
    return `-${formatGoDuration(-ms)}`;
  }
  if (ms % 3_600_000 === 0) {
    return `${ms / 3_600_000}h`;
  }
  if (ms % 60_000 === 0) {
    return `${ms / 60_000}m`;
  }
  if (ms % 1_000 === 0) {
    return `${ms / 1_000}s`;
  }

  let rem = Math.round(ms);
  let out = '';
  const hours = Math.floor(rem / 3_600_000);
  if (hours > 0) {
    out += `${hours}h`;
    rem -= hours * 3_600_000;
  }
  const minutes = Math.floor(rem / 60_000);
  if (minutes > 0 || hours > 0) {
    if (minutes > 0 || rem > 0) {
      out += `${minutes}m`;
      rem -= minutes * 60_000;
    }
  }
  if (rem > 0) {
    if (out === '' && rem < 1000) {
      return `${rem}ms`;
    }
    const secs = rem / 1000;
    out += `${secs}s`;
  } else if (out !== '' && hours > 0 && minutes === 0) {
    out += '0m0s';
  }
  return out || '0s';
}
