// Shared by tether-shortcode.cjs and the molten-model-chip renderer snippet:
// picker catalog rows, the variant a code picks, and the rich-text strip.
// Needs `core` in scope. Uses no Cursor names.
const EFFORT_PARAMS = ["reasoning_effort", "effort"];
const FAST_PARAMS = ["fast", "speed"];
const FAST_ON = ["true", "fast"];

function str(v) {
  return typeof v === "string" ? v : "";
}

function variantsOf(m) {
  return Array.isArray(m.variants) ? m.variants.filter((v) => v && typeof v === "object") : [];
}

function isMax(v) {
  return v.is_max_mode === true || v.isMaxMode === true;
}

function isDefaultNonMax(v) {
  return v.is_default_non_max_config === true || v.isDefaultNonMaxConfig === true;
}

function valuesOf(v) {
  const list = v.parameter_values || v.parameterValues || v.params || [];
  if (!Array.isArray(list)) return [];
  const out = [];
  for (const p of list) {
    if (!p || typeof p !== "object") continue;
    const id = str(p.id) || str(p.parameter_id) || str(p.parameterId);
    if (!id || p.value === undefined || p.value === null) continue;
    out.push({ id, value: String(p.value) });
  }
  return out;
}

function valueOf(values, id) {
  const hit = values.find((p) => p.id === id);
  return hit ? hit.value : undefined;
}

// adminBlocked: the team disabled one of the variant's parameter values.
function adminBlocked(m, values) {
  const defs = m.parameterDefinitions || m.parameter_definitions;
  if (!Array.isArray(defs)) return false;
  return values.some((p) => {
    const d = defs.find((x) => x && x.id === p.id);
    if (!d) return false;
    const en = d.enumParameter || (d.parameterType && d.parameterType.enumParameter);
    const list = en && en.values;
    return Array.isArray(list) && list.some((x) => x && String(x.value) === p.value && x.blockedByAdminAllowlist === true);
  });
}

// usable: a variant a code may pick without Cursor's confirmation dialog
// or a value the team disabled.
function usable(m, v) {
  return !v.confirmationDialogue && !adminBlocked(m, valuesOf(v));
}

function hiddenModel(m) {
  return m.isHidden === true || m.hidden === true || str(m.cloudMigrateToModel).trim() !== "";
}

function paramIds(m) {
  const ids = [];
  const defs = m.parameterDefinitions || m.parameter_definitions;
  if (Array.isArray(defs)) {
    for (const d of defs) if (d && str(d.id)) ids.push(d.id);
  }
  for (const v of variantsOf(m)) for (const p of valuesOf(v)) ids.push(p.id);
  return ids;
}

// shape turns a picker model into the row core.resolve reads, keeping what
// it needs to pick the variant afterwards.
function shape(m) {
  if (!m || typeof m !== "object" || !str(m.name)) return null;
  const ids = paramIds(m);
  const effortParam = EFFORT_PARAMS.find((id) => ids.includes(id)) || "";
  const fastParam = FAST_PARAMS.find((id) => ids.includes(id)) || "";
  const all = variantsOf(m);
  const nonMax = all.filter((v) => !isMax(v) && usable(m, v));
  const efforts = [];
  let fast = false;
  for (const v of nonMax) {
    const values = valuesOf(v);
    const e = effortParam ? valueOf(values, effortParam) : undefined;
    if (e !== undefined && !efforts.includes(e)) efforts.push(e);
    if (fastParam && FAST_ON.includes(valueOf(values, fastParam))) fast = true;
  }
  const def = nonMax.find(isDefaultNonMax);
  const defaultEffort = def && effortParam ? valueOf(valuesOf(def), effortParam) || "" : "";
  const noNonMax = m.supportsNonMaxMode === false || m.supports_non_max_mode === false || (all.length > 0 && nonMax.length === 0);
  return {
    row: {
      id: m.name,
      display: str(m.clientDisplayName) || str(m.client_display_name),
      efforts,
      default_effort: defaultEffort,
      effort_param: effortParam,
      fast,
      max_only: noNonMax,
      needs_confirmation: !!m.confirmationDialogue,
      hidden: hiddenModel(m),
    },
    effortParam,
    fastParam,
    nonMax,
    def,
    bare: all.length === 0 && ids.length === 0,
  };
}

