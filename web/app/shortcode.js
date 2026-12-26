// Model shortcode at the start of a message. The same rules as
// internal/shortcode, against the same family table
// (shortcode-families.json) and the same vectors. The composer calls
// resolve with the conversation's model list and reads the result.
//
// A code is a family code, version digits, an optional effort code and an
// optional trailing f. The token is lowercase and contains a digit. It is
// the first word of the first line, or the second word when the first is
// approve. It applies only when the catalog has that family and version
// and offers the effort and the fast bit.
//
// The fenced block below is also embedded in the Cursor engine patch, so it
// stays free of module loading and network calls.

// tether:core-begin
const EFFORTS = {
  n: "none",
  min: "minimal",
  l: "low",
  m: "medium",
  h: "high",
  xh: "xhigh",
  max: "max",
  u: "ultra",
};

const DEFAULT_EFFORT_PARAM = "effort";

let table = null;

// useFamilies installs the family table (the JSON object).
export function useFamilies(data) {
  table = compile(data);
}

// parse reports the shortcode at the start of text, or {ok:false}.
export function parse(text) {
  if (!table) return { ok: false };
  const found = parseAt(text);
  if (!found) return { ok: false };
  return {
    ok: true,
    token: found.code.token,
    family: found.code.family,
    version: found.code.version,
    effort: found.code.effort,
    fast: found.code.fast,
  };
}

// resolve matches the shortcode to catalog, an array of model rows (the
// node cursor.models shape, the raw catalog shape, or the picker's
// camelCase). When it does not apply, text is unchanged.
export function resolve(text, catalog) {
  const out = { applies: false, text, model: "", effort: "", effort_param: "", fast: null };
  if (!table) return out;
  const found = parseAt(text);
  if (!found) return out;
  const model = lookup(catalog, found.code.family, found.code.version);
  if (!model) return out;
  let effort = "";
  if (found.code.effort) {
    if (!model.efforts.includes(found.code.effort)) return out;
    effort = found.code.effort;
  } else if (model.defaultEffort) {
    if (model.efforts.length && !model.efforts.includes(model.defaultEffort)) return out;
    effort = model.defaultEffort;
  }
  if (found.code.fast && !model.fast) return out;
  let param = "";
  if (effort) param = model.effortParam || DEFAULT_EFFORT_PARAM;
  return {
    applies: true,
    text: strip(text, found.start, found.end),
    model: model.id,
    effort,
    effort_param: param,
    fast: model.fast ? found.code.fast : null,
  };
}

// choice is the picker choice() object, or null when the code does not apply.
export function choice(result) {
  if (!result || !result.applies) return null;
  const c = { model: result.model };
  if (result.effort) c.effort = result.effort;
  if (result.fast !== null && result.fast !== undefined) c.fast = result.fast;
  return c;
}

function compile(data) {
  if (!data || !Array.isArray(data.efforts) || data.efforts.length !== Object.keys(EFFORTS).length) {
    throw new Error("shortcode: family table");
  }
  const seenEffort = new Set();
  const efforts = data.efforts.map((e) => {
    if (EFFORTS[e.code] !== e.name || seenEffort.has(e.code)) throw new Error("shortcode: effort " + e.code);
    seenEffort.add(e.code);
    return { code: e.code, name: e.name };
  });
  if (!Array.isArray(data.families) || data.families.length === 0) throw new Error("shortcode: family table");
  const seen = new Set();
  const families = data.families.map((f) => {
    if (!letters(f.code) || !f.name || !Array.isArray(f.match) || f.match.length === 0 || seen.has(f.code)) {
      throw new Error("shortcode: family " + f.code);
    }
    seen.add(f.code);
    const words = [...f.match, ...(f.exclude || []), ...(f.version_prefix || [])];
    for (const w of words) {
      if (!letters(w)) throw new Error("shortcode: family " + f.code);
    }
    return {
      code: f.code,
      name: f.name,
      match: f.match.slice(),
      exclude: (f.exclude || []).slice(),
      versionPrefix: (f.version_prefix || []).slice(),
    };
  });
  const ignore = (data.ignore || []).slice();
  for (const w of ignore) {
    if (!letters(w)) throw new Error("shortcode: ignore " + w);
  }
  families.sort((a, b) => b.code.length - a.code.length || (a.code < b.code ? -1 : a.code > b.code ? 1 : 0));
  efforts.sort((a, b) => b.code.length - a.code.length || (a.code < b.code ? -1 : a.code > b.code ? 1 : 0));
  return { families, efforts, ignore };
}

