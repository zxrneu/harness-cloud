import { initConfigView } from './config_view.js';
import {
  bindSecretToggleDelegation,
  bindTablistKeyboardNavigation,
  byId,
  hideToast,
  initTheme,
  onAuthExpired,
  showToast,
} from './dom.js';
import { initInstancesModule } from './instances.js';
import { initLLMView } from './llm_view.js';
import { initUsersModule } from './users.js';
import type { ViewId } from './types';

const VIEW_META: Record<ViewId, { title: string; subtitle: string }> = {
  instances: {
    title: '实例管理',
    subtitle: '管理所有租户实例生命周期、配额、磁盘占用与运行日志',
  },
  users: {
    title: '用户管理',
    subtitle: '管理普通用户账号、密码重置、停用封禁与活跃登录会话',
  },
  config: {
    title: '动态配置',
    subtitle: '修改即写入 runtime-config.json 并实时生效',
  },
  llm: {
    title: '统一 LLM',
    subtitle: '集中管理多厂商模型目录与宿主机侧 API Key 代理',
  },
  overview: {
    title: '节点概览',
    subtitle: '只读展示启动参数、运行驱动、数据目录与安全状态',
  },
};

function isViewId(v: string): v is ViewId {
  return v === 'instances' || v === 'users' || v === 'config' || v === 'llm' || v === 'overview';
}

let activeView: ViewId = 'instances';
let authExpiredHandled = false;

const sidebarEl = byId<HTMLElement>('sidebar');
const mobileMenuBtn = byId<HTMLButtonElement>('btn-mobile-menu');

const instancesCtrl = initInstancesModule({
  isViewActive: () => activeView === 'instances',
  onCountsUpdated: (running, _total, driver) => {
    byId<HTMLSpanElement>('sidebar-running').textContent = `${running} 实例`;
    if (driver) {
      byId<HTMLSpanElement>('sidebar-driver').textContent = driver;
    }
  },
});

const usersCtrl = initUsersModule({
  onUsersMutated: () => {
    void instancesCtrl.loadInstances({ silent: true });
  },
});

const configCtrl = initConfigView({
  onConfigSynced: (d) => {
    byId<HTMLSpanElement>('sidebar-driver').textContent = d.static.driver;
    byId<HTMLSpanElement>('sidebar-running').textContent = `${d.runningInstances} 实例`;
    instancesCtrl.syncDefaults(d.dynamic.defaultLlmTokenQuota, d.dynamic.defaultDiskQuotaBytes);
  },
  onInstancesRefreshed: () => instancesCtrl.loadInstances({ silent: true }),
});

const llmCtrl = initLLMView();

function switchView(view: ViewId, updateHash = true): void {
  if (view !== activeView) {
    hideToast();
  }
  activeView = view;
  byId<HTMLHeadingElement>('page-title').textContent = VIEW_META[view].title;
  byId<HTMLParagraphElement>('page-subtitle').textContent = VIEW_META[view].subtitle;

  document.querySelectorAll<HTMLButtonElement>('.nav-item').forEach((btn) => {
    const active = btn.dataset.nav === view;
    btn.classList.toggle('is-active', active);
    if (active) btn.setAttribute('aria-current', 'page');
    else btn.removeAttribute('aria-current');
  });

  (['instances', 'users', 'config', 'llm', 'overview'] as const).forEach((v) => {
    byId<HTMLElement>(`view-${v}`).hidden = v !== view;
  });

  const onInstances = view === 'instances';
  const onUsers = view === 'users';
  const onLLM = view === 'llm';
  byId<HTMLButtonElement>('btn-new-tenant').hidden = !onInstances;
  byId<HTMLButtonElement>('btn-toggle-poll').hidden = !onInstances;
  byId<HTMLButtonElement>('btn-reload-instances').hidden = !onInstances;
  byId<HTMLButtonElement>('btn-new-user').hidden = !onUsers;
  byId<HTMLButtonElement>('btn-reload-users').hidden = !onUsers;
  byId<HTMLButtonElement>('btn-reload-disk').hidden = view !== 'config';
  byId<HTMLButtonElement>('btn-import-llm').hidden = !onLLM;
  byId<HTMLButtonElement>('btn-export-llm').hidden = !onLLM;

  instancesCtrl.onViewChange(onInstances);
  usersCtrl.onViewChange(onUsers);

  if (updateHash) {
    try {
      history.replaceState(null, '', `#${view}`);
    } catch {
      // Ignore history errors in restricted contexts.
    }
  }

  if (sidebarEl.classList.contains('is-open')) {
    sidebarEl.classList.remove('is-open');
    mobileMenuBtn.setAttribute('aria-expanded', 'false');
  }
}

function initShellEvents(): void {
  document.querySelectorAll<HTMLButtonElement>('.nav-item').forEach((btn) => {
    btn.addEventListener('click', () => {
      const target = btn.dataset.nav ?? 'config';
      switchView(isViewId(target) ? target : 'config', true);
    });
  });

  mobileMenuBtn.addEventListener('click', () => {
    const open = sidebarEl.classList.toggle('is-open');
    mobileMenuBtn.setAttribute('aria-expanded', String(open));
  });

  window.addEventListener('beforeunload', (ev: BeforeUnloadEvent) => {
    if (configCtrl.hasUnsavedChanges()) {
      ev.preventDefault();
      ev.returnValue = '';
    }
  });

  onAuthExpired(() => {
    if (authExpiredHandled) return;
    authExpiredHandled = true;
    if (configCtrl.hasUnsavedChanges()) {
      showToast('管理员登录会话已过期，自动刷新已停止；请在新标签页重新登录 /admin/login 后再保存当前修改。', false);
      return;
    }
    window.location.href = '/admin/login';
  });
}

// Boot
initTheme();
bindSecretToggleDelegation();
bindTablistKeyboardNavigation();
initShellEvents();

const initialHash = (window.location.hash || '').replace(/^#/, '');
const initialView: ViewId = isViewId(initialHash) ? initialHash : 'instances';
switchView(initialView, false);
if (initialView !== 'instances') {
  void instancesCtrl.loadInstances({ silent: true });
}
if (initialView !== 'users') {
  void usersCtrl.loadUsers({ silent: true });
}

void configCtrl.loadAdminConfig();
void llmCtrl.loadProviders();

export {};