// params picks the non-Max variant for effort and fast, or null when there
// is none. Parameters the code does not name follow the default variant.
function params(s, effort, fastOn) {
  if (s.bare) return effort === "" && fastOn === null ? [] : null;
  const defaults = s.def ? valuesOf(s.def) : [];
  let best = null;
  let score = -1;
  for (const v of s.nonMax) {
    const values = valuesOf(v);
    if (effort !== "" && valueOf(values, s.effortParam) !== effort) continue;
    if (fastOn !== null && s.fastParam && FAST_ON.includes(valueOf(values, s.fastParam)) !== fastOn) continue;
    let n = 0;
    for (const p of values) if (valueOf(defaults, p.id) === p.value) n++;
    if (n > score) {
      best = values;
      score = n;
    }
  }
  return best;
}

// stripRich removes the same prefix from the first text node of the first
// paragraph. It returns undefined when the document does not line up.
function stripRich(rich, start, end) {
  const prefix = rich.text.slice(0, end);
  let doc;
  try {
    doc = JSON.parse(rich.raw);
  } catch {
    return undefined;
  }
  if (!doc || typeof doc !== "object" || !Array.isArray(doc.content)) return undefined;
  const para = doc.content[0];
  if (!para || para.type !== "paragraph" || !Array.isArray(para.content)) return undefined;
  const node = para.content[0];
  if (!node || node.type !== "text" || typeof node.text !== "string") return undefined;
  if (!node.text.startsWith(prefix)) return stripLine(doc, rich.text, start, end) ? JSON.stringify(doc) : undefined;
  const rest = node.text.slice(0, start) + node.text.slice(end);
  if (rest === "") para.content.splice(0, 1);
  else node.text = rest;
  return JSON.stringify(doc);
}

// stripLine handles a code that ends its first line: the first text node is
// that whole line, followed by a hard break or the end of the paragraph, and
// the next line starts right after the one line break. It edits doc in place
// and reports whether the document lined up.
function stripLine(doc, text, start, end) {
  const nl = text.indexOf("\n", start);
  if (nl < 0 || nl >= end || text.slice(nl + 1, end) !== "") return false;
  const para = doc.content[0];
  const node = para.content[0];
  if (node.text !== text.slice(0, nl)) return false;
  const keep = text.slice(0, start);
  let rest;
  const brk = para.content[1];
  if (brk && brk.type === "hardBreak") {
    para.content.splice(0, 2);
    rest = para.content;
  } else if (para.content.length === 1) {
    const next = doc.content[1];
    if (!next || next.type !== "paragraph" || !Array.isArray(next.content)) return false;
    doc.content.splice(0, 1);
    rest = next.content;
  } else {
    return false;
  }
  if (keep !== "") {
    const first = rest[0];
    if (first && first.type === "text" && typeof first.text === "string") first.text = keep + first.text;
    else rest.unshift({ type: "text", text: keep });
  }
  return true;
}

// hasCode is the cheap check before the catalog is read.
function hasCode(text) {
  return typeof text === "string" && core.parse(text).ok && !!core.parseAt(text);
}

// choose resolves the code in input against the picker models. It returns
// {text, richText?, id, params:[{id, value}]} or null when the message goes
// out as written.
function choose(input, models) {
  const text = input.text;
  if (!hasCode(text) || !Array.isArray(models)) return null;
  const at = core.parseAt(text);
  const shapes = models.map(shape).filter(Boolean);
  const result = core.resolve(text, shapes.map((s) => s.row));
  if (!result.applies || result.text.trim() === "") return null;
  const s = shapes.find((x) => x.row.id === result.model);
  if (!s) return null;
  const chosen = params(s, result.effort, result.fast === null ? null : result.fast === true);
  if (!chosen) return null;
  const end = at.start + (text.length - result.text.length);
  const out = { text: result.text, id: s.row.id, params: chosen.map((p) => ({ id: p.id, value: p.value })) };
  const raw = input.richText;
  if (typeof raw === "string" && raw !== "") {
    const rich = stripRich({ raw, text }, at.start, end);
    if (rich === undefined) return null;
    out.richText = rich;
  }
  return out;
}
