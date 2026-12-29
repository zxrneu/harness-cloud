/**
 * Persistent (chrome.storage.local) and ephemeral session (chrome.storage.session)
 * state store for the MV3 service worker. Never relies on in-memory SW globals.
 */
import { DEFAULT_EXTENSION_CAPABILITIES, normalizeCapabilities } from '../shared/protocol.js';

export const LOCAL_CONFIG_KEY = 'dshBridgeConfig';
export const SESSION_STATE_KEY = 'dshBridgeSession';

export const DEFAULT_LOCAL_CONFIG = Object.freeze({
  wsUrl: '',
  token: '',
  label: '',
  autoReconnect: true,
  desiredConnected: false,
  capabilities: { ...DEFAULT_EXTENSION_CAPABILITIES, blockedOriginPatterns: [] },
});

export const DEFAULT_SESSION_STATE = Object.freeze({
  connectionState: 'disconnected', // disconnected | connecting | connected | sleeping | auth_error
  lastError: '',
  remoteMode: 'native',
  managedGroupId: null,
  attachedTabIds: [],
  offscreenState: 'idle', // idle | creating | ready
  recentTransfers: [],
});

export async function getLocalConfig(storage = chrome.storage.local) {
  const data = await storage.get(LOCAL_CONFIG_KEY);
  const raw = data?.[LOCAL_CONFIG_KEY];
  if (!raw || typeof raw !== 'object') {
    return {
      ...DEFAULT_LOCAL_CONFIG,
      capabilities: normalizeCapabilities(DEFAULT_EXTENSION_CAPABILITIES),
    };
  }
  return {
    wsUrl: typeof raw.wsUrl === 'string' ? raw.wsUrl : '',
    token: typeof raw.token === 'string' ? raw.token : '',
    label: typeof raw.label === 'string' ? raw.label : '',
    autoReconnect: typeof raw.autoReconnect === 'boolean' ? raw.autoReconnect : true,
    desiredConnected: typeof raw.desiredConnected === 'boolean' ? raw.desiredConnected : false,
    capabilities: normalizeCapabilities(raw.capabilities),
  };
}

export async function patchLocalConfig(patch, storage = chrome.storage.local) {
  const current = await getLocalConfig(storage);
  const next = {
    ...current,
    ...patch,
    capabilities: patch.capabilities ? normalizeCapabilities(patch.capabilities) : current.capabilities,
  };
  await storage.set({ [LOCAL_CONFIG_KEY]: next });
  return next;
}

export async function getSessionState(storage = chrome.storage.session) {
  const data = await storage.get(SESSION_STATE_KEY);
  const raw = data?.[SESSION_STATE_KEY];
  if (!raw || typeof raw !== 'object') {
    return { ...DEFAULT_SESSION_STATE, attachedTabIds: [], recentTransfers: [] };
  }
  return {
    connectionState: typeof raw.connectionState === 'string' ? raw.connectionState : 'disconnected',
    lastError: typeof raw.lastError === 'string' ? raw.lastError : '',
    remoteMode: typeof raw.remoteMode === 'string' ? raw.remoteMode : 'native',
    managedGroupId: typeof raw.managedGroupId === 'number' ? raw.managedGroupId : null,
    attachedTabIds: Array.isArray(raw.attachedTabIds)
      ? raw.attachedTabIds.filter((id) => typeof id === 'number')
      : [],
    offscreenState: typeof raw.offscreenState === 'string' ? raw.offscreenState : 'idle',
    recentTransfers: Array.isArray(raw.recentTransfers) ? raw.recentTransfers.slice(0, 20) : [],
  };
}

export async function patchSessionState(patch, storage = chrome.storage.session) {
  const current = await getSessionState(storage);
  const next = {
    ...current,
    ...patch,
    attachedTabIds: Array.isArray(patch.attachedTabIds)
      ? [...new Set(patch.attachedTabIds.filter((id) => typeof id === 'number'))]
      : current.attachedTabIds,
    recentTransfers: Array.isArray(patch.recentTransfers)
      ? patch.recentTransfers.slice(0, 20)
      : current.recentTransfers,
  };
  await storage.set({ [SESSION_STATE_KEY]: next });
  return next;
}

export async function appendRecentTransfer(entry, storage = chrome.storage.session) {
  const current = await getSessionState(storage);
  const nextTransfers = [
    { ...entry, timestamp: entry.timestamp ?? Date.now() },
    ...current.recentTransfers,
  ].slice(0, 20);
  return patchSessionState({ recentTransfers: nextTransfers }, storage);
}
