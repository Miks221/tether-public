const components = {
  card: "tone-card",
  "plugin-card": "tone-card",
  "tools-danger-card": "tone-card",
  "subagent-card": "tone-card",
  "card-head": "tone-card-header",
  "card-scroll": "tone-card-body",
  "confirm-actions": "tone-card-footer",
  head: "tone-section-header",
  "list-head": "tone-toolbar",
  "status-tabs": "tone-tabs-list",
  "status-tab": "tone-tabs-trigger",
  "menu-select-trigger": "tone-select-trigger",
  "menu-select-menu": "tone-select-content",
  "menu-select-option": "tone-select-item",
  "model-option": "tone-select-item",
  "workspace-option": "tone-select-item",
  "directory-item": "tone-select-item",
  "host-option": "tone-select-item",
  "workspace-trigger": "tone-select-trigger",
  "local-dialog": "tone-dialog-content",
  "dialog-actions": "tone-dialog-footer",
  "workspace-dialog-head": "tone-dialog-header",
  "device-pop": "tone-callout",
  "usage-pop": "tone-popover-content",
  "device-computer": "tone-card",
  "device-local": "tone-card",
  "host-segments": "tone-segmented",
  "list-hosts": "tone-segmented",
  "launch-host": "tone-segmented",
  "host-segment": "tone-segmented-item",
  "ui-switch": "tone-btn",
  "model-choices": "tone-stack",
  "workspace-choices": "tone-stack",
  "tools-group": "tone-section",
  "motion-setting-row": "tone-settings-row",
  "device-row": "tone-settings-row",
  "switch-thumb": "tone-switch-thumb",
  badge: "tone-badge",
  "form-error": "tone-callout",
  "patch-alert": "tone-callout",
  "thread-partial": "tone-callout",
  "thread-offline": "tone-callout",
  empty: "tone-empty-state",
  fingerprint: "tone-code",
  "new-chat-form": "tone-stack",
  "share-form": "tone-stack",
  "plugin-action": "tone-stack",
  "attach-strip": "tone-attachments",
  "attach-item": "tone-attachment",
  "quick-list": "tone-toolbar",
  composer: "tone-prompt-composer",
  "new-prompt": "tone-prompt-composer",
  thread: "tone-chat-thread",
  bubble: "tone-chat-message",
  thought: "tone-reasoning-panel",
  "tool-run": "tone-reasoning-panel",
  approval: "tone-approval-card",
  "molten-card": "tone-approval-card",
};
const applied = new WeakMap();
export const desktopLayout = globalThis.matchMedia?.("(min-width: 960px)");

const specializedButtons = ["quick-caption", "approval-pick", "approval-expand", "approval-tab", "context-toggle", "menu-select-trigger", "menu-select-option", "model-option", "workspace-option", "directory-item", "host-option", "workspace-trigger", "status-tab", "motion-toggle", "patch-check"];
const ghostButtons = ["approval-ignore", "back", "copy-turn", "dock-close", "card-toggle", "card-fold", "workspace-toggle", "refresh-list", "attach-button", "attach-remove", "status-retry", "queue-fold", "queue-chip", "queue-face-act", "usage-gauge", "usage-refresh", "recent-window", "ui-switch", "ask-turn", "node-switch"];
const iconButtons = ["icon-button", "icon", "copy-turn", "dock-close", "attach-remove", "refresh-list", "ask-turn"];

export function toneEnabled() {
  return typeof document !== "undefined" && document.documentElement?.dataset.ui === "tone";
}

export function toneElement(node) {
  if (!toneEnabled() || !node.classList) return node;
  const previous = applied.get(node);
  const before = new Set([...node.classList].filter((name) => !previous?.classes.includes(name)));
  const classes = new Set();
  const attributes = new Map();
  const values = new Map();
  const add = (...names) => names.forEach((name) => { if (!before.has(name)) classes.add(name); });
  const attribute = (name, value) => {
    attributes.set(name, previous?.attributes.has(name) ? previous.attributes.get(name) : node.getAttribute(name));
    values.set(name, value);
  };
  for (const name of before) {
    const mapped = components[name];
    if (mapped) add(...mapped.split(" "));
  }
  const has = (names) => names.some((name) => before.has(name));
  // The desktop dropdown uses menu items; on phones keep the larger button recipe.
  if (desktopLayout?.matches && before.has("node-menu")) add("tone-menu-content");
  if (desktopLayout?.matches && has(["node", "node-add"])) {
    add("tone-menu-item", "tone-focus");
  } else if ((node.tagName === "BUTTON" || (node.tagName === "A" && has(["btn", "ui-switch"]))) && !has(specializedButtons)) {
    add("tone-btn", "tone-focus", "tone-mobile-control");
    attribute("data-variant", has(["danger", "confirm-reject", "ask-stop"]) ? "destructive" : has(["primary", "ask-go", "send-button"]) ? "primary" : has(ghostButtons) ? "ghost" : "secondary");
    attribute("data-size", has(iconButtons) ? "icon-sm" : has(["small"]) ? "sm" : "md");
  }
  if (node.tagName === "INPUT" && !["checkbox", "radio", "range", "file", "hidden"].includes(node.type)) {
    add("tone-input", "tone-field-surface");
  }
  if (node.tagName === "TEXTAREA") add("tone-textarea", "tone-field-surface");
  if (node.tagName === "PRE") add("tone-code-block");
  if (node.tagName === "TABLE") add("tone-table");
  if (classes.has("tone-badge")) {
    attribute("data-tone", has(["bad", "danger"]) ? "destructive" : has(["ask", "warn"]) ? "warning" : "neutral");
  }
  if (classes.has("tone-callout")) attribute("data-tone", has(["form-error"]) ? "destructive" : "warning");
  if (has(["motion-toggle"])) add("tone-switch-control", "tone-focus");
  if (has(["menu-select-trigger", "workspace-trigger", "status-tab"])) add("tone-mobile-control");
  if (classes.has("tone-chat-message")) attribute("data-role", has(["user", "assistant", "tool"]) ? ["user", "assistant", "tool"].find((name) => before.has(name)) : "notice");
  for (const name of previous?.classes || []) {
    if (!classes.has(name) && node.classList.contains(name)) node.classList.remove(name);
  }
  for (const name of classes) if (!node.classList.contains(name)) node.classList.add(name);
  for (const [name, value] of previous?.attributes || []) {
    if (values.has(name)) continue;
    if (value === null) node.removeAttribute(name);
    else node.setAttribute(name, value);
  }
  for (const [name, value] of values) if (node.getAttribute(name) !== value) node.setAttribute(name, value);
  applied.set(node, { classes: [...classes], attributes });
  return node;
}

export function toneTree(root) {
  if (!toneEnabled()) return;
  toneElement(root);
  for (const node of root.querySelectorAll("*")) toneElement(node);
}

export function classicTree(root) {
  for (const node of [root, ...root.querySelectorAll("*")]) {
    const previous = applied.get(node);
    if (!previous) continue;
    node.classList.remove(...previous.classes);
    for (const [name, value] of previous.attributes) {
      if (value === null) node.removeAttribute(name);
      else node.setAttribute(name, value);
    }
    applied.delete(node);
  }
}