function letters(s) {
  return typeof s === "string" && /^[a-z]+$/.test(s);
}

function parseAt(text) {
  const loc = locate(text);
  if (!loc) return null;
  const code = parseToken(loc.token);
  if (!code) return null;
  return { code, start: loc.start, end: loc.end };
}

function parseToken(token) {
  if (!/^[a-z0-9]+$/.test(token) || !/[0-9]/.test(token)) return null;
  for (const f of table.families) {
    if (!token.startsWith(f.code)) continue;
    const rest = token.slice(f.code.length);
    let i = 0;
    while (i < rest.length && rest.charCodeAt(i) >= 48 && rest.charCodeAt(i) <= 57) i++;
    if (i === 0) continue;
    const tail = splitTail(rest.slice(i));
    if (!tail) continue;
    return { token, family: f.code, version: rest.slice(0, i), effort: tail.effort, fast: tail.fast };
  }
  return null;
}

function splitTail(tail) {
  if (tail === "") return { effort: "", fast: false };
  if (tail === "f") return { effort: "", fast: true };
  for (const e of table.efforts) {
    if (tail === e.code) return { effort: e.name, fast: false };
    if (tail.length === e.code.length + 1 && tail.startsWith(e.code) && tail.endsWith("f")) {
      return { effort: e.name, fast: true };
    }
  }
  return null;
}

function locate(text) {
  let i = skipLineSpace(text, 0);
  if (i >= text.length || text[i] === "\n") return null;
  let word = wordAt(text, i);
  if (isApprove(word.word)) {
    const k = skipLineSpace(text, word.end);
    if (k === word.end || k >= text.length || text[k] === "\n") return null;
    i = k;
    word = wordAt(text, i);
  }
  if (!word.word) return null;
  return { start: i, end: word.end, token: word.word };
}

function strip(text, start, end) {
  let k = end;
  while (k < text.length && isSpace(text[k])) k++;
  return text.slice(0, start) + text.slice(k);
}

function skipLineSpace(text, i) {
  while (i < text.length && isSpace(text[i]) && text[i] !== "\n") i++;
  return i;
}

function wordAt(text, i) {
  let j = i;
  while (j < text.length && !isSpace(text[j])) j++;
  return { word: text.slice(i, j), end: j };
}

function isApprove(word) {
  return word.length === 7 && word.toLowerCase() === "approve";
}

function isSpace(ch) {
  return ch === " " || ch === "\t" || ch === "\n" || ch === "\v" || ch === "\f" || ch === "\r";
}

function lookup(catalog, family, digits) {
  const models = Array.isArray(catalog) ? catalog : [];
  let found = null;
  let n = 0;
  for (const row of models) {
    const model = adapt(row);
    if (!model.id || model.hidden || model.maxOnly || model.needsConfirmation) continue;
    const hit = modelIdent(model);
    if (!hit || hit.family !== family || hit.digits !== digits) continue;
    n++;
    found = model;
  }
  return n === 1 ? found : null;
}

function adapt(row) {
  if (!row || typeof row !== "object") return { id: "" };
  const efforts = Array.isArray(row.efforts) && row.efforts.length ? row.efforts : row.efforts_non_max;
  let fast = false;
  if (typeof row.fast === "boolean") fast = row.fast;
  else if (typeof row.fast_non_max === "boolean") fast = row.fast_non_max;
  return {
    id: typeof row.id === "string" ? row.id : "",
    display: typeof row.display === "string" && row.display ? row.display : typeof row.label === "string" ? row.label : "",
    efforts: Array.isArray(efforts) ? efforts.filter((e) => typeof e === "string") : [],
    defaultEffort: typeof row.default_effort === "string" && row.default_effort ? row.default_effort : typeof row.defaultEffort === "string" ? row.defaultEffort : "",
    effortParam: typeof row.effort_param === "string" && row.effort_param ? row.effort_param : typeof row.effortParam === "string" ? row.effortParam : "",
    fast,
    maxOnly: row.max_only === true || row.maxOnly === true,
    needsConfirmation: row.needs_confirmation === true || row.needsConfirmation === true,
    hidden: row.hidden === true,
  };
}

