#!/usr/bin/env node
/**
 * Safely merges admin-managed LLM providers from /run/dsh-cloud-llm/models.json into a Pi
 * models.json file (~/.pi/agent/models.json or ~/.config/pi/server/default/models.json)
 * while preserving user-defined BYOK providers and cleaning up removed managed providers.
 */

import { existsSync, mkdirSync, readFileSync, renameSync, rmSync, writeFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { pathToFileURL } from 'node:url';

function readJsonOrDefault(filePath, fallback) {
  if (!existsSync(filePath)) return fallback;
  try {
    const parsed = JSON.parse(readFileSync(filePath, 'utf8'));
    return parsed && typeof parsed === 'object' ? parsed : fallback;
  } catch {
    return fallback;
  }
}

function writeJsonAtomic(filePath, data, mode = 0o600) {
  mkdirSync(dirname(filePath), { recursive: true, mode: 0o700 });
  const tmpPath = `${filePath}.tmp.${process.pid}.${Date.now()}`;
  try {
    writeFileSync(tmpPath, JSON.stringify(data, null, 2) + '\n', { mode });
    renameSync(tmpPath, filePath);
  } catch (err) {
    try {
      rmSync(tmpPath, { force: true });
    } catch {
      // ignore cleanup error
    }
    throw err;
  }
}

/**
 * Merge managedProviders into targetModelsPath, tracking managed provider IDs in a sibling
 * state file so stale admin-managed providers are pruned while user BYOK entries stay intact.
 */
export function mergeManagedModels(targetModelsPath, managedSourcePath) {
  const statePath = join(dirname(targetModelsPath), '.dsh-cloud-managed-providers.json');
  const prevState = readJsonOrDefault(statePath, { providerIds: [] });
  const prevManaged = Array.isArray(prevState.providerIds) ? prevState.providerIds : [];

  const managedDoc = managedSourcePath && existsSync(managedSourcePath)
    ? readJsonOrDefault(managedSourcePath, { providers: {} })
    : { providers: {} };
  const managedProviders =
    managedDoc.providers && typeof managedDoc.providers === 'object' && !Array.isArray(managedDoc.providers)
      ? managedDoc.providers
      : {};
  const nextManagedIds = Object.keys(managedProviders);

  const existing = readJsonOrDefault(targetModelsPath, {});
  const mergedProviders =
    existing.providers && typeof existing.providers === 'object' && !Array.isArray(existing.providers)
      ? { ...existing.providers }
      : {};

  // Remove providers previously managed by dsh-cloud that are no longer in the catalog.
  const nextSet = new Set(nextManagedIds);
  for (const oldId of prevManaged) {
    if (!nextSet.has(oldId)) {
      delete mergedProviders[oldId];
    }
  }

  // Overlay all currently enabled admin-managed providers.
  for (const [id, spec] of Object.entries(managedProviders)) {
    mergedProviders[id] = spec;
  }

  if (Object.keys(mergedProviders).length > 0 || existsSync(targetModelsPath)) {
    const out = {
      ...existing,
      $schema: existing.$schema || managedDoc.$schema || 'https://pi.dev/schemas/models.schema.json',
      providers: mergedProviders,
    };
    writeJsonAtomic(targetModelsPath, out, 0o600);
  }

  writeJsonAtomic(statePath, { providerIds: nextManagedIds }, 0o600);
}

/**
 * Ensure defaultProvider and defaultModel exist in ~/.pi/agent/settings.json without clobbering
 * an explicit user model selection.
 */
export function ensureDefaultSettings(settingsPath, defaultProvider, defaultModel) {
  if (!defaultProvider || !defaultModel) return;
  const existing = readJsonOrDefault(settingsPath, {});
  const curProvider = typeof existing.defaultProvider === 'string' ? existing.defaultProvider.trim() : '';
  const curModel = typeof existing.defaultModel === 'string' ? existing.defaultModel.trim() : '';
  if (curProvider && curModel) return;
  writeJsonAtomic(
    settingsPath,
    {
      ...existing,
      defaultProvider: curProvider || defaultProvider,
      defaultModel: curModel || defaultModel,
    },
    0o600,
  );
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const managedSource = process.env.DSH_CLOUD_LLM_MODELS_JSON || '';
  const piAgentDir = process.env.PI_CODING_AGENT_DIR || join(process.env.HOME || '/home/harness', '.pi', 'agent');
  const roamConfigDir = join(
    process.env.XDG_CONFIG_HOME || join(process.env.HOME || '/home/harness', '.config'),
    'pi',
    'server',
    'default',
  );

  mergeManagedModels(join(piAgentDir, 'models.json'), managedSource);
  mergeManagedModels(join(roamConfigDir, 'models.json'), managedSource);
  ensureDefaultSettings(
    join(piAgentDir, 'settings.json'),
    (process.env.DSH_CLOUD_DEFAULT_PROVIDER || '').trim(),
    (process.env.DSH_CLOUD_DEFAULT_MODEL || '').trim(),
  );
}
