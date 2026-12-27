// What a conversation's thread is made of: messages, and the tool calls
// between them. A tool call is one line said as Cursor says it, a verb and
// its details ("Ran go test ./..."); three tool calls or more in a row are
// one closed line (a <details>) that says the run in Cursor's group sentence
// ("Explored 3 files, ran 6 commands") and opens to its rows, so a long run
// of work is one line of the page, not a screenful; one or two stay as rows.
// A thread keeps growing at its end while a turn goes on, so tool calls that
// arrive later join the run (or the rows) at the end instead of opening
// another. What the node marks as a user message's context (the time, a
// background task's notice) is a closed line under the typed text; a message
// that is all context is only that line. The end of a thread while its agent
// works is liveTail: what the turn has done so far, and the live line.
// Message markup is built from text nodes, never interpreted as HTML.

import { el, uiIcon } from "./dom.js";
import { markdown } from "./markdown.js";
import { heightOpen, reduced as motionReduced, riseIn, spring } from "./motion.js";
import { activityRow, groupWords, listDot, liveWords, paintActivity, SKIPPED_QUESTIONS, thoughtWords, toolWords, VERBS, workMark } from "./activity.js";

export const RUN_MIN = 3; // this many tool calls in a row fold

// sourceShift is a read whose source names a different agent surface from
// the one this view already holds. A missing source (an older node, or a
// view that has not read one) is not a change, so those threads stay put.
export function sourceShift(prev, page) {
  const next = typeof page?.source === "string" ? page.source : "";
  const was = typeof prev === "string" ? prev : "";
  return was !== "" && next !== "" && was !== next;
}

// partialLine is the one line a read puts at the top of the thread when the
// node says this page is not the whole record.
export function partialLine() {
  return el("p", { class: "thread-partial", role: "status" }, "这次读取不完整");
}

// bubbleNode is one message, one tool call, one thought, or a host's own
// error notice, of a host's conversation.
export function bubbleNode(b, host = "cursor") {
  if (b.role === "notice") {
    // a notice with no words stands for part of a long turn the node left out
    if (!b.text && b.truncated) return el("p", { class: "turn-gap", role: "note" }, "这里有一段记录太长，省略了");
    const text = (b.text || "") + (b.truncated ? "…" : "");
    return el("article", { class: "card bad host-notice" }, el("p", { class: "kind" }, "这一轮停了"), el("p", { class: "body" }, text));
  }
  if (b.role === "tool") {
    const t = b.tool || {};
    if (t.ask && typeof t.ask === "object") return askDoneNode(t.ask);
    return activityRow(toolWords(host, t), { cls: "bubble tool", attrs: { "data-tool": t.name || "tool", "data-summary": t.summary || "", "data-status": t.status || "", tabindex: "0", role: "button", "aria-expanded": "false" } });
  }
  if (b.role === "thought") return thoughtNode(b);
  const answers = b.role === "user" ? answersOf(b) : [];
  // Context with no typed text and no answers is an injected notice (a
  // subagent waking the parent). Cursor does not show it.
  if (b.role === "user" && b.context && !b.text && !answers.length) return null;
  if (b.role === "user" && (b.context || answers.length)) {
    const fold = b.context ? el("details", { class: "prompt-context" }, el("summary", {}, "附加内容"), el("div", { class: "prompt-context-body" }, b.context)) : null;
    if (fold) animateContext(fold);
    return el("div", { class: "bubble user" }, answers.length ? answersNode(answers) : null, b.text || null, b.text && b.truncated ? "…" : null, fold);
  }
  const text = (b.text || "") + (b.truncated ? "…" : "");
  if (b.role === "user") return el("div", { class: "bubble user" }, text);
  // a Cursor reply's rowid names the message a picture in it is asked by (images.js)
  const node = el("div", { class: "bubble assistant markdown", "data-rowid": host === "cursor" && b.rowid > 0 ? b.rowid : undefined }, ...markdown(text));
  if (b.text) sources.set(node, b.text);
  return node;
}

// --- a turn's actions -----------------------------------------------------
// Cursor ends each turn with Copy message: it copies the turn's last reply as
// written (the markdown, not the page). The page does the same under the last
// reply before the next user message, or the thread's end.

