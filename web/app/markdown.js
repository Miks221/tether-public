// A small, deliberately text-only Markdown renderer for conversation messages.
// No HTML is interpreted and only web/mail links navigate. A link to a local
// file (file:// or an absolute path) is a span.md-file, never an <a>. A
// picture of a local file, ![alt](path) as Cursor shows one, is a card
// (images.js loads it from the node); a picture on the web stays text.
import { el } from "./dom.js";

// localImage is the path of a picture the node may hold, or "".
function localImage(target) {
  if (/^(?:https?|data|blob|mailto):/i.test(target)) return "";
  if (/^[a-z][a-z0-9+.-]*:\/\//i.test(target) && !/^file:\/\//i.test(target)) return "";
  return /\.(?:png|jpe?g|gif|webp)$/i.test(target) ? target : "";
}

function imageCard(alt, path) {
  const name = path.replace(/^file:\/\//i, "").split(/[\\/]/).pop() || path;
  return el("span", { class: "md-image", "data-src": path, title: path },
    el("span", { class: "md-image-label" }, alt || name),
    el("span", { class: "md-image-status" }, alt && alt !== name ? name : ""));
}

// fileTarget is a markdown link to a file on the computer: file://, an
// absolute Unix or Windows path, or a home path. Protocol-relative //host
// and other schemes are not.
function fileTarget(target) {
  if (typeof target !== "string" || !target) return false;
  if (/^file:\/\//i.test(target)) return true;
  // A Windows drive looks like a URI scheme (`C:`); it has to win that check.
  if (/^[a-zA-Z]:[\\/]/.test(target)) return true;
  if (/^[a-z][a-z0-9+.-]*:/i.test(target)) return false;
  return (target.startsWith("/") && !target.startsWith("//")) || target.startsWith("~/");
}

function fileTitle(target) {
  let p = String(target);
  if (/^file:\/\//i.test(p)) p = p.slice("file://".length);
  try {
    p = decodeURIComponent(p);
  } catch {
    // the path stays as written
  }
  return p;
}

function inline(text, depth = 0) {
  if (depth > 6) return [document.createTextNode(text)];
  const nodes = [];
  const tokens = /\\([\\`*_[\]~])|`([^`\n]+)`|!\[([^\[\]\n]*)\]\(<?([^\s()<>[\]]+)>?\)|\[([^\[\]\n]+)\]\(([^\s()[\]]+)\)|\*\*([^*]+)\*\*|(?<![\p{L}\p{N}_])__([^_]+)__(?![\p{L}\p{N}_])|~~([^~]+)~~|\*([^*\n]+)\*|(?<![\p{L}\p{N}_])_([^_\n]+)_(?![\p{L}\p{N}_])/gu;
  let start = 0;
  for (const m of text.matchAll(tokens)) {
    if (m.index > start) nodes.push(document.createTextNode(text.slice(start, m.index)));
    if (m[1]) nodes.push(document.createTextNode(m[1]));
    else if (m[2]) nodes.push(el("code", {}, m[2]));
    else if (m[4] !== undefined) {
      const path = localImage(m[4]);
      nodes.push(path ? imageCard(m[3], path) : document.createTextNode(m[0]));
    } else if (m[5]) {
      const file = m[6].replace(/^<(.+)>$/, "$1");
      let url;
      try { url = new URL(m[6]); } catch { /* Local paths stay readable text. */ }
      // An agent cited the way Cursor cites one: [title](<agent id>). The page
      // paints it as a link and opens the card; anything else stays text.
      const agent = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.exec(m[6]);
      if (agent) {
        nodes.push(el("button", { type: "button", class: "agent-cite", "data-agent": agent[0].toLowerCase(), "aria-haspopup": "dialog" }, ...inline(m[5], depth + 1)));
      } else if (/\.html?$/i.test(file) && (fileTarget(file) || !/^(?:[a-z][a-z0-9+.-]*:|[\\/]{2})/i.test(file))) {
        nodes.push(el("span", { class: "md-file", title: fileTitle(file), "data-preview": file }, ...inline(m[5], depth + 1)));
      } else if (fileTarget(m[6])) {
        nodes.push(el("span", { class: "md-file", title: fileTitle(m[6]) }, ...inline(m[5], depth + 1)));
      } else if (url && ["https:", "http:", "mailto:"].includes(url.protocol) && !m[6].startsWith("//")) {
        // Protocol-relative //host is a relative URL; a base would make it http(s) and clickable.
        nodes.push(el("a", { href: url.href, target: "_blank", rel: "noopener noreferrer" }, ...inline(m[5], depth + 1)));
      } else nodes.push(document.createTextNode(m[0]));
    } else {
      const value = m[7] || m[8] || m[9] || m[10] || m[11];
      nodes.push(el(m[7] || m[8] ? "strong" : m[9] ? "del" : "em", {}, ...inline(value, depth + 1)));
    }
    start = m.index + m[0].length;
  }
  if (start < text.length) nodes.push(document.createTextNode(text.slice(start)));
  return nodes;
}

const item = (line) => /^(\s*)([-+*]|\d+[.)])\s+(.+)$/.exec(line);
const fence = (line) => /^\s{0,3}(`{3,}|~{3,})(.*)$/.exec(line);
const heading = (line) => /^ {0,3}(#{1,6})\s+(.+?)(?:\s+#+)?$/.exec(line);
const rule = (line) => /^\s{0,3}(?:\*\s*){3,}$|^\s{0,3}(?:-\s*){3,}$|^\s{0,3}(?:_\s*){3,}$/.test(line);
const cells = (line) => line.trim().replace(/^\|/, "").replace(/\|$/, "").split("|").map((s) => s.trim());
const tableStart = (lines, i) => lines[i]?.includes("|") && lines[i + 1]?.includes("|") && cells(lines[i + 1]).every((s) => /^:?-{3,}:?$/.test(s));

export function markdown(text, depth = 0) {
  // Very large messages and deeply nested quotes remain text; rendering stays bounded.
  if (depth > 6 || text.length > 200000) return [el("p", {}, text)];
  const lines = text.replace(/\r\n?/g, "\n").split("\n");
  if (lines.length > 2048) return [el("p", {}, text)];
  const nodes = [];
  let tableCells = 0;
  for (let i = 0; i < lines.length;) {
    const line = lines[i];
    if (!line.trim()) { i++; continue; }
    const f = fence(line), h = heading(line), first = item(line);
    if (f) {
      const code = [];
      i++;
      while (i < lines.length) {
        const end = fence(lines[i]);
        if (end && end[1][0] === f[1][0] && end[1].length >= f[1].length && !end[2].trim()) { i++; break; }
        code.push(lines[i++]);
      }
      nodes.push(el("pre", {}, el("code", {}, code.join("\n"))));
    } else if (h) {
      nodes.push(el(`h${h[1].length}`, {}, ...inline(h[2])));
      i++;
    } else if (rule(line)) {
      nodes.push(el("hr"));
      i++;
    } else if (/^\s{0,3}>/.test(line)) {
      const quote = [];
      while (i < lines.length && /^\s{0,3}>/.test(lines[i])) quote.push(lines[i++].replace(/^\s{0,3}> ?/, ""));
      nodes.push(el("blockquote", {}, ...markdown(quote.join("\n"), depth + 1)));
    } else if (tableStart(lines, i)) {
      const titles = cells(line);
      let end = i + 2;
      while (end < lines.length && lines[end].trim() && lines[end].includes("|")) end++;
      tableCells += titles.length * (end - i - 1);
      // Ragged rows must not multiply a small message into millions of empty cells.
      if (titles.length > 32 || tableCells > 2048) return [el("p", {}, text)];
      const body = el("tbody");
      i += 2;
      while (i < lines.length && lines[i].trim() && lines[i].includes("|")) {
        const row = cells(lines[i++]);
        body.append(el("tr", {}, ...titles.map((_, col) => el("td", {}, ...inline(row[col] || "")))));
      }
      nodes.push(el("div", { class: "markdown-table", tabindex: "0", role: "region", "aria-label": "表格" }, el("table", {}, el("thead", {}, el("tr", {}, ...titles.map((s) => el("th", { scope: "col" }, ...inline(s))))), body)));
    } else if (first) {
      const ordered = /^\d/.test(first[2]);
      const list = el(ordered ? "ol" : "ul", ordered ? { start: parseInt(first[2], 10) } : {});
      while (i < lines.length) {
        const entry = item(lines[i]);
        if (!entry || entry[1].length !== first[1].length || /^\d/.test(entry[2]) !== ordered) break;
        const content = [entry[3]];
        i++;
        while (i < lines.length && lines[i].trim() && /^\s+/.test(lines[i]) && (lines[i].match(/^\s*/)[0].length > first[1].length)) {
          content.push(lines[i++].slice(first[1].length + 2));
        }
        list.append(el("li", {}, ...markdown(content.join("\n"), depth + 1)));
      }
      nodes.push(list);
    } else {
      const paragraph = [line];
      i++;
      while (i < lines.length && lines[i].trim() && !fence(lines[i]) && !heading(lines[i]) && !rule(lines[i]) && !item(lines[i]) && !tableStart(lines, i) && !/^\s{0,3}>/.test(lines[i])) paragraph.push(lines[i++]);
      nodes.push(el("p", {}, ...inline(paragraph.join("\n"))));
    }
  }
  return nodes;
}
