// Drives a generated tether-shortcode.cjs through stand-in rpc edges.
// argv: script, picker catalog. stdin: {catalog, steps:[{method, input, returns}]}.
// stdout: what each original run received and returned, plus shape checks.
"use strict";
const fs = require("node:fs");

const mod = require(process.argv[2]);
const catalog = JSON.parse(fs.readFileSync(process.argv[3], "utf8"));
const prog = JSON.parse(fs.readFileSync(0, "utf8"));

const got = [];
let catalogCalls = 0;
let current = null;

function recorder(method) {
  return {
    trust: "window",
    run: async (input, ...rest) => {
      got.push({ method, input, rest: rest.length });
      if (current && current.returns !== undefined) return current.returns;
      if (method === "send") return input.sessionId;
      return method;
    },
  };
}

const models = {
  trust: "window",
  run: async () => {
    catalogCalls++;
    if (prog.catalog === "throws") throw new Error("catalog failed");
    if (prog.catalog === "hangs") return new Promise(() => {});
    if (prog.catalog === "array") return catalog;
    return { options: [], fromCatalog: true, picker: { models: catalog } };
  },
};

const emit = () => {};
const interactions = {
  events: {},
  emit,
  handlers: {
    send: recorder("send"),
    enqueue: recorder("enqueue"),
    models,
    refreshModels: recorder("refreshModels"),
  },
};
const queue = { handlers: { steer: recorder("steer"), unsteer: recorder("unsteer") } };
const agents = { handlers: { sendMessage: recorder("sendMessage") } };

const wi = mod.wrap({ kind: "rpc-edge", edge: "interactions" }, interactions);
const wq = mod.wrap({ kind: "rpc-edge", edge: "queue" }, queue);
const wa = mod.wrap({ kind: "rpc-edge", edge: "agents" }, agents);

const checks = {
  otherEdgeSame: wa === agents,
  interactionsShape:
    wi !== interactions &&
    wi.emit === emit &&
    wi.events === interactions.events &&
    wi.handlers.models === models &&
    wi.handlers.refreshModels === interactions.handlers.refreshModels &&
    wi.handlers.send.trust === "window" &&
    wi.handlers.enqueue.trust === "window" &&
    Object.keys(wi.handlers).join() === Object.keys(interactions.handlers).join(),
  queueShape:
    wq !== queue &&
    wq.handlers.unsteer === queue.handlers.unsteer &&
    wq.handlers.steer.trust === "window" &&
    Object.keys(wq.handlers).join() === Object.keys(queue.handlers).join(),
  badEdge: mod.wrap(null, agents) === agents && mod.wrap({ edge: "interactions" }, null) === null,
};

(async () => {
  const results = [];
  for (const step of prog.steps) {
    current = step;
    const edge = step.method === "steer" ? wq : wi;
    const before = JSON.stringify(step.input);
    let result;
    try {
      result = await edge.handlers[step.method].run(step.input, "extra");
    } catch (err) {
      result = "error: " + err.message;
    }
    results.push({ result, inputUntouched: JSON.stringify(step.input) === before });
  }
  process.stdout.write(JSON.stringify({ got, results, checks, catalogCalls }));
})();
