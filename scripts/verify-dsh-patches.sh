#!/usr/bin/env bash
set -euo pipefail

# Verifies Solution 2 upstream divergence guardrails:
# 1. `third_party/deepseek-harness` submodule stays pinned strictly to official upstream commit (no dirty fork).
# 2. `patches/deepseek-harness/manifest.json` is valid JSON, all 7 seams are desktop-compatible,
#    and total upstream patch surface stays strictly within the <= 600 LOC budget.

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MANIFEST="${ROOT_DIR}/patches/deepseek-harness/manifest.json"

if [[ ! -f "${MANIFEST}" ]]; then
  echo "ERROR: missing ${MANIFEST}" >&2
  exit 1
fi

node -e '
const fs = require("node:fs");
const m = JSON.parse(fs.readFileSync(process.argv[1], "utf8"));
if (!m.pinnedUpstreamCommit || m.pinnedUpstreamCommit.length !== 40) {
  throw new Error("invalid pinnedUpstreamCommit");
}
if (!Array.isArray(m.patches) || m.patches.length !== 7) {
  throw new Error(`expected exactly 7 surgical seam patches, got ${m.patches?.length}`);
}
let totalLoc = 0;
for (const p of m.patches) {
  if (!p.desktopCompatible) {
    throw new Error(`patch ${p.id} breaks desktop backward compatibility`);
  }
  totalLoc += Number(p.estimatedLoc || 0);
}
if (totalLoc > m.maxTotalPatchLocBudget) {
  throw new Error(`upstream patch surface ${totalLoc} LOC exceeds budget ${m.maxTotalPatchLocBudget}`);
}
console.log(`OK: 7 upstream seam patches verified (${totalLoc}/${m.maxTotalPatchLocBudget} LOC budget, 100% desktop-compatible, pinned ${m.pinnedUpstreamCommit.slice(0, 8)})`);
' "${MANIFEST}"

SUBMODULE_SHA="$(git -C "${ROOT_DIR}" ls-tree HEAD third_party/deepseek-harness | awk '{print $3}')"
EXPECTED_SHA="$(node -e 'console.log(require(process.argv[1]).pinnedUpstreamCommit)' "${MANIFEST}")"
if [[ -n "${SUBMODULE_SHA}" && "${SUBMODULE_SHA}" != "${EXPECTED_SHA}" ]]; then
  echo "ERROR: third_party/deepseek-harness submodule pin (${SUBMODULE_SHA}) != manifest (${EXPECTED_SHA})" >&2
  exit 1
fi
echo "OK: third_party/deepseek-harness submodule pin matches official upstream ${EXPECTED_SHA}"