function modelIdent(model) {
  const id = identify(model.id);
  if (id.status === "match") return id;
  if (id.status === "junk") return null;
  const display = identify(model.display);
  return display.status === "match" ? display : null;
}

function identify(s) {
  const toks = tokenize(s);
  const vers = [];
  let longDigit = false;
  toks.forEach((tok, i) => {
    if (versionDigits(tok)) vers.push(i);
    else if (/^[0-9]+$/.test(tok)) longDigit = true;
  });
  if (longDigit || vers.length > 1) return { status: "junk" };
  if (vers.length === 0) return { status: "none" };
  const vi = vers[0];
  const digits = versionDigits(toks[vi]);
  const words = new Set();
  toks.forEach((tok, i) => {
    if (i !== vi) words.add(tok);
  });
  const before = vi > 0 ? toks[vi - 1] : "";
  const hits = table.families.filter((f) => hasAll(words, f.match) && !hasAny(words, f.exclude));
  if (hits.length === 0) return { status: "none" };
  const best = pickFamily(hits);
  if (!best) return { status: "junk" };
  const used = new Set(best.match);
  for (const w of words) {
    if (used.has(w) || table.ignore.includes(w)) continue;
    if (w === before && best.versionPrefix.includes(w)) continue;
    return { status: "junk" };
  }
  return { status: "match", family: best.code, digits };
}

function pickFamily(hits) {
  let best = hits[0];
  let ties = 1;
  for (const f of hits.slice(1)) {
    const c = compareFamily(f, best);
    if (c > 0) {
      best = f;
      ties = 1;
    } else if (c === 0) ties++;
  }
  return ties > 1 ? null : best;
}

function compareFamily(a, b) {
  if (a.match.length !== b.match.length) return a.match.length > b.match.length ? 1 : -1;
  if (a.code.length !== b.code.length) return a.code.length > b.code.length ? 1 : -1;
  return 0;
}

function tokenize(s) {
  s = String(s || "").toLowerCase().replace(/(^|[^0-9])(\d{1,2})-(\d{1,2})([^0-9]|$)/g, "$1$2.$3$4");
  const out = [];
  let i = 0;
  while (i < s.length) {
    const c = s.charCodeAt(i);
    if (c >= 48 && c <= 57) {
      let j = i;
      while (j < s.length && s.charCodeAt(j) >= 48 && s.charCodeAt(j) <= 57) j++;
      if (j < s.length && s[j] === "." && j + 1 < s.length && s.charCodeAt(j + 1) >= 48 && s.charCodeAt(j + 1) <= 57) {
        j++;
        while (j < s.length && s.charCodeAt(j) >= 48 && s.charCodeAt(j) <= 57) j++;
      }
      out.push(s.slice(i, j));
      i = j;
      continue;
    }
    if (c >= 97 && c <= 122) {
      let j = i;
      while (j < s.length && s.charCodeAt(j) >= 97 && s.charCodeAt(j) <= 122) j++;
      out.push(s.slice(i, j));
      i = j;
      continue;
    }
    i++;
  }
  return out;
}

function versionDigits(tok) {
  const parts = tok.split(".");
  if (parts.length === 0 || parts.length > 2) return "";
  for (const p of parts) {
    if (p.length < 1 || p.length > 2 || !/^[0-9]+$/.test(p)) return "";
  }
  return tok.replace(".", "");
}

function hasAll(words, need) {
  return need.every((n) => words.has(n));
}

function hasAny(words, bad) {
  return bad.some((n) => words.has(n));
}
// tether:core-end

// loadFamilies fetches the table next to this module, keeping the shell
// version query so the request matches the precached address.
export async function loadFamilies() {
  const here = new URL(import.meta.url);
  const url = new URL("./shortcode-families.json", here);
  if (here.search) url.search = here.search;
  const res = await fetch(url);
  if (!res.ok) throw new Error("shortcode: family table " + res.status);
  useFamilies(await res.json());
}
