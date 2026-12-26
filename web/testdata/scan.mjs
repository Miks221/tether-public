// Runs web/app/scan.js's plain functions and prints the results as one JSON
// object. Arguments: scan.js, relay.js. The module touches no page until a
// scan starts, so it loads here.
import { pathToFileURL } from "node:url";
import { randomBytes } from "node:crypto";

const scan = await import(pathToFileURL(process.argv[2]).href);
const relay = await import(pathToFileURL(process.argv[3]).href);

const out = {};

// what each camera failure is
const named = (name) => Object.assign(new Error(name), { name });
const errors = {
  NotAllowedError: named("NotAllowedError"),
  SecurityError: named("SecurityError"),
  NotFoundError: named("NotFoundError"),
  OverconstrainedError: named("OverconstrainedError"),
  NotReadableError: named("NotReadableError"),
  AbortError: named("AbortError"),
  TrackStartError: named("TrackStartError"),
  TypeError: named("TypeError"),
  "something-unheard-of": named("something-unheard-of"),
};
out.kinds = Object.fromEntries(Object.entries(errors).map(([k, e]) => [k, scan.cameraKind(e)]));
out.kinds["no-secure-context"] = scan.cameraKind(new scan.CameraError("insecure"));
out.kinds["no-media-devices-object"] = scan.cameraKind(new scan.CameraError("unsupported"));

out.texts = Object.fromEntries(["insecure", "unsupported", "denied", "none", "busy", "other"].map((k) => [k, scan.cameraErrorText(new scan.CameraError(k))]));

// a made-up but well-formed pairing link, and what the page's own parser makes of the others
function base64url(b) {
  return Buffer.from(b).toString("base64").replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}
function link(host, mutate) {
  const key = randomBytes(32);
  const id = relay.nodeIdOf(new Uint8Array(key));
  const p = { n: id, k: key.toString("base64"), s: base64url(randomBytes(16)), e: Math.floor(Date.now() / 1000) + 300, nm: "desk-a" };
  if (mutate) mutate(p);
  return `https://${host}/#pair=${base64url(Buffer.from(JSON.stringify(p)))}`;
}
const good = link("tether.example.invalid");
const accepts = scan.pairingLinkOnly(relay.parsePairLink);
out.links = [
  accepts(good),
  accepts("  " + good + "\n"), // a scan may carry stray whitespace
  accepts("https://example.com/"),
  accepts("hello world"),
  accepts(link("tether.example.invalid", (p) => (p.n = "dev_" + "A".repeat(24)))), // an id that is not the key's
  accepts(link("tether.example.invalid", (p) => (p.nm = ""))), // no name
  accepts(""),
];

// a frame is sized so its longer side is at most 960 and nothing is made larger
out.sizes = [scan.frameSize(1920, 1080), scan.frameSize(1080, 1920), scan.frameSize(640, 480), scan.frameSize(4000, 4000), scan.frameSize(0, 0)];

process.stdout.write(JSON.stringify(out));