const sources = new WeakMap(); // reply node -> its markdown

// copyText is the markdown a Copy message button copies.
export function copyText(button) {
  const reply = button.closest(".bubble.assistant");
  return (reply && sources.get(reply)) || "";
}

// assistantMarkdown is the assistant bubble's source text (markdown), not the
// flattened textContent the list renderer produces.
export function assistantMarkdown(node) {
  if (!node) return "";
  const src = sources.get(node);
  if (typeof src === "string" && src.trim()) return src;
  return (node.textContent || "").trim();
}

// markTurnEnds puts Copy message under each turn's last reply and takes it
// from replies that are no longer last.
export function markTurnEnds(thread) {
  const ends = new Set();
  let last = null;
  for (const node of thread.children) {
    if (node.classList.contains("bubble") && node.classList.contains("assistant") && sources.has(node)) last = node;
    else if (node.classList.contains("bubble") && node.classList.contains("user")) {
      if (last) ends.add(last);
      last = null;
    }
  }
  if (last) ends.add(last);
  for (const bar of thread.querySelectorAll(":scope > .bubble.assistant > .turn-actions")) if (!ends.has(bar.parentElement)) bar.remove();
  for (const reply of ends) {
    if (reply.querySelector(":scope > .turn-actions")) continue;
    reply.append(el("div", { class: "turn-actions" }, el("button", { type: "button", class: "copy-turn", "aria-label": "复制这条回复", title: "复制这条回复" }, uiIcon("copy"))));
  }
}

// answersOf is what a user message answered of an agent's questions, as the
// node lifted it out of the message: each a question and the choice made.
function answersOf(b) {
  if (!Array.isArray(b.answers)) return [];
  return b.answers
    .filter((a) => a && typeof a === "object" && (typeof a.question === "string" || typeof a.answer === "string"))
    .slice(0, 8)
    .map((a) => ({ question: typeof a.question === "string" ? a.question : "", answer: typeof a.answer === "string" ? a.answer : "" }))
    .filter((a) => a.question || a.answer);
}

// answersNode shows the replies the way Cursor does: each question, and
// under it the choice.
function answersNode(answers) {
  return el("div", { class: "prompt-answers" },
    el("p", { class: "prompt-answers-kind" }, "回答了提问"),
    ...answers.map((a) => el("div", { class: "prompt-answer" },
      a.question ? el("p", { class: "prompt-answer-q" }, a.question) : null,
      a.answer ? el("p", { class: "prompt-answer-a" }, a.answer) : null)));
}

// thoughtNode is a finished thought: "Thought 3s", and where the page has
// the thought's text, a line that opens to it.
function thoughtNode(b) {
  const text = (b.text || "") + (b.truncated ? "…" : "");
  const line = activityRow(thoughtWords(b.ms), { tag: "summary", chevron: !!text });
  if (!text) line.addEventListener("click", (event) => event.preventDefault()); // nothing to open
  const node = el("details", { class: text ? "thought has-text" : "thought" }, line, text ? el("div", { class: "thought-text" }, text) : null);
  if (text) {
    node.addEventListener("toggle", () => {
      if (node.open) riseIn([...node.querySelectorAll(":scope > .thought-text")]);
    });
  }
  return node;
}

function animateContext(fold) {
  let animation = null, opening = false;
  fold.querySelector("summary").addEventListener("click", (event) => {
    event.preventDefault();
    const from = fold.getBoundingClientRect().height;
    opening = animation ? !opening : !fold.open;
    animation?.cancel();
    animation = null;
    const reduce = document.documentElement.dataset.motion === "reduce" || (!document.documentElement.dataset.motion && matchMedia("(prefers-reduced-motion: reduce)").matches);
    if (reduce || !fold.animate) {
      fold.open = opening;
      delete fold.dataset.animating;
      return;
    }
    fold.open = true;
    fold.dataset.animating = "true";
    const to = opening ? fold.getBoundingClientRect().height : fold.querySelector("summary").getBoundingClientRect().height;
    const style = getComputedStyle(fold);
    const duration = parseFloat(style.getPropertyValue(opening ? "--motion-base" : "--motion-fast")) || 120;
    const running = fold.animate([{ height: `${from}px` }, { height: `${to}px` }], { duration, easing: spring("--spring-snappy") });
    animation = running;
    running.finished.then(() => {
      if (animation !== running) return;
      fold.open = opening;
      animation = null;
      delete fold.dataset.animating;
    }, () => {});
  });
}

