#!/usr/bin/env node
/**
 * Syncs the canonical protocol implementation into the self-contained
 * extension/ and plugin/ runtime trees so both work with zero npm install.
 * Pass `--check` to verify parity without writing.
 */
import { readFileSync, writeFileSync, mkdirSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = resolve(dirname(fileURLToPath(import.meta.url)), '..');
const srcPath = resolve(root, 'packages/protocol/lib/index.js');
const dtsPath = resolve(root, 'packages/protocol/lib/index.d.ts');
const targets = [
  { src: srcPath, dest: resolve(root, 'extension/shared/protocol.js') },
  { src: srcPath, dest: resolve(root, 'plugin/lib/protocol.js') },
  { src: dtsPath, dest: resolve(root, 'plugin/lib/protocol.d.ts') },
];

const checkOnly = process.argv.includes('--check');
let drifted = false;

for (const { src, dest } of targets) {
  const expected = readFileSync(src, 'utf8');
  let current = null;
  try {
    current = readFileSync(dest, 'utf8');
  } catch {
    current = null;
  }
  if (current === expected) continue;
  if (checkOnly) {
    console.error(`protocol drift detected: ${dest} differs from ${src}`);
    drifted = true;
  } else {
    mkdirSync(dirname(dest), { recursive: true });
    writeFileSync(dest, expected, 'utf8');
    console.log(`synced ${dest}`);
  }
}

if (drifted) {
  process.exit(1);
}
