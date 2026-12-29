#!/usr/bin/env node
/**
 * Zero-dependency deterministic ZIP packer for dsh-browser-bridge/extension/.
 * Packages the MV3 extension (excluding tests/ and scripts/) into
 * dsh-browser-bridge/plugin/assets/dsh-browser-bridge-extension.zip
 * so non-developer end users can download it with one click right from the DSH Web UI.
 *
 * Pass `--check` to verify the committed zip matches current extension sources.
 */
import { deflateRawSync } from 'node:zlib';
import { mkdirSync, readdirSync, readFileSync, statSync, writeFileSync } from 'node:fs';
import { dirname, join, relative, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = resolve(dirname(fileURLToPath(import.meta.url)), '..');
const extDir = resolve(root, 'extension');
const outZip = resolve(root, 'plugin/assets/dsh-browser-bridge-extension.zip');

const EXCLUDED_TOP_DIRS = new Set(['tests', 'scripts', 'node_modules']);
const ZIP_ROOT_PREFIX = 'dsh-browser-bridge-extension/';

// Standard IEEE 802.3 CRC-32 lookup table
const CRC_TABLE = new Uint32Array(256);
for (let i = 0; i < 256; i += 1) {
  let c = i;
  for (let k = 0; k < 8; k += 1) {
    c = (c & 1) !== 0 ? (0xedb88320 ^ (c >>> 1)) : (c >>> 1);
  }
  CRC_TABLE[i] = c >>> 0;
}

function crc32(buf) {
  let crc = 0xffffffff;
  for (let i = 0; i < buf.length; i += 1) {
    crc = CRC_TABLE[(crc ^ buf[i]) & 0xff] ^ (crc >>> 8);
  }
  return (crc ^ 0xffffffff) >>> 0;
}

function collectFiles(dir, base = dir, acc = []) {
  const entries = readdirSync(dir).sort();
  for (const name of entries) {
    if (name.startsWith('.')) continue;
    const full = join(dir, name);
    const rel = relative(base, full).replaceAll('\\', '/');
    const top = rel.split('/')[0];
    if (EXCLUDED_TOP_DIRS.has(top)) continue;
    const st = statSync(full);
    if (st.isDirectory()) {
      collectFiles(full, base, acc);
    } else if (st.isFile()) {
      acc.push({ rel, data: readFileSync(full) });
    }
  }
  return acc;
}

export function buildZipBuffer(files) {
  const localParts = [];
  const centralParts = [];
  let offset = 0;

  // Deterministic DOS timestamp (2026-01-01 00:00:00) for reproducible builds.
  const dosTime = 0x0000;
  const dosDate = ((2026 - 1980) << 9) | (1 << 5) | 1;

  for (const { rel, data } of files) {
    const nameBuf = Buffer.from(ZIP_ROOT_PREFIX + rel, 'utf8');
    const crc = crc32(data);
    const deflated = deflateRawSync(data, { level: 9 });
    const useDeflate = deflated.length < data.length;
    const method = useDeflate ? 8 : 0;
    const body = useDeflate ? deflated : data;

    // Local file header (30 bytes + name)
    const lfh = Buffer.alloc(30);
    lfh.writeUInt32LE(0x04034b50, 0);
    lfh.writeUInt16LE(20, 4); // version needed
    lfh.writeUInt16LE(0x0800, 6); // UTF-8 flag
    lfh.writeUInt16LE(method, 8);
    lfh.writeUInt16LE(dosTime, 10);
    lfh.writeUInt16LE(dosDate, 12);
    lfh.writeUInt32LE(crc, 14);
    lfh.writeUInt32LE(body.length, 18);
    lfh.writeUInt32LE(data.length, 22);
    lfh.writeUInt16LE(nameBuf.length, 26);
    lfh.writeUInt16LE(0, 28);

    localParts.push(lfh, nameBuf, body);

    // Central directory header (46 bytes + name)
    const cdh = Buffer.alloc(46);
    cdh.writeUInt32LE(0x02014b50, 0);
    cdh.writeUInt16LE(0x0314, 4); // made by Unix
    cdh.writeUInt16LE(20, 6); // version needed
    cdh.writeUInt16LE(0x0800, 8); // UTF-8 flag
    cdh.writeUInt16LE(method, 10);
    cdh.writeUInt16LE(dosTime, 12);
    cdh.writeUInt16LE(dosDate, 14);
    cdh.writeUInt32LE(crc, 16);
    cdh.writeUInt32LE(body.length, 20);
    cdh.writeUInt32LE(data.length, 24);
    cdh.writeUInt16LE(nameBuf.length, 28);
    cdh.writeUInt16LE(0, 30);
    cdh.writeUInt16LE(0, 32);
    cdh.writeUInt16LE(0, 34);
    cdh.writeUInt16LE(0, 36);
    cdh.writeUInt32LE((0o100644 << 16) >>> 0, 38); // regular file 0644
    cdh.writeUInt32LE(offset, 42);

    centralParts.push(cdh, nameBuf);
    offset += lfh.length + nameBuf.length + body.length;
  }

  const centralDir = Buffer.concat(centralParts);
  const eocd = Buffer.alloc(22);
  eocd.writeUInt32LE(0x06054b50, 0);
  eocd.writeUInt16LE(0, 4);
  eocd.writeUInt16LE(0, 6);
  eocd.writeUInt16LE(files.length, 8);
  eocd.writeUInt16LE(files.length, 10);
  eocd.writeUInt32LE(centralDir.length, 12);
  eocd.writeUInt32LE(offset, 16);
  eocd.writeUInt16LE(0, 20);

  return Buffer.concat([...localParts, centralDir, eocd]);
}

const isCli = process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url);
if (isCli) {
  const checkOnly = process.argv.includes('--check');
  const files = collectFiles(extDir);
  const zipBuf = buildZipBuffer(files);
  if (checkOnly) {
    let existing = null;
    try {
      existing = readFileSync(outZip);
    } catch {
      existing = null;
    }
    if (!existing || !existing.equals(zipBuf)) {
      console.error(`extension zip drift detected: run "node dsh-browser-bridge/scripts/pack-extension.mjs" to update ${outZip}`);
      process.exit(1);
    }
    console.log(`extension zip up to date (${files.length} files, ${zipBuf.length} bytes)`);
  } else {
    mkdirSync(dirname(outZip), { recursive: true });
    writeFileSync(outZip, zipBuf);
    console.log(`packed ${outZip} (${files.length} files, ${zipBuf.length} bytes)`);
  }
}
