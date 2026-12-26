// Runs relay.js's classify on the ends of connections the Go test lists and
// prints what the page makes of each. Arguments: tweetnacl, e2e.js,
// relay.js, the cases as JSON ([{error, code, received}], error one of
// ClosedError, E2EError, NodeKeyError, RefusedError, Error, or "" for none).
import { createRequire } from "node:module";
import { pathToFileURL } from "node:url";

const require = createRequire(import.meta.url);
const [naclPath, e2ePath, relayPath, casesJSON] = process.argv.slice(2);
globalThis.nacl = require(naclPath);
const e2e = await import(pathToFileURL(e2ePath).href);
const relay = await import(pathToFileURL(relayPath).href);

function errorOf(c) {
  switch (c.error) {
    case "ClosedError":
      return new e2e.ClosedError(c.code, "");
    case "E2EError":
      return new e2e.E2EError(c.code, "e2e: synthetic");
    case "NodeKeyError":
      return new e2e.NodeKeyError();
    case "RefusedError":
      return new e2e.RefusedError();
    case "Error":
      return new Error("synthetic socket error");
    default:
      return undefined;
  }
}

const out = JSON.parse(casesJSON).map((c) => relay.classify(errorOf(c), c.received));
process.stdout.write(JSON.stringify(out));