// toggleRow opens a tool row to all of its text, or closes it to one line.
export function toggleRow(row) {
  const from = row.getBoundingClientRect().height;
  const open = row.classList.toggle("open");
  row.setAttribute("aria-expanded", String(open));
  if (!motionReduced()) heightOpen(row, from, row.getBoundingClientRect().height);
}

const isAsk = (b) => b.role === "tool" && b.tool && b.tool.ask && typeof b.tool.ask === "object";
const isTool = (b) => b.role === "tool" && !isAsk(b);

// askDoneNode is a finished ask_question form as its own block in the
// thread (never folded into a tool-run): the activity line, then each
// question and the answers chosen, or only the prompts when skipped.
export function askDoneNode(ask, { draft = false } = {}) {
  const rec = ask && typeof ask === "object" ? ask : {};
  const skipped = rec.skipped === true;
  const header = activityRow({ verb: skipped ? SKIPPED_QUESTIONS : VERBS.askQuestion[1] });
  const kids = [header];
  if (rec.oversize === true) {
    kids.push(el("p", { class: "ask-done-prompt" }, "这个提问太大，手机上放不下，请在电脑上回答"));
  }
  for (const q of rec.oversize === true ? [] : (Array.isArray(rec.questions) ? rec.questions : [])) {
    if (!q || typeof q !== "object") continue;
    const prompt = typeof q.prompt === "string" ? q.prompt : "";
    const box = el("div", { class: "ask-done-q" }, prompt ? el("p", { class: "ask-done-prompt" }, prompt) : null);
    if (!skipped) {
      for (const a of Array.isArray(q.answers) ? q.answers : []) {
        if (typeof a !== "string" || !a) continue;
        box.append(el("p", { class: "ask-done-a" }, uiIcon("check"), el("span", {}, a)));
      }
      if (typeof q.other === "string" && q.other) {
        box.append(el("p", { class: "ask-done-a" }, uiIcon("check"), el("span", {}, q.other)));
      }
    }
    kids.push(box);
  }
  const attrs = { class: "ask-done" };
  if (typeof rec.id === "string" && rec.id) attrs["data-ask"] = rec.id;
  if (draft) attrs["data-draft"] = "";
  return el("div", attrs, ...kids);
}
const isRow = (node) => node && node.classList.contains("bubble") && node.classList.contains("tool");
const isRun = (node) => node && node.classList.contains("tool-run");
// what a row was made from, for the sentence of the run it is in
const toolOf = (row) => ({ name: row.dataset.tool, summary: row.dataset.summary || "", status: row.dataset.status || "" });
const hostOfThread = (thread) => thread.dataset.host || "cursor";

// toolRun makes a closed run of rows (nodes made by bubbleNode): its line
// says what the run did, in Cursor's group sentence.
function toolRun(rows, host) {
  const run = el("details", { class: "tool-run" }, activityRow(groupWords(host, rows.map(toolOf)), { tag: "summary", chevron: true }), ...rows);
  run.addEventListener("toggle", () => {
    if (run.open) riseIn([...run.querySelectorAll(":scope > .bubble.tool")]);
  });
  return run;
}

// refreshRun rewrites a run's line after rows were added to it.
function refreshRun(run, host) {
  const rows = [...run.querySelectorAll(":scope > .bubble.tool")];
  // the summary stays the same element: replacing it would take the focus from a person who has it on the run
  paintActivity(run.querySelector(":scope > summary"), groupWords(host, rows.map(toolOf)));
}

