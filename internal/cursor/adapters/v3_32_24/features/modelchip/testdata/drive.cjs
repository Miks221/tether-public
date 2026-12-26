// Drives the molten-model-chip renderer snippet's before() with stand-in
// picker models, select and surface functions.
// argv: snippet, picker catalog. stdin: {steps:[{input, models, select}]}.
// models: "fn" (a function returning the catalog, the default), "array",
// "throws", "none". select: "ok" (default) or "throws".
// stdout: per step the result, whether it is the caller's own object, whether
// the caller's input was left alone, every select call and models() calls.
"use strict";
const fs = require("node:fs");

const src = fs.readFileSync(process.argv[2], "utf8");
const catalog = JSON.parse(fs.readFileSync(process.argv[3], "utf8"));
const prog = JSON.parse(fs.readFileSync(0, "utf8"));

const api = new Function('"use strict";\n' + src + "\nreturn __tetherShortcode;")();
const surface = (id) => (id.startsWith("bc-") ? "cloud" : "local");

const steps = [];
for (const step of prog.steps) {
  const selects = [];
  let modelCalls = 0;
  const models =
    step.models === "array"
      ? catalog
      : () => {
          modelCalls++;
          if (step.models === "throws") throw new Error("models failed");
          if (step.models === "none") return undefined;
          return catalog;
        };
  const select = function (sel, sid, where) {
    selects.push({ sel, sid, where, args: arguments.length });
    if (step.select === "throws") throw new Error("select failed");
  };
  const before = JSON.stringify(step.input);
  const result = api.before(step.input, models, select, surface);
  steps.push({
    result: result === undefined ? "undefined" : result,
    same: result === step.input,
    untouched: JSON.stringify(step.input) === before,
    selects,
    modelCalls,
  });
}
process.stdout.write(JSON.stringify({ keys: Object.keys(api), steps }));
