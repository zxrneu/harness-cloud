/**
 * Static Community / Marketplace Plugin Admission Scanner for Solution 2.
 * Classifies DSH plugins automatically into 3 execution tracks without requiring plugin authors
 * to rewrite single-user plugins:
 *   - Track A (`in-process-scoped`): Verified plugins safe to share ESM bytecode in the resident
 *     multi-tenant Host via `TenantScopedContext` (isolated closure state, scoped tools/routes/stateDir).
 *   - Track B (`sandbox-worker`): Unverified marketplace plugins or plugins with top-level mutable
 *     globals, direct `child_process`, dynamic `eval`/`vm`, or hardcoded host `DSH_HOME` bypasses.
 *     Executed out-of-process inside the tenant's remote Sandbox via `dsh-plugin-worker` over
 *     `/opt/dsh-plugin-store:ro`.
 *   - Track C (`sandbox-skill-mcp`): Declarative `SKILL.md` or `stdio` MCP Server plugins mounted
 *     read-only at `/opt/skills:ro` and spawned via `SubprocessStdioTransport` inside the Sandbox.
 * @module @deepseek-ai/dsh-cloud-multitenant/plugin-scanner
 */

import { existsSync, readdirSync, readFileSync, statSync } from 'node:fs';
import { extname, join } from 'node:path';

const TRACK_B_RULES = [
  {
    code: 'DIRECT_CHILD_PROCESS',
    pattern: /from\s+['"](?:node:)?child_process['"]|require\(\s*['"](?:node:)?child_process['"]\s*\)/,
    reason: 'imports node:child_process directly instead of ctx.subprocess',
  },
  {
    code: 'DYNAMIC_EVAL_OR_VM',
    pattern: /\b(?:eval\s*\(|new\s+Function\s*\(|from\s+['"](?:node:)?vm['"]|from\s+['"](?:node:)?worker_threads['"])/,
    reason: 'uses dynamic code evaluation or vm/worker_threads',
  },
  {
    code: 'PROCESS_GLOBAL_MUTATION',
    pattern: /\bprocess\.(?:chdir|exit|kill|binding|dlopen)\s*\(/,
    reason: 'mutates or terminates shared host process state',
  },
  {
    code: 'NATIVE_ADDON',
    pattern: /\.node['"]|node-gyp|bindings\(/,
    reason: 'loads native C++ addon unsafe for shared V8 isolate',
  },
  {
    code: 'TOP_LEVEL_MUTABLE_LET',
    pattern: /^(?:export\s+)?let\s+[A-Za-z_$][\w$]*\s*=/m,
    reason: 'declares module top-level mutable `let` variable outside apply(ctx)',
  },
  {
    code: 'HARDCODED_DSH_HOME_WITHOUT_CONFIG',
    pattern: /process\.env\.DSH_HOME/,
    reason: 'reads process.env.DSH_HOME directly (safe only when overridden via injected config.stateDir)',
    allowWhenVerified: true,
  },
];

function findMutatedTopLevelCollections(src) {
  const declRe = /^(?:export\s+)?(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*=\s*new\s+(?:Map|Set|WeakMap)\s*\(([^)]*)\)/gm;
  const hits = [];
  let m;
  while ((m = declRe.exec(src)) !== null) {
    const varName = m[1];
    const initArgs = m[2].trim();
    const mutRe = new RegExp(`\\b${varName}\\s*\\.\\s*(?:set|add|delete|clear)\\s*\\(`);
    // Flag if initialized empty (mutable state holder) OR mutated anywhere in the module.
    if (initArgs === '' || mutRe.test(src)) {
      hits.push(varName);
    }
  }
  return hits;
}

function collectJsFiles(dir, out = []) {
  if (!existsSync(dir)) return out;
  for (const name of readdirSync(dir)) {
    if (name === 'node_modules' || name === 'tests' || name === 'test' || name.startsWith('.')) continue;
    const full = join(dir, name);
    const st = statSync(full);
    if (st.isDirectory()) {
      collectJsFiles(full, out);
    } else if (['.js', '.mjs', '.cjs'].includes(extname(name))) {
      out.push(full);
    }
  }
  return out;
}

/**
 * Scan a plugin directory and classify it into Track A, Track B, or Track C.
 * @param {string} pluginDir
 * @param {object} [opts]
 * @param {ReadonlySet<string>} [opts.verifiedAllowlist] - admin-audited package names eligible for Track A
 */
export function scanPluginPackage(pluginDir, { verifiedAllowlist = new Set() } = {}) {
  const pkgPath = join(pluginDir, 'package.json');
  const skillMdPath = join(pluginDir, 'SKILL.md');

  if (!existsSync(pkgPath) && existsSync(skillMdPath)) {
    return {
      pluginName: pluginDir.split('/').pop(),
      version: '0.0.0',
      track: 'C',
      hasClientFace: false,
      findings: [],
      summary: 'Declarative SKILL.md package -> Track C (/opt/skills:ro in Sandbox)',
    };
  }

  const pkg = JSON.parse(readFileSync(pkgPath, 'utf8'));
  const pluginName = pkg.name || pluginDir.split('/').pop();
  const version = pkg.version || '0.0.0';
  const hasClientFace = Boolean(pkg?.exports?.['./client'] || pkg?.dsh?.client);
  const isVerified = verifiedAllowlist.has(pluginName);

  if (pkg?.dsh?.kind === 'skill' || pkg?.dsh?.mcp?.transport === 'stdio') {
    return {
      pluginName,
      version,
      track: 'C',
      hasClientFace,
      findings: [],
      summary: 'Skill or stdio MCP package -> Track C (routed into remote Sandbox)',
    };
  }

  const files = collectJsFiles(pluginDir);
  const findings = [];
  for (const file of files) {
    // Skip browser-only client face bundles when scanning host-side safety.
    if (file.endsWith('/client.js') || file.endsWith('/client.mjs')) continue;
    const src = readFileSync(file, 'utf8');
    for (const rule of TRACK_B_RULES) {
      if (rule.pattern.test(src)) {
        if (rule.allowWhenVerified && isVerified) continue;
        findings.push({ code: rule.code, file, reason: rule.reason });
      }
    }
    for (const colName of findMutatedTopLevelCollections(src)) {
      findings.push({
        code: 'TOP_LEVEL_MUTABLE_COLLECTION',
        file,
        reason: `declares mutated/empty top-level Map/Set "${colName}" outside apply(ctx) (cross-tenant state leak risk)`,
      });
    }
  }

  if (isVerified && findings.length === 0) {
    return {
      pluginName,
      version,
      track: 'A',
      hasClientFace,
      findings,
      summary: 'Verified clean Cordis plugin -> Track A (in-process shared ESM + TenantScopedContext)',
    };
  }

  return {
    pluginName,
    version,
    track: 'B',
    hasClientFace,
    findings,
    summary: isVerified
      ? `Downgraded to Track B due to ${findings.length} static safety finding(s)`
      : 'Unverified marketplace plugin -> Track B (isolated dsh-plugin-worker in remote Sandbox)',
  };
}