// groupNodes turns bubbles into the nodes of a thread: a message is a node,
// a run of RUN_MIN tool calls or more one closed run, fewer plain rows.
export function groupNodes(bubbles, host = "cursor", confirmed) {
  const nodes = [];
  for (let i = 0; i < bubbles.length; ) {
    if (!isTool(bubbles[i])) {
      const node = bubbleNode(bubbles[i], host);
      const echo = confirmed?.get(bubbles[i]);
      if (echo && node) {
        echo.removeAttribute("data-echo");
        echo.removeAttribute("data-send-state");
        echo.removeAttribute("data-submission");
        echo.removeAttribute("aria-busy");
        echo.removeAttribute("title");
        echo.classList.remove("motion-item");
        echo.replaceChildren(...node.childNodes);
        nodes.push(echo);
      } else if (node) nodes.push(node);
      i += 1;
      continue;
    }
    let j = i;
    while (j < bubbles.length && isTool(bubbles[j])) j += 1;
    const rows = bubbles.slice(i, j).map((b) => bubbleNode(b, host));
    nodes.push(...(rows.length >= RUN_MIN ? [toolRun(rows, host)] : rows));
    i = j;
  }
  return nodes;
}

// appendBubbles adds bubbles at the end of a thread (its data-host says
// whose words its tool calls are). Tool calls at the start of them continue
// what the thread ends in: its last run grows, and the plain rows at its
// end (one or two) become a run once there are enough of them.
export function appendBubbles(thread, bubbles, confirmed) {
  const prev = thread.lastElementChild;
  const host = hostOfThread(thread);
  let lead = 0;
  while (lead < bubbles.length && isTool(bubbles[lead])) lead += 1;
  if (lead > 0) {
    const fresh = bubbles.slice(0, lead).map((b) => bubbleNode(b, host));
    const last = thread.lastElementChild;
    if (isRun(last)) {
      last.append(...fresh);
      refreshRun(last, host);
      if (last.open) riseIn(fresh);
    } else if (isRow(last)) {
      const tail = [];
      for (let e = last; isRow(e); e = e.previousElementSibling) tail.unshift(e);
      if (tail.length + fresh.length >= RUN_MIN) {
        for (const row of tail) row.remove();
        thread.append(toolRun([...tail, ...fresh], host));
      } else thread.append(...fresh);
    } else thread.append(...(fresh.length >= RUN_MIN ? [toolRun(fresh, host)] : fresh));
  }
  thread.append(...groupNodes(bubbles.slice(lead), host, confirmed));
  markTurnEnds(thread);
  const added = [];
  for (let n = prev ? prev.nextElementSibling : thread.firstElementChild; n; n = n.nextElementSibling) added.push(n);
  if (!confirmed?.size) return added;
  const reused = new Set(confirmed.values());
  return added.filter(node => !reused.has(node));
}

// prependBubbles adds older bubbles at the start of a thread. Tool calls at
// the end of them continue into what the thread starts with: its first run
// takes them in, or the plain rows at its start become a run with them once
// there are enough.
export function prependBubbles(thread, bubbles) {
  const host = hostOfThread(thread);
  // The incomplete-read line stays the first child. Older rows join the
  // bubbles after it, so a run at the top of the thread still takes the
  // tool calls the older page ends with.
  const partial = thread.querySelector(":scope > .thread-partial");
  const put = (...nodes) => {
    if (!nodes.length) return;
    if (partial) partial.after(...nodes);
    else thread.prepend(...nodes);
  };
  let cut = bubbles.length;
  while (cut > 0 && isTool(bubbles[cut - 1])) cut -= 1;
  const lead = bubbles.slice(cut).map((b) => bubbleNode(b, host)); // the tool calls the older page ends with
  const rest = groupNodes(bubbles.slice(0, cut), host);
  const first = partial ? partial.nextElementSibling : thread.firstElementChild;
  if (lead.length && isRun(first)) {
    first.querySelector(":scope > summary").after(...lead);
    refreshRun(first, host);
    put(...rest);
  } else if (lead.length && isRow(first)) {
    const head = [];
    for (let e = first; isRow(e); e = e.nextElementSibling) head.push(e);
    if (head.length + lead.length >= RUN_MIN) {
      for (const row of head) row.remove();
      put(...rest, toolRun([...lead, ...head], host));
    } else put(...rest, ...lead);
  } else put(...groupNodes(bubbles, host));
  markTurnEnds(thread);
}

