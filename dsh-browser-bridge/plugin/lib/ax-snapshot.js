/**
 * Compact Playwright-style Accessibility Tree snapshot builder with numbered interactive refs (@e1, @e2...).
 * Automatically redacts password input values so secrets never enter the LLM context.
 */

const INTERACTIVE_ROLES = new Set([
  'button',
  'link',
  'textbox',
  'searchbox',
  'combobox',
  'listbox',
  'option',
  'checkbox',
  'radio',
  'switch',
  'slider',
  'spinbutton',
  'tab',
  'menuitem',
  'menuitemcheckbox',
  'menuitemradio',
  'treeitem',
]);

const STRUCTURAL_ROLES = new Set([
  'RootWebArea',
  'main',
  'navigation',
  'banner',
  'contentinfo',
  'complementary',
  'form',
  'region',
  'dialog',
  'alertdialog',
  'alert',
  'heading',
  'list',
  'listitem',
  'table',
  'row',
  'cell',
  'columnheader',
  'StaticText',
  'img',
]);

function getProp(node, name) {
  if (!Array.isArray(node.properties)) return undefined;
  const found = node.properties.find((p) => p.name === name);
  return found?.value?.value;
}

function isPasswordNode(node) {
  const role = node.role?.value || '';
  if (role === 'password') return true;
  const name = String(node.name?.value || '').toLowerCase();
  if (getProp(node, 'password') === true) return true;
  const domType = String(getProp(node, 'type') || '').toLowerCase();
  if (domType === 'password') return true;
  if ((role === 'textbox' || role === 'generic') && /\bpassword\b|密码/i.test(name) && node.value?.value) {
    return true;
  }
  return false;
}

/**
 * Convert CDP Accessibility.getFullAXTree nodes into a compact indented text tree
 * plus a ref -> metadata map (`@e1` -> `{ backendDOMNodeId, role, name }`).
 */
export function buildAccessibilitySnapshot(axNodes, { maxLines = 400 } = {}) {
  const nodes = Array.isArray(axNodes) ? axNodes : [];
  const byId = new Map();
  for (const n of nodes) {
    if (n?.nodeId) byId.set(n.nodeId, n);
  }

  const root = nodes.find((n) => !n.parentId) || nodes[0];
  if (!root) {
    return { snapshot: '(empty accessibility tree)', refs: new Map(), truncated: false };
  }

  const lines = [];
  const refs = new Map();
  let nextRef = 1;
  let truncated = false;

  function visit(nodeId, depth) {
    if (lines.length >= maxLines) {
      truncated = true;
      return;
    }
    const node = byId.get(nodeId);
    if (!node) return;

    const role = String(node.role?.value || '');
    const ignored = Boolean(node.ignored);
    const name = typeof node.name?.value === 'string' ? node.name.value.trim().replace(/\s+/g, ' ') : '';
    const rawValue = node.value?.value !== undefined ? String(node.value.value) : '';
    const isPassword = isPasswordNode(node);
    const displayValue = isPassword ? (rawValue ? '[REDACTED_PASSWORD]' : '') : rawValue.slice(0, 120);

    const isInteractive = !ignored && INTERACTIVE_ROLES.has(role);
    const keepLine =
      !ignored &&
      (isInteractive ||
        (STRUCTURAL_ROLES.has(role) && (name.length > 0 || displayValue.length > 0 || role === 'RootWebArea' || role === 'dialog' || role === 'form')));

    let nextDepth = depth;
    if (keepLine) {
      const indent = '  '.repeat(Math.min(depth, 10));
      let refTag = '';
      if (isInteractive && typeof node.backendDOMNodeId === 'number') {
        const ref = `@e${nextRef++}`;
        refTag = `[${ref}] `;
        refs.set(ref, {
          ref,
          backendDOMNodeId: node.backendDOMNodeId,
          role,
          name,
          isPassword,
        });
      }
      const attrs = [];
      if (isPassword) attrs.push('type=password');
      if (getProp(node, 'disabled') === true) attrs.push('disabled');
      if (getProp(node, 'checked') === 'true' || getProp(node, 'checked') === true) attrs.push('checked');
      if (getProp(node, 'expanded') === true) attrs.push('expanded');
      if (getProp(node, 'focused') === true) attrs.push('focused');

      const namePart = name ? ` "${name.slice(0, 140)}"` : '';
      const valPart = displayValue ? ` value="${displayValue}"` : '';
      const attrPart = attrs.length > 0 ? ` (${attrs.join(', ')})` : '';
      lines.push(`${indent}- ${refTag}${role}${namePart}${valPart}${attrPart}`);
      nextDepth = depth + 1;
    }

    if (Array.isArray(node.childIds)) {
      for (const childId of node.childIds) {
        visit(childId, nextDepth);
        if (truncated) break;
      }
    }
  }

  visit(root.nodeId, 0);
  if (truncated) {
    lines.push(`... (truncated at ${maxLines} lines)`);
  }

  return {
    snapshot: lines.join('\n'),
    refs,
    truncated,
  };
}
