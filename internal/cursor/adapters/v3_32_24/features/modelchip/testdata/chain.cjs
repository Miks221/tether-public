// Sends composer submissions through the renderer snippet and then the
// generated tether-shortcode.cjs, the way a window with both points does:
// before() may call select, the window's session table then carries that
// pick as the send's model, and the engine edge runs last.
// argv: snippet, engine script, picker catalog. stdin: {base, steps:[{input}]}.
// stdout: what reached the original send for each step.
"use strict";
const fs = require("node:fs");

const src = fs.readFileSync(process.argv[2], "utf8");
const api = new Function('"use strict";\n' + src + "\nreturn __tetherShortcode;")();
const engine = require(process.argv[3]);
const catalog = JSON.parse(fs.readFileSync(process.argv[4], "utf8"));
const prog = JSON.parse(fs.readFileSync(0, "utf8"));

const got = [];
const edge = engine.wrap(
  { kind: "rpc-edge", edge: "interactions" },
  {
    handlers: {
      send: { trust: "window", run: async (input) => (got.push(input), input.sessionId) },
      models: { trust: "window", run: async () => ({ picker: { models: catalog } }) },
    },
  },
);

// session id -> the model the window's table holds for it.
const table = new Map();
const surface = (id) => (id.startsWith("bc-") ? "cloud" : "local");

(async () => {
  for (const step of prog.steps) {
    const sid = step.input.sessionId;
    const select = (sel) => {
      const params = Object.entries(sel.params).map(([id, value]) => ({ id, value }));
      table.set(sid, { id: sel.id, params, maxMode: false });
    };
    const e = api.before(step.input, catalog, select, surface);
    const model = table.has(sid) ? table.get(sid) : prog.base;
    await edge.handlers.send.run({ ...e, model });
  }
  process.stdout.write(JSON.stringify(got));
})();
