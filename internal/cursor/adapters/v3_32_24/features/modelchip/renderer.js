var __tetherShortcode=(() => {
// tether molten-model-chip: before a composer message leaves the window, a
// model shortcode at its start picks the model through the window's own
// select function, so the model button follows and the session keeps it.
// The text goes out unchanged: molten-shortcode in the engine is the one
// place that strips the code. Any failure sends it as written.
try {
const core = __CORE__;
core.useFamilies(__FAMILIES__);

__SHARED__

// before(e, models, select, surface): e is the entry's argument, models the
// picker model list or a function returning it, select(selection, sessionId
// or null, surface) the window's model pick, surface(sessionId) the session's
// surface. It always returns e.
function before(e, models, select, surface) {
  try {
    if (!e || typeof e !== "object" || typeof e.text !== "string") return e;
    const sid = e.sessionId;
    if (sid !== null && (typeof sid !== "string" || sid === "" || sid.startsWith("bc-"))) return e;
    if (typeof select !== "function" || !hasCode(e.text)) return e;
    const list = typeof models === "function" ? models() : models;
    const got = choose(e, Array.isArray(list) ? list : null);
    if (!got) return e;
    const where = sid === null ? "local" : typeof surface === "function" ? surface(sid) : "";
    if (where !== "local") return e;
    const picked = {};
    for (const p of got.params) picked[p.id] = p.value;
    select({ id: got.id, params: picked }, sid, where);
  } catch {}
  return e;
}

return { before };
} catch {
  return { before: (e) => e };
}
})();
