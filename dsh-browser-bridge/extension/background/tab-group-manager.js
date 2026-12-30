/**
 * Dedicated "DSH" Chrome Tab Group ownership and authorization guard.
 * Enforces that only tabs explicitly placed into the DSH group (or created inside it)
 * may ever be inspected or driven by a remote DSH agent.
 */
import {
  BridgeErrorCode,
  MANAGED_TAB_GROUP_COLOR,
  MANAGED_TAB_GROUP_TITLE,
  isAllowedTabUrl,
} from '../shared/protocol.js';
import { getLocalConfig, getSessionState, patchSessionState } from './storage.js';

function effectiveTabUrl(tab) {
  if (typeof tab?.url === 'string' && tab.url.trim().length > 0) {
    return tab.url;
  }
  if (typeof tab?.pendingUrl === 'string' && tab.pendingUrl.trim().length > 0) {
    return tab.pendingUrl;
  }
  return '';
}

export function createTabGroupManager(chromeApi = chrome) {
  async function findManagedGroupId() {
    const session = await getSessionState(chromeApi.storage.session);
    if (typeof session.managedGroupId === 'number') {
      try {
        const group = await chromeApi.tabGroups.get(session.managedGroupId);
        if (group && group.title === MANAGED_TAB_GROUP_TITLE) {
          return group.id;
        }
      } catch {
        // Group no longer exists; fall through to query.
      }
    }
    const groups = await chromeApi.tabGroups.query({ title: MANAGED_TAB_GROUP_TITLE });
    if (Array.isArray(groups) && groups.length > 0) {
      const groupId = groups[0].id;
      await patchSessionState({ managedGroupId: groupId }, chromeApi.storage.session);
      return groupId;
    }
    if (session.managedGroupId !== null) {
      await patchSessionState({ managedGroupId: null }, chromeApi.storage.session);
    }
    return null;
  }

  async function listAuthorizedTabs() {
    const groupId = await findManagedGroupId();
    if (groupId === null) {
      return [];
    }
    const [tabs, session, config] = await Promise.all([
      chromeApi.tabs.query({ groupId }),
      getSessionState(chromeApi.storage.session),
      getLocalConfig(chromeApi.storage.local),
    ]);
    const attachedSet = new Set(session.attachedTabIds);
    return tabs
      .filter((t) => typeof t.id === 'number' && isAllowedTabUrl(effectiveTabUrl(t), config.capabilities.blockedOriginPatterns).allowed)
      .map((t) => ({
        tabId: t.id,
        windowId: t.windowId,
        title: t.title || '',
        url: effectiveTabUrl(t),
        status: t.status || '',
        active: Boolean(t.active),
        attached: attachedSet.has(t.id),
        groupId,
      }));
  }

  async function authorizeTab(tabId) {
    const tab = await chromeApi.tabs.get(tabId);
    if (!tab || typeof tab.id !== 'number') {
      const err = new Error(`Tab ${tabId} not found`);
      err.code = BridgeErrorCode.TAB_NOT_FOUND;
      throw err;
    }
    const config = await getLocalConfig(chromeApi.storage.local);
    const tabUrl = effectiveTabUrl(tab);
    const urlCheck = isAllowedTabUrl(tabUrl, config.capabilities.blockedOriginPatterns);
    if (!urlCheck.allowed) {
      const err = new Error(`Cannot authorize tab: ${urlCheck.reason}`);
      err.code = BridgeErrorCode.FORBIDDEN;
      throw err;
    }

    const existingGroupId = await findManagedGroupId();
    let groupId;
    if (existingGroupId !== null) {
      try {
        groupId = await chromeApi.tabs.group({ tabIds: [tab.id], groupId: existingGroupId });
      } catch {
        // Tab may be in a different window; create a group in its window.
        groupId = await chromeApi.tabs.group({ tabIds: [tab.id] });
      }
    } else {
      groupId = await chromeApi.tabs.group({ tabIds: [tab.id] });
    }
    await chromeApi.tabGroups.update(groupId, {
      title: MANAGED_TAB_GROUP_TITLE,
      color: MANAGED_TAB_GROUP_COLOR,
      collapsed: false,
    });
    await patchSessionState({ managedGroupId: groupId }, chromeApi.storage.session);
    return { tabId: tab.id, groupId, title: tab.title || '', url: tabUrl };
  }

  async function unauthorizeTab(tabId) {
    try {
      await chromeApi.tabs.ungroup(tabId);
    } catch {
      // Tab may already be closed or ungrouped.
    }
    const session = await getSessionState(chromeApi.storage.session);
    if (session.attachedTabIds.includes(tabId)) {
      await patchSessionState(
        { attachedTabIds: session.attachedTabIds.filter((id) => id !== tabId) },
        chromeApi.storage.session,
      );
    }
  }

  async function assertTabAuthorized(tabId) {
    if (typeof tabId !== 'number' || !Number.isInteger(tabId)) {
      const err = new Error('tabId must be an integer');
      err.code = BridgeErrorCode.INVALID_PARAMS;
      throw err;
    }
    let tab;
    try {
      tab = await chromeApi.tabs.get(tabId);
    } catch {
      const err = new Error(`Tab ${tabId} not found`);
      err.code = BridgeErrorCode.TAB_NOT_FOUND;
      throw err;
    }
    const groupId = await findManagedGroupId();
    if (groupId === null || tab.groupId !== groupId) {
      const err = new Error(`Tab ${tabId} is not in the authorized "${MANAGED_TAB_GROUP_TITLE}" tab group`);
      err.code = BridgeErrorCode.TAB_NOT_AUTHORIZED;
      throw err;
    }
    const config = await getLocalConfig(chromeApi.storage.local);
    const tabUrl = effectiveTabUrl(tab);
    const urlCheck = isAllowedTabUrl(tabUrl, config.capabilities.blockedOriginPatterns);
    if (!urlCheck.allowed) {
      const err = new Error(`Tab ${tabId} URL blocked: ${urlCheck.reason}`);
      err.code = BridgeErrorCode.FORBIDDEN;
      throw err;
    }
    return { tab, groupId, capabilities: config.capabilities };
  }

  async function createAuthorizedTab(url, active = true) {
    const config = await getLocalConfig(chromeApi.storage.local);
    if (!config.capabilities.allowNavigation) {
      const err = new Error('navigation disabled in extension');
      err.code = BridgeErrorCode.CAPABILITY_DISABLED;
      throw err;
    }
    const targetUrl = url || 'https://example.com';
    const urlCheck = isAllowedTabUrl(targetUrl, config.capabilities.blockedOriginPatterns);
    if (!urlCheck.allowed) {
      const err = new Error(`disallowed URL: ${urlCheck.reason}`);
      err.code = BridgeErrorCode.FORBIDDEN;
      throw err;
    }

    const existingGroupId = await findManagedGroupId();
    const createOpts = { url: urlCheck.url.toString(), active: Boolean(active) };
    if (existingGroupId !== null) {
      try {
        const group = await chromeApi.tabGroups.get(existingGroupId);
        if (group && typeof group.windowId === 'number') {
          createOpts.windowId = group.windowId;
        }
      } catch {
        // Ignore stale group.
      }
    }
    const tab = await chromeApi.tabs.create(createOpts);
    const groupId = existingGroupId !== null
      ? await chromeApi.tabs.group({ tabIds: [tab.id], groupId: existingGroupId }).catch(() => chromeApi.tabs.group({ tabIds: [tab.id] }))
      : await chromeApi.tabs.group({ tabIds: [tab.id] });
    await chromeApi.tabGroups.update(groupId, {
      title: MANAGED_TAB_GROUP_TITLE,
      color: MANAGED_TAB_GROUP_COLOR,
      collapsed: false,
    });
    await patchSessionState({ managedGroupId: groupId }, chromeApi.storage.session);
    return {
      tabId: tab.id,
      windowId: tab.windowId,
      title: tab.title || '',
      url: effectiveTabUrl(tab) || urlCheck.url.toString(),
      status: tab.status || 'loading',
      active: Boolean(tab.active),
      attached: false,
      groupId,
    };
  }

  async function closeAuthorizedTab(tabId) {
    await assertTabAuthorized(tabId);
    await chromeApi.tabs.remove(tabId);
    const session = await getSessionState(chromeApi.storage.session);
    await patchSessionState(
      { attachedTabIds: session.attachedTabIds.filter((id) => id !== tabId) },
      chromeApi.storage.session,
    );
    return { closed: true, tabId };
  }

  async function activateAuthorizedTab(tabId) {
    const { tab } = await assertTabAuthorized(tabId);
    await chromeApi.tabs.update(tabId, { active: true });
    if (typeof tab.windowId === 'number' && chromeApi.windows?.update) {
      await chromeApi.windows.update(tab.windowId, { focused: true }).catch(() => {});
    }
    return { activated: true, tabId };
  }

  return {
    findManagedGroupId,
    listAuthorizedTabs,
    authorizeTab,
    unauthorizeTab,
    assertTabAuthorized,
    createAuthorizedTab,
    closeAuthorizedTab,
    activateAuthorizedTab,
  };
}
