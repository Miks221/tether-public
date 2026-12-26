// Prefetch, catch-up and older pages read without seen; opening a Cursor
// conversation is the one that marks it. Argument: app.js.
import { readFileSync } from "node:fs";

const src = readFileSync(process.argv[2], "utf8");

function bodyOf(src, name) {
  const needles = [
    `async function ${name}(`,
    `function ${name}(`,
    `const ${name} = async (`,
  ];
  let at = -1;
  for (const n of needles) {
    at = src.indexOf(n);
    if (at >= 0) break;
  }
  if (at < 0) throw new Error("missing " + name);
  const open = src.indexOf("{", at);
  if (open < 0) throw new Error("no body " + name);
  let depth = 0;
  for (let i = open; i < src.length; i++) {
    if (src[i] === "{") depth++;
    else if (src[i] === "}") {
      depth--;
      if (depth === 0) return src.slice(open, i + 1);
    }
  }
  throw new Error("unclosed " + name);
}

function hostReadArgs(body) {
  const needle = `, "read", `;
  const out = [];
  let from = 0;
  while (from < body.length) {
    const i = body.indexOf(needle, from);
    if (i < 0) return out;
    let p = i + needle.length;
    if (body[p] === "{") {
      let depth = 0;
      for (let j = p; j < body.length; j++) {
        if (body[j] === "{") depth++;
        else if (body[j] === "}") {
          depth--;
          if (depth === 0) {
            out.push(body.slice(p, j + 1).trim());
            from = j + 1;
            break;
          }
        }
      }
      continue;
    }
    let j = p;
    while (j < body.length && /[A-Za-z0-9_]/.test(body[j])) j++;
    out.push(body.slice(p, j));
    from = j;
  }
  return out;
}

const prefetch = bodyOf(src, "prefetchThreads");
const older = bodyOf(src, "loadOlder");
const pull = bodyOf(src, "pullNew");
const thread = bodyOf(src, "loadThread");

console.log(JSON.stringify({
  prefetch: hostReadArgs(prefetch),
  older: hostReadArgs(older),
  pull: hostReadArgs(pull),
  thread: hostReadArgs(thread),
  marks: thread.includes(`if (host === "cursor" && !state.seenSent) args.seen = true`),
  prefetchSeen: prefetch.includes("seen"),
  olderSeen: older.includes("seen"),
  pullSeen: pull.includes("seen"),
}));
