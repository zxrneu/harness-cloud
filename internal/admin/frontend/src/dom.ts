import type { ConfirmOptions, ConfirmResult, ThemePreference } from './types';

export const THEME_KEY = 'dsh-admin-color-scheme';
export const AUTH_EXPIRED_EVENT = 'dsh-admin-auth-expired';

export interface HttpError extends Error {
  status?: number;
}

let toastTimer: number | null = null;
const authExpiredHandlers = new Set<() => void>();

export function onAuthExpired(handler: () => void): () => void {
  authExpiredHandlers.add(handler);
  return () => {
    authExpiredHandlers.delete(handler);
  };
}

export function notifyAuthExpired(): void {
  authExpiredHandlers.forEach((fn) => {
    try {
      fn();
    } catch {
      // Never allow one listener error to prevent other handlers from stopping polls.
    }
  });
  if (typeof window !== 'undefined' && typeof CustomEvent !== 'undefined') {
    window.dispatchEvent(new CustomEvent(AUTH_EXPIRED_EVENT));
  }
}

// Typed DOM lookup helper (always called lazily inside functions; never at module load).
export function byId<T extends HTMLElement>(id: string): T {
  const el = document.getElementById(id);
  if (!el) {
    throw new Error(`Missing required DOM element #${id}`);
  }
  return el as T;
}

export async function fetchJSON<T>(url: string, init?: RequestInit): Promise<T> {
  const resp = await fetch(url, init);
  const text = await resp.text();
  const trimmed = text.trim();
  if (!resp.ok) {
    if (resp.status === 401) {
      notifyAuthExpired();
    }
    let msg = trimmed;
    if (trimmed.startsWith('{')) {
      try {
        const parsed = JSON.parse(trimmed) as { error?: unknown; message?: unknown };
        if (typeof parsed.error === 'string' && parsed.error.trim()) {
          msg = parsed.error.trim();
        } else if (typeof parsed.message === 'string' && parsed.message.trim()) {
          msg = parsed.message.trim();
        }
      } catch {
        // Keep raw trimmed text if response is not valid JSON.
      }
    }
    const err: HttpError = new Error(msg || `HTTP ${resp.status}`);
    err.status = resp.status;
    throw err;
  }
  return trimmed ? (JSON.parse(trimmed) as T) : ({} as T);
}

export function showToast(msg: string, ok: boolean): void {
  const toastEl = byId<HTMLDivElement>('toast');
  toastEl.textContent = msg;
  toastEl.className = `toast ${ok ? 'is-ok' : 'is-err'}`;
  toastEl.hidden = false;
  if (toastTimer !== null) {
    window.clearTimeout(toastTimer);
  }
  toastTimer = window.setTimeout(() => {
    toastEl.hidden = true;
  }, ok ? 5500 : 8000);
}

export function hideToast(): void {
  if (toastTimer !== null) {
    window.clearTimeout(toastTimer);
    toastTimer = null;
  }
  byId<HTMLDivElement>('toast').hidden = true;
}

export function askConfirm(opts: ConfirmOptions): Promise<ConfirmResult> {
  return new Promise((resolve) => {
    const confirmDialog = byId<HTMLDialogElement>('confirm-dialog');
    byId<HTMLHeadingElement>('confirm-title').textContent = opts.title ?? '确认操作';
    byId<HTMLParagraphElement>('confirm-desc').textContent = opts.message ?? '';
    const okBtn = byId<HTMLButtonElement>('confirm-ok-btn');
    okBtn.textContent = opts.confirmText ?? '确认';
    okBtn.className = `btn ${opts.danger ? 'btn-danger' : 'btn-primary'}`;

    const extraWrap = byId<HTMLLabelElement>('confirm-extra-wrap');
    const extraCheck = byId<HTMLInputElement>('confirm-extra-checkbox');
    const extraLabel = byId<HTMLSpanElement>('confirm-extra-label');
    if (opts.extraCheckboxLabel) {
      extraWrap.hidden = false;
      extraCheck.checked = Boolean(opts.extraChecked);
      extraLabel.textContent = opts.extraCheckboxLabel;
    } else {
      extraWrap.hidden = true;
      extraCheck.checked = false;
    }

    confirmDialog.returnValue = '';
    const onClose = (): void => {
      confirmDialog.removeEventListener('close', onClose);
      const confirmed = confirmDialog.returnValue === 'confirm';
      confirmDialog.returnValue = '';
      resolve({ confirmed, extraChecked: extraCheck.checked });
    };
    confirmDialog.addEventListener('close', onClose);
    confirmDialog.showModal();
  });
}

export function showRefreshBanner(title: string, text: string): void {
  byId<HTMLElement>('refresh-banner-title').textContent = title;
  byId<HTMLSpanElement>('refresh-banner-text').textContent = text;
  byId<HTMLDivElement>('refresh-banner').hidden = false;
}

export function hideRefreshBanner(): void {
  byId<HTMLDivElement>('refresh-banner').hidden = true;
}

// Theme management (dark / light / system) synced across tabs
export function applyTheme(pref: string | null): void {
  const val: ThemePreference = pref === 'light' || pref === 'dark' || pref === 'system' ? pref : 'dark';
  const meta = document.querySelector<HTMLMetaElement>('meta[name="color-scheme"]');
  if (meta) {
    meta.content = val === 'system' ? 'light dark' : val;
  }
  document.querySelectorAll<HTMLButtonElement>('.theme-btn').forEach((btn) => {
    btn.setAttribute('aria-pressed', String(btn.dataset.theme === val));
  });
}

export function initTheme(): void {
  let stored: string | null = 'dark';
  try {
    stored = localStorage.getItem(THEME_KEY) ?? 'dark';
  } catch {
    stored = 'dark';
  }
  applyTheme(stored);

  document.querySelectorAll<HTMLButtonElement>('.theme-btn').forEach((btn) => {
    btn.addEventListener('click', () => {
      const next = btn.dataset.theme ?? 'dark';
      try {
        localStorage.setItem(THEME_KEY, next);
      } catch {
        // Ignore storage restrictions; apply theme in memory regardless.
      }
      applyTheme(next);
    });
  });

  window.addEventListener('storage', (ev: StorageEvent) => {
    if (ev.key === THEME_KEY) {
      applyTheme(ev.newValue ?? 'dark');
    }
  });
}

export async function copyText(text: string): Promise<boolean> {
  try {
    await navigator.clipboard.writeText(text);
    return true;
  } catch {
    return false;
  }
}

export function bindSecretToggleDelegation(): void {
  document.addEventListener('click', (ev: MouseEvent) => {
    if (!(ev.target instanceof Element)) return;
    const btn = ev.target.closest<HTMLButtonElement>('button[data-toggle-secret]');
    if (!btn) return;
    const targetId = btn.dataset.toggleSecret;
    if (!targetId) return;
    const target = document.getElementById(targetId);
    if (!(target instanceof HTMLInputElement)) return;
    const show = target.type === 'password';
    target.type = show ? 'text' : 'password';
    btn.setAttribute('aria-pressed', String(show));
    btn.setAttribute('aria-label', show ? '隐藏密钥' : '显示密钥');
  });
}
