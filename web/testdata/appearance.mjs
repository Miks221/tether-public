import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import vm from "node:vm";

const source = readFileSync(process.argv[2], "utf8");
const key = "tether.ui.appearance";

function fixture({ saved = null, dark = false, mode = "classic", blocked = false } = {}) {
  const documentEvents = new Map();
  const windowEvents = new Map();
  const values = new Map([[key, saved]]);
  const root = { dataset: {}, classList: { toggle() {} } };
  const meta = { content: "#F3F3F3" };
  const schemeMeta = { content: "light dark" };
  const sheets = new Map(["tone-system", "tone-fonts", "tone-adapter"].map((id) => [id, { media: "not all" }]));
  let writes = 0;
  let changes = 0;
  const storage = {
    getItem(name) {
      if (blocked) throw new Error("storage disabled");
      return values.get(name) || null;
    },
    setItem(name, value) {
      if (blocked) throw new Error("storage disabled");
      writes++;
      values.set(name, value);
    },
  };
  let mediaChange;
  const media = { matches: dark, addEventListener(name, callback) { assert.equal(name, "change"); mediaChange = callback; } };
  const document = {
    documentElement: root,
    querySelectorAll: (selector) => selector === 'meta[name="theme-color"]' ? [meta] : [],
    querySelector: (selector) => selector === 'meta[name="color-scheme"]' ? schemeMeta : null,
    getElementById: (id) => sheets.get(id) || null,
    addEventListener(name, callback) { documentEvents.set(name, callback); },
    dispatchEvent(event) {
      if (event.type === "tether-appearance-changed") changes++;
      documentEvents.get(event.type)?.(event);
    },
  };
  const context = vm.createContext({
    document,
    localStorage: storage,
    location: { search: "?ui=" + mode, href: "https://example.test/?ui=" + mode },
    URLSearchParams,
    URL,
    Event: class { constructor(type) { this.type = type; } },
    matchMedia: () => media,
    window: { addEventListener(name, callback) { windowEvents.set(name, callback); } },
  });
  vm.runInContext(source, context);
  return {
    root, meta, schemeMeta, storage, values, sheets,
    writes: () => writes,
    changes: () => changes,
    request: (value) => documentEvents.get("tether-appearance-request")({ detail: value }),
    mode: (value) => documentEvents.get("tether-ui-request")({ detail: value }),
    system: (value) => { media.matches = value; mediaChange(); },
    stored: (value, storageArea = storage, eventKey = key) => windowEvents.get("storage")({ key: eventKey, newValue: value, storageArea }),
  };
}

for (const mode of ["classic", "tone"]) {
  for (const dark of [false, true]) {
    for (const saved of [null, "invalid", "system", "light", "dark"]) {
      const test = fixture({ mode, dark, saved });
      const preference = saved === "light" || saved === "dark" ? saved : "system";
      const resolved = preference === "system" ? (dark ? "dark" : "light") : preference;
      assert.equal(test.root.dataset.appearance, preference);
      assert.equal(test.root.dataset.colorScheme, resolved);
      assert.equal(test.root.dataset.toneMode, mode === "tone" ? resolved : undefined);
      assert.equal(test.schemeMeta.content, resolved);
      assert.equal(test.meta.content, mode === "tone" ? (resolved === "dark" ? "#111110" : "#f7f7f5") : (resolved === "dark" ? "#141414" : "#F3F3F3"));
      test.system(!dark);
      assert.equal(test.root.dataset.colorScheme, preference === "system" ? (!dark ? "dark" : "light") : preference);
    }
  }
}

{
  const test = fixture();
  test.request("dark");
  assert.equal(test.values.get(key), "dark");
  assert.equal(test.root.dataset.colorScheme, "dark");
  assert.equal(test.changes(), 1);
  test.mode("tone");
  assert.equal(test.root.dataset.toneMode, "dark");
  assert.equal(test.meta.content, "#111110");
  assert.equal(test.sheets.get("tone-system").media, "all");
  test.mode("classic");
  assert.equal(test.root.dataset.colorScheme, "dark");
  assert.equal(test.root.dataset.toneMode, undefined);
  assert.equal(test.meta.content, "#141414");
  const writes = test.writes();
  test.request("invalid");
  assert.equal(test.writes(), writes);
  assert.equal(test.root.dataset.appearance, "dark");
  test.stored("light");
  assert.equal(test.root.dataset.appearance, "light");
  assert.equal(test.changes(), 2);
  assert.equal(test.writes(), writes);
  test.stored("dark", {}, key);
  test.stored("dark", test.storage, "another-key");
  assert.equal(test.root.dataset.appearance, "light");
  test.stored(null, test.storage, null);
  assert.equal(test.root.dataset.appearance, "system");
  test.request("dark");
  test.stored("invalid");
  assert.equal(test.root.dataset.appearance, "system");
}

{
  const test = fixture({ blocked: true, dark: true });
  assert.equal(test.root.dataset.colorScheme, "dark");
  test.request("light");
  test.system(false);
  test.system(true);
  assert.equal(test.root.dataset.colorScheme, "light");
  assert.equal(test.writes(), 0);
  test.request("system");
  assert.equal(test.root.dataset.colorScheme, "dark");
}

process.stdout.write("appearance preferences passed\n");
