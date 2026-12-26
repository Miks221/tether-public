// Runs the shared shortcode vectors through the phone module.
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { useFamilies, loadFamilies, parse, resolve, choice } from "../app/shortcode.js";

const families = JSON.parse(readFileSync(process.argv[2], "utf8"));
const vectors = JSON.parse(readFileSync(process.argv[3], "utf8"));
useFamilies(families);

const out = [];
for (const c of vectors.cases) {
  const catalog = vectors.catalogs[c.catalog];
  const parsed = parse(c.text);
  const result = resolve(c.text, catalog);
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
    choice: choice(result),
  });
}
process.stdout.write(JSON.stringify(out));

// Node does not fetch file URLs. This stand-in checks that loadFamilies
// asks for the table next to the module and installs it.
globalThis.fetch = async (url) => {
  const path = fileURLToPath(url);
  return { ok: true, async json() { return JSON.parse(readFileSync(path, "utf8")); } };
};
await loadFamilies();
const again = resolve("g47xhf hi", vectors.catalogs.main);
if (!again.applies || again.model !== "grok-4.7" || again.fast !== true) {
  console.error("loadFamilies did not install the table");
  process.exit(1);
}