// --- the end of a thread while its agent works ------------------------------

// Hosts whose own events tell each finished step (Cursor's hooks: a thought,
// a tool call, a reply). For the others a finished step is what the node's
// activity moved on from.
const STEP_EVENTS = new Set(["cursor"]);
const SETTLE_MS = 7000; // how long after a turn its steps wait for the history to bring them

// liveTail is the end of a thread while its agent works. row (#live) is the
// live line: what the agent does now, the same element for every host, with
// data-live and its verb shimmering while it shows, hidden when the agent is
// idle. steps (#tail) is what the turn in progress has done so far, as the
// rows and replies the history will hold once it is read: they are dropped
// when a read brings the turn's own bubbles (caughtUp), or a few seconds
// after the turn ends. changed(working) is called after every change.
//
// What moves it: heard takes an event's data or a read's reply. The node's
// activity (kind tool, thinking or working; null when the turn ended) is the
// last word wherever it is given; without it the generating flag stands in
// with Cursor's filler. hook takes Cursor's own events (a thought, a reply
// or a tool call that just finished, and the stop): each is a step of the
// turn, and from a node that does not report activity itself also the sign
// that the agent works. fresh is false for what is history by now (an event
// replayed on subscribing, a read): it moves the live line and leaves no
// step, since the history read shows that turn already.
function historyThread(steps) {
  return steps.parentElement?.querySelector(":scope > #thread") || null;
}

// assistantAfterLastUser is the assistant text already on the page after the
// last user bubble. The draft bubble is not one of them.
function assistantAfterLastUser(thread) {
  if (!thread) return [];
  const nodes = [...thread.querySelectorAll(".bubble.user, .bubble.assistant")].filter((n) => !n.hasAttribute("data-draft"));
  let start = 0;
  nodes.forEach((n, i) => {
    if (n.classList.contains("user")) start = i + 1;
  });
  const pieces = [];
  for (const n of nodes.slice(start)) {
    if (!n.classList.contains("assistant")) continue;
    const raw = sources.get(n);
    pieces.push(typeof raw === "string" ? raw : n.textContent || "");
  }
  return pieces;
}

// unseenDraft is the part of a live reply the history does not already show.
// pieces are the assistant texts after the last user message, in order.
export function unseenDraft(pieces, draft) {
  if (!draft) return "";
  const list = (pieces || []).filter((p) => typeof p === "string" && p);
  if (!list.length) return draft;
  const all = list.join("");
  if (draft === all || all.startsWith(draft)) return "";
  if (draft.startsWith(all)) return draft.slice(all.length);
  const last = list[list.length - 1];
  if (draft === last || last.startsWith(draft)) return "";
  if (draft.startsWith(last)) return draft.slice(last.length);
  if (list.some((p) => p === draft)) return "";
  return draft;
}

