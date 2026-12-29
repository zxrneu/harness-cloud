/**
 * Dual-layer security guardrail engine shared by both `native` and `cdp-relay` modes:
 * - Layer 1: verifies extension-reported hard capability toggles (fail-closed)
 * - Layer 2: classifies action risk and invokes DSH `ctx.approval.request()` for medium/high risk actions
 */
import {
  BridgeErrorCode,
  checkCdpMethodAllowed,
  isCdpMethodCookie,
  isCdpMethodEval,
} from './protocol.js';

const SENSITIVE_ACTION_RE =
  /\b(pay|checkout|purchase|buy\s+now|delete|remove|destroy|drop|transfer|wire|submit\s+order|confirm\s+payment|revoke|grant\s+admin)\b|(支付|付款|下单|提交订单|确认转账|转账|删除|清空|注销|确认提交)/i;

const SENSITIVE_DOMAIN_RE =
  /(bank|paypal|stripe|alipay|wechatpay|checkout|billing|admin\.|console\.aws|console\.cloud\.google)/i;

export class GuardrailEngine {
  constructor({ approvalService = null, approvalPolicy = 'ask' } = {}) {
    this.approvalService = approvalService;
    this.approvalPolicy = approvalPolicy; // 'ask' | 'strict' | 'off'
  }

  /**
   * Decide whether a click/submit on a given label or URL needs human-in-the-loop confirmation.
   */
  isSensitiveInteraction({ label = '', url = '' }) {
    if (typeof label === 'string' && SENSITIVE_ACTION_RE.test(label)) {
      return { sensitive: true, reason: `target element matches sensitive action ("${label.slice(0, 80)}")` };
    }
    if (typeof url === 'string' && SENSITIVE_DOMAIN_RE.test(url)) {
      return { sensitive: true, reason: `target page matches sensitive domain ("${url.slice(0, 100)}")` };
    }
    return { sensitive: false };
  }

  /**
   * Enforce Layer 1 (extension capability check) + Layer 2 (DSH ctx.approval.request) for a native tool call.
   */
  async enforceTool({ capabilities, risk = 'low', requiredCapability = null, toolName, reason, exec }) {
    if (requiredCapability && !capabilities?.[requiredCapability]) {
      const err = new Error(
        `Action blocked: "${requiredCapability}" is disabled in the Chrome extension popup. Enable it in DSH Browser Bridge settings to allow this operation.`,
      );
      err.code = BridgeErrorCode.CAPABILITY_DISABLED;
      throw err;
    }

    const needsApproval =
      this.approvalPolicy === 'strict'
        ? risk !== 'low'
        : this.approvalPolicy === 'ask' && (risk === 'high' || risk === 'medium');

    if (!needsApproval) {
      return { allowed: true };
    }

    return this._requestApproval({ toolName, reason, exec });
  }

  /**
   * Enforce Layer 1 + Layer 2 on raw CDP commands traversing `cdp-relay`.
   */
  async enforceCdpCommand({ capabilities, method, params, exec }) {
    const capCheck = checkCdpMethodAllowed(method, capabilities, { params });
    if (!capCheck.allowed) {
      const err = new Error(capCheck.reason);
      err.code = capCheck.code;
      throw err;
    }

    const isHighRisk = isCdpMethodEval(method) || isCdpMethodCookie(method) || method === 'DOM.setFileInputFiles';
    if (!isHighRisk || this.approvalPolicy === 'off') {
      return { allowed: true };
    }

    return this._requestApproval({
      toolName: `browser_cdp:${method}`,
      reason: `Allow remote browser CDP command "${method}" on your local Chrome tab?`,
      exec,
    });
  }

  async _requestApproval({ toolName, reason, exec }) {
    if (!this.approvalService || typeof this.approvalService.request !== 'function') {
      const err = new Error(`Approval required for "${toolName}" (${reason}), but no DSH approval service is available (fail-closed).`);
      err.code = BridgeErrorCode.APPROVAL_UNAVAILABLE;
      throw err;
    }

    const decision = await this.approvalService.request({
      agent: exec?.agent,
      toolName,
      callId: exec?.callId,
      reason,
      signal: exec?.signal,
    });

    if (decision !== 'allowed-once') {
      const err = new Error(`User approval for "${toolName}" did not grant access (outcome: ${decision}).`);
      err.code = decision === 'unavailable' ? BridgeErrorCode.APPROVAL_UNAVAILABLE : BridgeErrorCode.APPROVAL_DENIED;
      throw err;
    }
    return { allowed: true };
  }
}
