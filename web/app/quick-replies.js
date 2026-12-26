// Reply chips come only from the configured suggestion model.

import { assistantMarkdown } from "./bubbles.js";
import { el } from "./dom.js";

const MAX_LEN = 60;

export function lastAssistantPlain(thread) {
  if (!thread) return "";
  const nodes = thread.querySelectorAll(".bubble.assistant, .bubble.assistant.markdown");
  for (let i = nodes.length - 1; i >= 0; i--) {
    const t = assistantMarkdown(nodes[i]);
    if (t) return t;
  }
  return "";
}

// A chip shows bold and code; a link keeps its words and every other mark
// only its text, since a chip is one button and sends plain text.
const MARKS = /\\([\\`*_[\]~])|`([^`\n]+)`|!?\[([^\[\]\n]+)\]\([^\s()]*\)|\*\*([^*]+)\*\*|(?<![\p{L}\p{N}_])__([^_]+)__(?![\p{L}\p{N}_])|~~([^~]+)~~|\*([^*\n]+)\*|(?<![\p{L}\p{N}_])_([^_\n]+)_(?![\p{L}\p{N}_])/gu;

// Keep literal punctuation (e.g. *args); only bold, code and links are styled.
function chipParts(s) {
  const t = String(s || "").replace(/\s+/g, " ").trim().replace(/^(?:#{1,6}\s+|>\s*|\[[ xX]\]\s+)/, "");
  const runs = [];
  let start = 0;
  for (const m of t.matchAll(MARKS)) {
    if (m.index > start) runs.push({ text: t.slice(start, m.index) });
    if (m[2]) runs.push({ text: m[2], code: true });
    else if (m[3]) runs.push({ text: m[3] });
    else if (m[4]) runs.push({ text: m[4], strong: true });
    else runs.push({ text: m[0] });
    start = m.index + m[0].length;
  }
  if (start < t.length) runs.push({ text: t.slice(start) });
  const parts = [];
  let left = MAX_LEN;
  for (const r of runs) {
    const chars = [...r.text];
    if (chars.length > left) {
      if (left > 0) parts.push({ ...r, text: chars.slice(0, left).join("") });
      return { parts, cut: true };
    }
    parts.push(r);
    left -= chars.length;
  }
  return { parts, cut: false };
}

// Only replace the chips, preserving focus on the disclosure and AI switch.
// A chip sends the text it shows, marks and the cut-off ellipsis left out.
export function paintQuickReplies(row, replies, onPick) {
  if (!row) return;
  const chips = [];
  const sent = new Set();
  for (const raw of replies || []) {
    const { parts, cut } = chipParts(raw);
    const text = parts.map(p => p.text).join("").trim();
    if (!text || sent.has(text)) continue;
    sent.add(text);
    const runs = parts.map((p) => (p.strong ? el("strong", {}, p.text) : p.code ? el("code", {}, p.text) : p.text));
    const btn = el("button", { type: "button", class: "quick-reply ai", "data-text": text },
      el("span", { class: "quick-reply-text" }, runs, cut ? "…" : ""));
    btn.addEventListener("click", () => onPick(btn.dataset.text || ""));
    chips.push(btn);
  }
  row.replaceChildren(...chips);
}