export function liveTail(host, changed = () => {}, source = () => "") {
  const steps = el("div", { class: "thread thread-tail", id: "tail", "data-host": host });
  const row = activityRow({ verb: "", details: "" }, { cls: "live", attrs: { id: "live", hidden: true } });
  let words = null; // the live line, or null
  let told = false; // the node reports activity itself: its word alone moves the live line
  let doing = null; // the activity the node last reported
  let thinkingSince = 0; // when the page saw a thought begin
  let settle = 0;
  let draft = ""; // the reply text last painted, so the same text is not drawn again

  const paint = () => {
    row.hidden = !words;
    row.toggleAttribute("data-live", !!words);
    if (words) paintActivity(row, words);
    else row.removeAttribute("data-loading");
    // a turn that ended leaves its steps until the history brings them, but not for good: the wait starts when
    // the line goes, and what is heard after that (a read that says nothing runs) does not start it again
    if (words) {
      clearTimeout(settle);
      settle = 0;
    } else if (steps.childElementCount && !settle) settle = setTimeout(() => api.caughtUp(), SETTLE_MS);
    changed(!!words);
  };
  const step = (bubble) => appendBubbles(steps, [bubble]);
  const sameTool = (a, b) => a?.kind === "tool" && b?.kind === "tool" && a.name === b.name && a.summary === b.summary;

  const api = {
    steps,
    row,
    get working() {
      return !!words;
    },
    heard(d, fresh = true) {
      if (!d || typeof d !== "object") return;
      if (Object.hasOwn(d, "activity")) {
        told = true;
        const next = d.activity && typeof d.activity === "object" ? d.activity : null;
        if (!STEP_EVENTS.has(host) && fresh) {
          // what the agent moved on from is a finished step of the turn
          if (doing?.kind === "thinking" && next?.kind !== "thinking") step({ role: "thought", ms: thinkingSince ? Date.now() - thinkingSince : undefined });
          if (doing?.kind === "tool" && typeof doing.name === "string" && !sameTool(doing, next)) step({ role: "tool", tool: { name: doing.name, summary: typeof doing.summary === "string" ? doing.summary : "", status: "completed" } });
        }
        if (next?.kind === "thinking" && doing?.kind !== "thinking") thinkingSince = fresh ? Date.now() : 0;
        doing = next;
      }
      words = liveWords(host, words, d, source());
      paint();
    },
    hook(d, fresh = true) {
      if (!d || typeof d !== "object") return;
      if (d.type === "stop") {
        words = null;
        doing = null;
        paint();
        return;
      }
      if (fresh) {
        if (d.type === "thought") step({ role: "thought", text: typeof d.text === "string" ? d.text : "", truncated: d.truncated === true, ms: typeof d.duration_ms === "number" ? d.duration_ms : undefined });
        else if (d.type === "response") step({ role: "assistant", text: typeof d.text === "string" ? d.text : "", truncated: d.truncated === true });
        else if (d.type === "tool") step({ role: "tool", tool: { name: typeof d.name === "string" && d.name ? d.name : "tool", summary: typeof d.summary === "string" ? d.summary : "", status: "completed" } });
      }
      if (!told) words = liveWords(host, words, { generating: true }, source());
      paint();
    },
    // the reply the window is still writing. It sits with the steps and goes
    // when the history brings that text (caughtUp). Text the history already
    // shows for this turn is not painted again.
    reply(text, truncated = false) {
      const raw = text ? String(text) : "";
      const unseen = raw ? unseenDraft(assistantAfterLastUser(historyThread(steps)), raw) : "";
      const shown = unseen ? unseen + (truncated ? "…" : "") : "";
      if (shown === draft) return;
      draft = shown;
      const node = steps.querySelector(":scope > .bubble.assistant[data-draft]");
      if (!shown) {
        node?.remove();
        changed(!!words);
        return;
      }
      const bubble = node || el("div", { class: "bubble assistant markdown", "data-draft": "true" });
      bubble.replaceChildren(...markdown(shown));
      if (!node) steps.append(bubble);
      changed(!!words);
    },
    // the history holds the turn's bubbles now: the steps shown ahead of it go
    caughtUp() {
      clearTimeout(settle);
      settle = 0;
      draft = "";
      if (!steps.childElementCount) return;
      steps.replaceChildren();
      changed(!!words);
    },
  };
  return api;
}

// markTitle writes a list row's title: that host's running mark while it
// works, or the status dot (unread / ask / error) when it does not.
export function markTitle(title, text, working, dotKind, host) {
  const hadWork = title.querySelector(":scope > .work-mark");
  const hadDot = title.querySelector(":scope > .list-dot");
  if (working) {
    hadDot?.remove();
    const want = host || "cursor";
    if (!hadWork || hadWork.dataset.host !== want) {
      hadWork?.remove();
      title.prepend(workMark(want));
    }
  } else {
    hadWork?.remove();
    const kind = dotKind || "";
    if (!hadDot || (hadDot.dataset.kind || "") !== kind) {
      hadDot?.remove();
      title.prepend(listDot(kind));
    }
  }
  let node = title.lastChild;
  if (!node || node.nodeType !== 3) node = title.appendChild(document.createTextNode(""));
  if (node.data !== text) node.data = text;
}
