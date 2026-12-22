import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const scriptDir = path.dirname(fileURLToPath(import.meta.url));
const tsRoot = path.resolve(scriptDir, '..');
const srcAssetsDir = process.env.DSH_CLOUD_ADMIN_ASSETS_DIR
  ? path.resolve(process.env.DSH_CLOUD_ADMIN_ASSETS_DIR)
  : path.resolve(tsRoot, '..', 'internal', 'admin', 'assets');
const distAssetsDir = path.resolve(tsRoot, 'dist', 'assets');

if (!fs.existsSync(srcAssetsDir)) {
  console.error(`copy-assets: source admin assets directory not found: ${srcAssetsDir}`);
  process.exit(1);
}

fs.rmSync(distAssetsDir, { recursive: true, force: true });
fs.mkdirSync(path.dirname(distAssetsDir), { recursive: true });
fs.cpSync(srcAssetsDir, distAssetsDir, { recursive: true });
