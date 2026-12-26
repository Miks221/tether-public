// Runs web/app/store.js on the cases TestPWAStorageMigratesTheOldDevice
// writes and prints what became of each. Arguments: store.js, a JSON file
// with the cases: [{name, origin, items: {key: value}, pin}]. For each case
// the store is loaded into a fresh storage holding items, then loaded again;
// with pin, the direct node is then given that id (its first hello).
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";

const [storePath, casesPath] = process.argv.slice(2);
const store = await import(pathToFileURL(storePath).href);
const cases = JSON.parse(readFileSync(casesPath, "utf8"));

// memory is a localStorage of strings.
function memory(items) {
  const m = new Map(Object.entries(items ?? {}));
  return {
    getItem: (k) => (m.has(k) ? m.get(k) : null),
    setItem: (k, v) => m.set(k, String(v)),
    removeItem: (k) => m.delete(k),
    snapshot: () => Object.fromEntries([...m].sort(([a], [b]) => (a < b ? -1 : 1))),
  };
}

const out = [];
for (const c of cases) {
  const s = memory(c.items);
  const state = store.load(s, c.origin);
  const first = s.snapshot();
  const again = store.load(s, c.origin);
  const second = s.snapshot();
  const result = { name: c.name, state, first, second, same: JSON.stringify(again) === JSON.stringify(state) };
  if (c.pin && again) {
    store.pinDirect(again, c.pin);
    store.save(s, again);
    result.pinned = s.snapshot();
  }
  out.push(result);
}
process.stdout.write(JSON.stringify(out));
