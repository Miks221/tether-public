// Runs the shared shortcode vectors through the core embedded in a
// generated tether-shortcode.cjs. argv: script, vectors.json.
"use strict";
const fs = require("node:fs");

const { core } = require(process.argv[2]);
const vectors = JSON.parse(fs.readFileSync(process.argv[3], "utf8"));

const out = [];
for (const c of vectors.cases) {
  const catalog = vectors.catalogs[c.catalog];
  const parsed = core.parse(c.text);
  const result = core.resolve(c.text, catalog);
  out.push({
    name: c.name,
    applies: result.applies,
    text: result.text,
    model: result.model,
    effort: result.effort,
    effort_param: result.effort_param,
    fast: result.fast,
    code: parsed.ok
      ? { token: parsed.token, family: parsed.family, version: parsed.version, effort: parsed.effort, fast: parsed.fast }
      : null,
    choice: core.choice(result),
  });
}
process.stdout.write(JSON.stringify(out));
