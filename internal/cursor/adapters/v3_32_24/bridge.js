// tether bridge for Cursor 3.32.24, installed by `tether cursor patch apply`.
// Loaded by workbench.html as an ES module next to workbench.js.
//
// It keeps the composer "继续" button (fill 继续 and send) and talks to the
// local tether node over the loopback WebSocket configured below.

const TETHER_URL = "__TETHER_BRIDGE_URL__";
const TETHER_KEY = "__TETHER_BRIDGE_KEY__";
const BRIDGE_VERSION = "3.32.24";
const TOKEN_DELIVER = __TETHER_TOKEN_DELIVER__;
const MOLTEN_LOGIN_URL = "__TETHER_MOLTEN_LOGIN_URL__";
const MOLTEN_LOGIN_KEY = "__TETHER_MOLTEN_LOGIN_KEY__";
const MOLTEN_LOGIN_PROTOCOL = __TETHER_MOLTEN_LOGIN_PROTOCOL__;
const REFUSE_DEVICE = __TETHER_REFUSE_DEVICE__;
const REFUSE_ENCRYPTED = __TETHER_REFUSE_ENCRYPTED__;

const CONTINUE_TEXT = "继续";
const COMPOSER = "[data-composer-id]";
const NEW_CHAT = 'a.action-label[aria-label^="New Agent"], a.action-label[aria-label^="New Chat"]';
const HOST_ATTR = "data-continue-send";
const PROMPT = ".ui-prompt-input";
const EDITOR = ".ui-prompt-input-editor__input, .ProseMirror";
const TOOLBAR_RIGHT = ".ui-prompt-input-toolbar__right";
const SEND_BUTTON = 'button[aria-label="Send message"]';
// A window on a folder (agent panel beside the editor) has no prompt input:
// its composer is a composer bar whose input is a Lexical editor. A bar that
// holds no message yet also has the class EMPTY_BAR.
const COMPOSER_BAR = "composer-bar";
const EMPTY_BAR = "empty";
const LEXICAL_INPUT = '.aislash-editor-input[contenteditable="true"]';

// ---------------------------------------------------------------------------
// discovery: composer DOM -> React fiber -> TipTap editor + submit context,
// or composer bar -> Lexical input

function fiberOf(node) {
  if (!node) return null;
  for (const key of Object.keys(node)) {
    if (key.startsWith("__reactFiber$") || key.startsWith("__reactInternalInstance$")) {
      return node[key];
    }
  }
  return null;
}

function editorFromContext(value) {
  const editor = value && value.editor;
  if (editor && typeof editor.chain === "function") return editor;
  if (editor && editor.current && typeof editor.current.chain === "function") return editor.current;
  return null;
}

function contextFrom(node) {
  let fiber = fiberOf(node);
  for (let i = 0; fiber && i < 120; i += 1, fiber = fiber.return) {
    const props = fiber.memoizedProps;
    const value = props && props.value;
    if (editorFromContext(value) && typeof value.getSubmitData === "function") return value;
  }
  return null;
}

function plainText(el) {
  return (el.innerText || el.textContent || "").replace(/\u200b/g, "").trim();
}

function docFor(text) {
  const lines = String(text).split("\n");
  return {
    type: "doc",
    content: lines.map((line) => (line ? { type: "paragraph", content: [{ type: "text", text: line }] } : { type: "paragraph" })),
  };
}

function isVisible(el) {
  const rect = el.getBoundingClientRect();
  return rect.width >= 2 && rect.height >= 2;
}

function promptEditor(prompt) {
  for (const el of prompt.querySelectorAll(EDITOR)) {
    if (el.closest(PROMPT) === prompt) return el;
  }
  return null;
}

function visiblePrompts() {
  const out = [];
  for (const prompt of document.querySelectorAll(PROMPT)) {
    if (isVisible(prompt) && promptEditor(prompt)) out.push(prompt);
  }
  return out;
}

// activeComposer is the composer the user is working in: the one holding
// focus, else the largest visible one.
function activeComposer() {
  const focused = document.activeElement && document.activeElement.closest && document.activeElement.closest(COMPOSER);
  if (focused && isVisible(focused)) return focused;
  let best = null;
  let bestArea = 0;
  for (const el of document.querySelectorAll(COMPOSER)) {
    const r = el.getBoundingClientRect();
    const area = r.width * r.height;
    if (r.width >= 2 && r.height >= 2 && area > bestArea) {
      best = el;
      bestArea = area;
    }
  }
  return best;
}

// promptFor finds the prompt input that belongs to a composer.
function promptFor(composer) {
  const prompts = visiblePrompts();
  if (!composer) return prompts[0] || null;
  for (const p of prompts) {
    if (composer.contains(p) || p.closest(COMPOSER) === composer) return p;
  }
  return null;
}

// lexicalInput finds the input of a composer bar: its one visible editable
// aislash input, with the Lexical editor behind it. None, several, or no
// editor: null, never a guess.
function lexicalInput(composer) {
  if (!composer || !composer.classList.contains(COMPOSER_BAR)) return null;
  const inputs = [...composer.querySelectorAll(LEXICAL_INPUT)].filter((el) => el.closest(COMPOSER) === composer && isVisible(el));
  const editor = inputs.length === 1 ? inputs[0].__lexicalEditor : null;
  return editor && typeof editor.parseEditorState === "function" && typeof editor.setEditorState === "function" ? inputs[0] : null;
}

// ---------------------------------------------------------------------------
// writing and submitting

// The editor reads back paragraphs with its own separators (TipTap: a blank
// line between blocks), the DOM with its own line breaks: a write is
// checked with whitespace left out.
function replaceWithEditor(editor, text) {
  const ran = editor.chain().focus().setContent(docFor(text)).run();
  if (ran === false) return false;
  if (typeof editor.getText !== "function") return true;
  return squash(editor.getText()) === squash(text);
}

function replaceWithDom(editorEl, text) {
  editorEl.focus();
  const selection = document.getSelection();
  if (!selection) return false;
  const range = document.createRange();
  range.selectNodeContents(editorEl);
  selection.removeAllRanges();
  selection.addRange(range);
  document.execCommand("insertText", false, text);
  if (squash(plainText(editorEl)) === squash(text)) return true;
  editorEl.dispatchEvent(new InputEvent("beforeinput", { bubbles: true, cancelable: true, inputType: "insertText", data: text }));
  return squash(plainText(editorEl)) === squash(text);
}

function writeText(prompt, anchor, text) {
  const editor = editorFromContext(contextFrom(anchor || promptEditor(prompt)));
  if (editor && !editor.isDestroyed) {
    try {
      if (replaceWithEditor(editor, text)) return true;
    } catch (e) {
      // fall through to the DOM path
    }
  }
  const editorEl = promptEditor(prompt);
  return !!(editorEl && replaceWithDom(editorEl, text));
}

// lexicalState is the serialized Lexical editor state of one paragraph
// holding text. Lexical text nodes hold no line break: lines are joined by
// linebreak nodes. No text, no paragraph: an empty editor.
function lexicalState(text) {
  const children = [];
  String(text)
    .split(/\r\n|\r|\n/)
    .forEach((line, i) => {
      if (i > 0) children.push({ type: "linebreak", version: 1 });
      if (line) children.push({ detail: 0, format: 0, mode: "normal", style: "", text: line, type: "text", version: 1 });
    });
  const paragraphs = children.length ? [{ children, direction: "ltr", format: "", indent: 0, type: "paragraph", version: 1 }] : [];
  return { root: { children: paragraphs, direction: "ltr", format: "", indent: 0, type: "root", version: 1 } };
}

// squash drops whitespace and zero-width characters for comparing a Lexical
// input's textContent with the text: its line breaks are <br>, no text.
function squash(s) {
  return String(s || "").replace(/[\s\u200b-\u200d]+/g, "");
}

// submit clicks the composer's enabled send button, falling back to the
// composer context after 900 ms. resolve(true) once something was triggered.
function submit(prompt, anchor, text) {
  return new Promise((resolve) => {
    const started = performance.now();
    const tick = () => {
      let send = null;
      if (anchor && anchor.isConnected && anchor.getAttribute("aria-label") === "Send message" && !anchor.disabled) {
        send = anchor;
      } else {
        for (const btn of prompt.querySelectorAll(SEND_BUTTON + ":not([disabled])")) {
          if (btn.closest(PROMPT) === prompt) {
            send = btn;
            break;
          }
        }
      }
      if (send) {
        send.click();
        resolve(true);
        return;
      }
      if (performance.now() - started > 900) {
        const ctx = contextFrom(anchor) || contextFrom(promptEditor(prompt));
        if (ctx && typeof ctx.onSubmit === "function") {
          const data = ctx.getSubmitData();
          if (data && typeof data === "object") data.submitEntry = "click";
          if (data && typeof data.text === "string" && squash(data.text) === squash(text)) {
            ctx.onSubmit(data);
            resolve(true);
            return;
          }
        }
        resolve(false);
        return;
      }
      requestAnimationFrame(tick);
    };
    requestAnimationFrame(tick);
  });
}

// ---------------------------------------------------------------------------
// the "继续" button next to the composer's rightmost toolbar button

const style = document.createElement("style");
style.textContent = `
html > button[${HOST_ATTR}] {
  position: fixed;
  z-index: 2147483000;
  box-sizing: border-box;
  margin: 0;
  padding: 0 8px;
  border: none;
  display: none;
  align-items: center;
  justify-content: center;
  white-space: nowrap;
  cursor: pointer;
  font-family: inherit;
  font-weight: 500;
  letter-spacing: 0.02em;
  background: #f3f3f3;
  color: #1a1a1a;
  box-shadow: inset 0 0 0 1px rgba(0, 0, 0, 0.08);
}
html > button[${HOST_ATTR}]:hover {
  background: #ffffff;
}
html > button[${HOST_ATTR}]:active {
  background: #e4e4e4;
}
`;
document.documentElement.appendChild(style);

const buttons = new Map();

function continueSend(anchor, prompt, host) {
  if (host.dataset.busy === "1") return;
  host.dataset.busy = "1";
  try {
    if (writeText(prompt, anchor, CONTINUE_TEXT)) submit(prompt, anchor, CONTINUE_TEXT);
  } finally {
    setTimeout(() => {
      host.dataset.busy = "0";
    }, 600);
  }
}

function place(host, anchor) {
  const rect = anchor.getBoundingClientRect();
  if (rect.width < 2 || rect.height < 2) {
    host.style.display = "none";
    return;
  }
  host.style.display = "inline-flex";
  host.style.height = rect.height + "px";
  host.style.fontSize = Math.max(11, Math.round(rect.height * 0.42)) + "px";
  host.style.borderRadius = rect.height / 2 + "px";
  host.style.top = rect.top + "px";
  const width = host.offsetWidth || Math.ceil(rect.height * 1.8);
  host.style.left = rect.left - width - 4 + "px";
}

function rightmostButton(prompt) {
  let best = null;
  let bestRight = -Infinity;
  for (const right of prompt.querySelectorAll(TOOLBAR_RIGHT)) {
    if (right.closest(PROMPT) !== prompt) continue;
    for (const btn of right.querySelectorAll("button")) {
      if (!isVisible(btn) || btn.hasAttribute(HOST_ATTR)) continue;
      const r = btn.getBoundingClientRect().right;
      if (r >= bestRight) {
        best = btn;
        bestRight = r;
      }
    }
  }
  return best;
}

function anchors() {
  const picked = [];
  for (const prompt of visiblePrompts()) {
    const best = rightmostButton(prompt);
    if (best) picked.push([best, prompt]);
  }
  return picked;
}

function sync() {
  const live = anchors();
  const seen = new Set(live.map(([anchor]) => anchor));
  for (const [anchor, entry] of buttons) {
    if (!seen.has(anchor) || !anchor.isConnected) {
      entry.host.remove();
      buttons.delete(anchor);
    }
  }
  for (const [anchor, prompt] of live) {
    let entry = buttons.get(anchor);
    if (!entry) {
      const host = document.createElement("button");
      host.type = "button";
      host.setAttribute(HOST_ATTR, "1");
      host.setAttribute("aria-label", "继续并发送");
      host.title = "继续并发送";
      host.textContent = CONTINUE_TEXT;
      entry = { host, prompt };
      host.addEventListener("mousedown", (event) => {
        event.preventDefault();
        event.stopPropagation();
      });
      host.addEventListener("click", (event) => {
        event.preventDefault();
        event.stopPropagation();
        continueSend(anchor, entry.prompt, host);
      });
      document.documentElement.appendChild(host);
      buttons.set(anchor, entry);
    }
    entry.prompt = prompt;
    place(entry.host, anchor);
  }
  requestAnimationFrame(sync);
}

requestAnimationFrame(sync);
document.documentElement.setAttribute("data-tether-bridge", BRIDGE_VERSION);

// ---------------------------------------------------------------------------
// error cards, dialogs and approval requests: the buttons the node's card
// table knows, with the text of the box around them. The node sends the
// labels when the connection is authenticated.

const CARD_PRIVATE_CONTENT = '.ui-prompt-input, .ProseMirror, [contenteditable="true"], .monaco-editor, [data-message-id], .markdown-body, .markdown';
// A standalone dialog keeps its whole explanation; a box in or around an
// editor or messages keeps the bound shipped before, and the node withholds
// that text unless a rule claims the card. The count and the JSON budget
// bound the report frame; a report that leaves cards out says so.
const CARD_TEXT_MAX = 4000;
const CARD_TEXT_NEAR_PRIVATE = 600;
const CARDS_MAX = 64;
const CARDS_JSON_BUDGET = 256 * 1024;
let cardLabels = new Set();

function setCardLabels(list) {
  if (!Array.isArray(list)) return;
  cardLabels = new Set(list.filter((l) => typeof l === "string" && l.length > 0 && l.length <= 200));
}

function hashText(s) {
  let h = 0x811c9dc5;
  for (let i = 0; i < s.length; i += 1) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 0x01000193) >>> 0;
  }
  return h.toString(16).padStart(8, "0");
}

// scanCards walks up from every visible button with a known label to the
// smallest box that also holds some explanatory text. A card outside any
// composer belongs to conversation (a Glass window's one in front), if given.
// A report keeps to its bounds. A click names its card (target): the scan
// then looks through every box, past the bounds, and stops at that card, so
// a card a cut report left out can still be pressed by its id.
function scanCards(composer, conversation, target) {
  const roots = [document.body];
  const byBox = new Map();
  for (const root of roots) {
    for (const btn of root.querySelectorAll("button, [role=button], a.monaco-button")) {
      const label = (btn.textContent || "").trim();
      if (!cardLabels.has(label) || !isVisible(btn) || btn.hasAttribute(HOST_ATTR)) continue;
      let box = btn.parentElement;
      for (let i = 0; box && i < 8; i += 1, box = box.parentElement) {
        const text = plainText(box);
        if (text.length > label.length + 12) break;
      }
      if (!box || box === document.body || box === document.documentElement) continue;
      if (!byBox.has(box)) byBox.set(box, []);
      byBox.get(box).push(btn);
    }
  }
  const out = [];
  let budget = CARDS_JSON_BUDGET;
  for (const [box, elements] of byBox) {
    if (!target && out.length >= CARDS_MAX) {
      out.incomplete = true;
      break;
    }
    // Error cards and approvals can sit inside the message list: report them,
    // but mark a box in or around an editor or messages as private.
    const near = box.hasAttribute("data-composer-id") || box.hasAttribute("data-glass-agent-id") || !!box.closest(CARD_PRIVATE_CONTENT) || box.querySelectorAll(CARD_PRIVATE_CONTENT).length > 0;
    const full = plainText(box).replace(/\s+/g, " ");
    const max = near ? CARD_TEXT_NEAR_PRIVATE : CARD_TEXT_MAX;
    const text = full.slice(0, max);
    const all = elements.map((b) => b.textContent.trim());
    const owner = box.closest(COMPOSER);
    const conv = owner ? owner.getAttribute("data-composer-id") || "" : conversation || "";
    // Identity covers the whole text and every label, so two cards that only
    // differ after the cut keep different ids and a click finds the right one.
    // Every distinct label goes out (all of them are labels of the node's
    // table), so the rule that claims a card sees what the box shows.
    const card = { id: hashText(conv + "|" + full + "|" + all.join("|")), conversation: conv, text, buttons: [...new Set(all)], elements };
    if (near) card.private = true;
    if (full.length > max) card.truncated = true;
    if (target) {
      if (card.id === target) return [card];
      continue;
    }
    // The frame budget counts the JSON as sent (escapes included); a UTF-8
    // byte is at most three per counted unit, which keeps the report under
    // the node's 1 MiB read limit.
    const size = JSON.stringify({ id: card.id, conversation: conv, text, buttons: card.buttons, private: near, truncated: card.truncated }).length;
    if (size > budget) {
      out.incomplete = true;
      break;
    }
    budget -= size;
    out.push(card);
  }
  return out;
}

// findCards is what a report carries: the cards, and whether the bounds left
// some out (a card missing from such a report may still be on screen).
function findCards(composer, conversation) {
  const found = scanCards(composer, conversation);
  const cards = found.map(({ id, conversation, text, buttons, private: near, truncated }) => {
    const card = { id, conversation, text, buttons };
    if (near) card.private = true;
    if (truncated) card.truncated = true;
    return card;
  });
  return { cards, incomplete: !!found.incomplete };
}

// ---------------------------------------------------------------------------
// UI state as reported to the node

// cardScope: the composer and conversation the cards in front belong to,
// the same for the snapshot that names a card and the click that finds it.
function cardScope() {
  if (!isGlass()) return [activeComposer(), undefined];
  const glass = glassView();
  return [null, glass ? glass.conv : ""];
}

// A Glass window always reports as one; with its services out of reach it
// shows no conversation and takes no input.
function snapshot() {
  if (isGlass()) {
    const glass = glassView();
    const prompt = glass ? glassPrompt() : null;
    const found = findCards(...cardScope());
    const out = {
      active_conversation: glass ? glass.conv : "",
      composer_status: glass ? glass.status : "",
      generating: !!glass && glass.status === "generating",
      input_ready: !!prompt,
      focused: document.hasFocus(),
      cards: found.cards,
      glass: true,
      glass_ready: !!glass,
      // submit and new_chat carry pictures (images); a script without this word drops them
      images: true,
    };
    if (glassCreating()) out.creating = true;
    if (found.incomplete) out.cards_incomplete = true;
    const subagents = subagentAll();
    if (subagents !== undefined) out.subagent_models_all = subagents;
    if (glass && glass.child) out.active_subagent = true;
    return out;
  }
  const composer = activeComposer();
  const prompt = promptFor(composer);
  const status = composer ? composer.getAttribute("data-composer-status") || "" : "";
  const ctx = prompt ? contextFrom(promptEditor(prompt)) : null;
  const running = ctx && typeof ctx.isRunning === "boolean" ? ctx.isRunning : status === "generating";
  const found = findCards(composer);
  const out = {
    active_conversation: composer ? composer.getAttribute("data-composer-id") || "" : "",
    composer_status: status,
    generating: !!running,
    input_ready: !!((prompt && promptEditor(prompt)) || lexicalInput(composer)),
    focused: document.hasFocus(),
    cards: found.cards,
  };
  if (found.incomplete) out.cards_incomplete = true;
  return out;
}

// withAsks adds to a Glass window's state the questions its agents wait on,
// when they fit beside the rest of the frame.
function withAsks(data) {
  attachAsks(data);
  return data;
}

function encodedBytes(value) {
  return new TextEncoder().encode(JSON.stringify(value)).length;
}

function shellAsk(a) {
  const ask = { conversation: a.conversation, tool_call_id: a.tool_call_id, oversize: true };
  if (a.subagent) ask.subagent = true;
  return ask;
}

// packAsks keeps a batch inside one frame. A form that would not fit is
// replaced whole; its text is not shortened.
function packAsks(asks) {
  const out = asks.slice();
  while (out.length && encodedBytes(out) > ASK_FRAME) {
    let bi = -1;
    let biggest = -1;
    for (let i = 0; i < out.length; i++) {
      if (out[i].oversize) continue;
      const n = encodedBytes(out[i]);
      if (n > biggest) {
        biggest = n;
        bi = i;
      }
    }
    if (bi < 0) break;
    out[bi] = shellAsk(out[bi]);
  }
  return out;
}

// attachAsks puts asks on data when the frame can hold them. Otherwise it
// sets asks_aside and returns the asks for their own message.
function attachAsks(data) {
  if (!data.glass) return null;
  const asks = glassAsks();
  if (!asks.length) return null;
  if (encodedBytes(data) + encodedBytes(asks) + 16 <= ASK_FRAME) {
    data.asks = asks;
    return null;
  }
  data.asks_aside = true;
  return packAsks(asks);
}

// ---------------------------------------------------------------------------
// operations the node asks for

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function waitFor(check, ms) {
  const end = performance.now() + ms;
  while (performance.now() < end) {
    const v = check();
    if (v) return v;
    await sleep(80);
  }
  return null;
}

// LEXICAL_SHOW_MS bounds the wait for a Lexical input to show a new editor
// state; SEND_TAKEN_MS the wait for a composer bar to take a message after
// Enter. A window that has just opened re-initialises the composer bar it
// shows first, wiping what was typed into it: SETTLE_MS is how long a bar's
// input must stay the same element on screen before it counts as settled,
// SETTLE_MAX_MS the bound on that wait.
const LEXICAL_SHOW_MS = 1000;
const SEND_TAKEN_MS = 5000;
const SETTLE_MS = 1000;
const SETTLE_MAX_MS = 3000;

// settle waits until inputOf() has returned the same element for SETTLE_MS,
// for at most SETTLE_MAX_MS or until done() holds, and returns what
// inputOf() returned last (null: no input to type into).
async function settle(inputOf, done) {
  const end = performance.now() + SETTLE_MAX_MS;
  let last = null;
  let since = 0;
  for (;;) {
    const el = inputOf();
    const now = performance.now();
    if (el !== last) {
      last = el;
      since = now;
    }
    if ((el && now - since >= SETTLE_MS) || now >= end || (done && done())) return el;
    await sleep(80);
  }
}

// typeLexical replaces the whole content of a composer bar's Lexical input
// with text (execCommand would not replace a draft) and reports whether the
// input shows it in time.
async function typeLexical(input, text) {
  const editor = input.__lexicalEditor;
  try {
    editor.setEditorState(editor.parseEditorState(JSON.stringify(lexicalState(text))));
  } catch (e) {
    return false;
  }
  const want = squash(text);
  return !!(await waitFor(() => squash(input.textContent) === want, LEXICAL_SHOW_MS));
}

async function pressEnter(input) {
  input.focus();
  await sleep(100); // the editor takes the focus first
  input.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", code: "Enter", keyCode: 13, which: 13, bubbles: true, cancelable: true }));
}

// sendLexical types text into a composer bar's Lexical input, presses Enter
// and waits until the bar has taken the message: it is generating, it lost
// the empty class it had, or it is not empty and its input is clear. Not
// taken within SEND_TAKEN_MS, it lets the bar settle (a late take still
// counts) and tries once more only where that cannot send the message
// twice: Enter again when the text still sits in the same input, or the
// text typed again into the bar's current input when an empty, idle bar has
// lost it from every input (it was re-initialised and nothing went out).
async function sendLexical(composer, input, text) {
  const want = squash(text);
  if (!(await typeLexical(input, text))) throw new Error("not-found");
  // read once the text shows, so typing alone never counts as taken
  let hadEmpty = composer.classList.contains(EMPTY_BAR);
  const taken = () => {
    if (composer.getAttribute("data-composer-status") === "generating") return true;
    if (composer.classList.contains(EMPTY_BAR)) return false;
    return hadEmpty || (want !== "" && [input, lexicalInput(composer)].some((el) => el && el.isConnected && squash(el.textContent) === ""));
  };
  await pressEnter(input);
  if (await waitFor(taken, SEND_TAKEN_MS)) return;
  const current = await settle(() => lexicalInput(composer), taken);
  if (taken()) return;
  const holdsText = (el) => el.isConnected && squash(el.textContent).includes(want);
  if (want !== "" && current === input && input.isConnected && squash(input.textContent) === want) {
    await pressEnter(input);
  } else if (want !== "" && hadEmpty && current && ![input, ...composer.querySelectorAll(LEXICAL_INPUT)].some(holdsText)) {
    input = current;
    if (!(await typeLexical(input, text))) throw new Error("failed: send did not take");
    hadEmpty = composer.classList.contains(EMPTY_BAR);
    await pressEnter(input);
  } else {
    throw new Error("failed: send did not take");
  }
  if (!(await waitFor(taken, SEND_TAKEN_MS))) throw new Error("failed: send did not take");
}

// sendText types text into the active composer and submits it. With a
// conversation it types only when that conversation's composer is the active
// one; any other composer in front is not-found, never a guess.
async function sendText(text, conversation) {
  if (!conversation && !document.hasFocus()) throw new Error("not-focused");
  if (isGlass()) return glassSend(glassViewOrRefuse(), text, conversation);
  const composer = activeComposer();
  if (conversation && (!composer || composer.getAttribute("data-composer-id") !== conversation)) throw new Error("not-found");
  const prompt = promptFor(composer);
  const input = prompt ? null : lexicalInput(composer);
  if (!prompt && !input) throw new Error("not-found");
  if (snapshot().generating) throw new Error("busy");
  if (input) {
    await sendLexical(composer, input, text);
  } else {
    const anchor = rightmostButton(prompt);
    if (!writeText(prompt, anchor, text)) throw new Error("not-found");
    if (!(await submit(prompt, anchor, text))) throw new Error("failed: send button did not take");
  }
  return { sent: true, conversation: composer ? composer.getAttribute("data-composer-id") || "" : "" };
}

function clickCard(cardId, label) {
  if (!cardId) throw new Error("not-found");
  for (const card of scanCards(...cardScope(), cardId)) {
    if (card.id !== cardId) continue;
    const btn = card.elements.find((b) => b.textContent.trim() === label);
    if (!btn) throw new Error("not-found");
    btn.click();
    return { clicked: label };
  }
  throw new Error("not-found");
}

async function openConversation(id) {
  if (isGlass()) return glassOpen(glassViewOrRefuse(), id);
  if (snapshot().active_conversation === id) return { opened: id };
  const sel = `[data-history-composer-id="${CSS.escape(id)}"]`;
  const item = [...document.querySelectorAll(sel)].find(isVisible);
  if (!item) throw new Error("not-found");
  item.click();
  const ok = await waitFor(() => snapshot().active_conversation === id, 5000);
  if (!ok) throw new Error("failed: conversation did not open");
  return { opened: id };
}

// NEW_CHAT_WAIT_MS bounds the wait for the New Agent button: a window that
// has just opened connects before Cursor renders its agent panel.
const NEW_CHAT_WAIT_MS = 10000;

// newChat presses New Agent and sends text in the composer it brings up.
// not-found means nothing was pressed; once it has been, every refusal is a
// "failed: ..." one, so the node does not open its deeplink dialog on top of
// the half-made chat.
async function newChat(text, folder, modelId, effort, fast, pictures) {
  if (isGlass()) return glassNewChat(glassViewOrRefuse(), text, folder, modelId, effort || "", fast, pictures || []);
  if (pictures && pictures.length) throw new Error("refused: pictures need an agent window");
  if (modelId) throw new Error("refused: model needs an agent window");
  if (effort) throw new Error("refused: no effort choice");
  if (fast === true || fast === false) throw new Error("refused: no fast choice");
  const button = await waitFor(() => [...document.querySelectorAll(NEW_CHAT)].find(isVisible), NEW_CHAT_WAIT_MS);
  if (!button) throw new Error("not-found");
  // taken after the wait: the panel may have restored a conversation meanwhile
  const before = snapshot().active_conversation;
  button.click();
  try {
    const ready = await waitFor(() => {
      const s = snapshot();
      return s.active_conversation && s.active_conversation !== before && s.input_ready ? s : null;
    }, 5000);
    if (!ready) throw new Error("failed: no new composer appeared");
    // a composer bar that has just appeared may be re-initialised: type once
    // its input has stayed put
    if (lexicalInput(activeComposer())) await settle(() => lexicalInput(activeComposer()));
    return await sendText(text);
  } catch (e) {
    const reason = String((e && e.message) || e);
    throw new Error(reason.startsWith("failed:") ? reason : "failed: " + reason);
  }
}

// ---------------------------------------------------------------------------
// model picker: the React context behind the model button of a prompt input
// (models, state.selections, selectModel, setAutoMode). A pick there sets
// the model of the open conversation and the default for new ones. Auto is
// the model "default".

// the model button, or its label where the button carries no class of its own
const MODEL_TRIGGER = ".ui-model-picker__trigger, .ui-model-picker__trigger-text, .vscode-model-picker__trigger-text";
const AUTO_MODEL = "default";
const MODEL_TAKEN_MS = 2000;

function pickerFrom(trigger) {
  let fiber = fiberOf(trigger);
  for (let i = 0; fiber && i < 120; i += 1, fiber = fiber.return) {
    const v = fiber.memoizedProps && fiber.memoizedProps.value;
    if (v && Array.isArray(v.models) && typeof v.selectModel === "function" && v.state && Array.isArray(v.state.selections)) return v;
  }
  return null;
}

// pickerFor is the picker context of a composer's prompt input, or with no
// composer of the one prompt input on screen that belongs to none and sits
// outside the code editor (a new agent page): exactly one visible model
// button, else null (a composer bar has none).
function pickerFor(composer) {
  let scope = composer && (promptFor(composer) || composer);
  if (!composer) {
    const loose = [...document.querySelectorAll(PROMPT)].filter((p) => isVisible(p) && !p.closest(COMPOSER) && !p.closest(".monaco-editor"));
    if (loose.length !== 1) return null;
    scope = loose[0];
  }
  const triggers = new Set();
  for (const el of scope.querySelectorAll(MODEL_TRIGGER)) {
    if (el.closest(COMPOSER) !== composer || !isVisible(el)) continue;
    triggers.add(el.closest(".ui-model-picker__trigger") || el.closest("button") || el);
  }
  return triggers.size === 1 ? pickerFrom([...triggers][0]) : null;
}

function selectedModel(ctx) {
  const sel = ctx.state.selections[0];
  return sel && typeof sel.modelId === "string" ? sel.modelId : "";
}

const clip = (s) => String(s == null ? "" : s).slice(0, 128);

// pickerComposer is the composer in front, refused (not-found) when the op
// names another conversation, with its picker context.
function pickerComposer(conversation) {
  const glass = isGlass() ? glassViewOrRefuse() : null;
  const composer = glass ? null : activeComposer();
  const id = glass ? glass.conv : composer ? composer.getAttribute("data-composer-id") || "" : "";
  if (conversation && id !== conversation) throw new Error("not-found");
  const ctx = pickerFor(composer);
  if (!ctx) throw new Error("not-found");
  return { composer, id, ctx };
}

function listModels(conversation) {
  if (isGlass()) {
    const out = glassModelList(glassViewOrRefuse(), conversation);
    if (out) return out;
  }
  const { id, ctx } = pickerComposer(conversation);
  const models = [];
  for (const m of ctx.models.slice(0, 200)) {
    if (!m || typeof m.name !== "string" || !m.name) continue;
    models.push({
      id: clip(m.name),
      display: clip(m.clientDisplayName || m.name),
      max_only: m.supportsNonMaxMode === false,
      needs_confirmation: !!m.confirmationDialogue,
      // a classic window has no parameter service; effort is Glass-only
      efforts: [],
      default_effort: "",
    });
  }
  const current = selectedModel(ctx);
  const known = models.find((m) => m.id === current);
  return {
    conversation: id,
    current: { model_id: clip(current), display: current === AUTO_MODEL ? "Auto" : known ? known.display : clip(current), max_mode: !!ctx.state.maxMode, auto: current === AUTO_MODEL, effort: "" },
    multi_model: !!ctx.state.multiModelMode,
    models,
  };
}

// setModel picks a model for the conversation in front. It never turns Max
// Mode on (a Max-only model is refused) and never answers a confirmation the
// model asks for; the pick must show in the picker within MODEL_TAKEN_MS.
async function setModel(modelId, conversation, effort, fast) {
  if (!conversation && !document.hasFocus()) throw new Error("not-focused");
  if (isGlass()) {
    const view = glassViewOrRefuse();
    if (glassModels()) return glassSetModel(view, modelId, conversation, effort || "", fast);
  }
  // the classic picker has no reasoning-effort parameter to set
  if (effort) throw new Error("refused: no effort choice");
  if (fast === true || fast === false) throw new Error("refused: no fast choice");
  const { composer, id, ctx } = pickerComposer(conversation);
  const originalPrompt = promptFor(composer);
  if (snapshot().generating) throw new Error("busy");
  if (ctx.state.multiModelMode) throw new Error("refused: multi-model");
  if (selectedModel(ctx) === modelId) return { conversation: id, model_id: modelId, max_mode: !!ctx.state.maxMode };
  if (modelId === AUTO_MODEL) {
    if (typeof ctx.setAutoMode !== "function") throw new Error("refused: no auto");
    ctx.setAutoMode(true);
  } else {
    const m = ctx.models.find((x) => x && x.name === modelId);
    if (!m) throw new Error("not-found");
    if (m.supportsNonMaxMode === false) throw new Error("refused: max-only");
    if (m.confirmationDialogue) throw new Error("refused: needs confirmation");
    ctx.selectModel(modelId);
  }
  // React may re-render the composer for the new model: look it up again
  const now = await waitFor(() => {
    // Keep an identified conversation pinned across remounts. On a new
    // agent page, follow the same picker if a composer wraps it meanwhile.
    let current;
    try { current = pickerComposer(id); } catch { return null; }
    if (!id && current.id && promptFor(current.composer) !== originalPrompt) return null;
    const c = current.ctx;
    return c && selectedModel(c) === modelId ? c : null;
  }, MODEL_TAKEN_MS);
  if (!now) throw new Error("failed: model did not take");
  return { conversation: id, model_id: modelId, max_mode: !!now.state.maxMode };
}

// ---------------------------------------------------------------------------
// window tools in place of Cursor's debug port. inspect says what the
// selectors above find: counts, class names and the picker's shape, never
// text. reload asks Cursor's main process to reload this window, the way
// its own Reload Window does (location.reload is not honoured).

const INSPECTED = { composer: COMPOSER, prompt: PROMPT, editor: EDITOR, lexical_input: LEXICAL_INPUT, model_trigger: MODEL_TRIGGER, new_chat: NEW_CHAT, send: SEND_BUTTON };
const RELOAD_CHANNEL = "vscode:reloadWindow";
const RELOAD_DELAY_MS = 200;
const GENERATING_ANYWHERE = '[data-composer-status="generating"]';
const RELOAD_GIVE_UP_MS = 5000;

// reloading: a reload was taken; every other op is refused (busy) until the
// window goes, the reload is called off because a turn began, or the window
// is still here RELOAD_GIVE_UP_MS after asking. inflight: ops under way,
// which a reload waits for.
let reloading = false;
let inflight = 0;

function classPath(el, depth) {
  const out = [];
  for (let e = el; e && e.tagName && out.length < depth; e = e.parentElement) {
    const classes = String(e.getAttribute("class") || "").split(/\s+/).filter(Boolean).slice(0, 3);
    out.push(clip(String(e.tagName).toLowerCase() + classes.map((c) => "." + c).join("")));
  }
  return out;
}

// A probe (inspect with a selector) reports the nodes a selector finds and,
// with fiber, the React props above them. Key names only where they look
// like code (an object keyed mostly by data shows as "<map N>"); values
// only as booleans, numbers, UUIDs under id-like keys and short lowercase
// enums under enum-like keys, anything else as its type. Never text, never
// a getter run; an answer past PROBE_BYTES is cut short and says so.
const PROBE_NODES = 20;
const PROBE_FIBER_NODES = 3;
const PROBE_FIBER_MAX = 60;
const PROBE_KEYS = 40;
const PROBE_OBJECT_KEYS = 10;
const PROBE_ATTRS = 20;
const PROBE_VISIBLE = 200;
const PROBE_PROTO_LEVELS = 4;
const PROBE_METHODS = 2000;
const PROBE_BYTES = 512 * 1024;
const CODE_KEY = /^[A-Za-z_$][\w$-]{0,40}$/;
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const ID_KEY = /id$/i;
const ENUM_KEY = /(?:status|state|mode|kind|type|variant|phase|role|size|side|tab|view|layout|presentation|component|color|weight|system|bucket|position|direction|placement|level|severity)$/i;
const ENUM_VALUE = /^[a-z][a-z0-9_-]{0,23}$/;
const THROWS = Symbol("throws");

function safeValue(key, v) {
  if (v === THROWS) return "<throws>";
  if (v === null || v === undefined) return v === null ? null : "<undefined>";
  if (typeof v === "boolean" || (typeof v === "number" && Number.isFinite(v))) return v;
  if (typeof v === "string") return (ID_KEY.test(key) && UUID.test(v)) || (ENUM_KEY.test(key) && ENUM_VALUE.test(v)) ? v : "<string>";
  const arr = arrayLength(v);
  if (arr === THROWS) return "<throws>";
  if (arr >= 0) return "<array " + arr + ">";
  return "<" + typeof v + ">";
}

// arrayLength: v's length when it is an array, -1 when not, THROWS when
// even asking throws (a revoked Proxy).
function arrayLength(v) {
  try {
    return Array.isArray(v) ? v.length : -1;
  } catch {
    return THROWS;
  }
}

// plainObject: v is an object worth looking into (no array, no Proxy that
// throws).
function plainObject(v) {
  return !!v && v !== THROWS && typeof v === "object" && arrayLength(v) === -1;
}

// ownValue reads a data property without running getters; THROWS when even
// that throws (a revoked Proxy).
function ownValue(obj, k) {
  try {
    const d = Object.getOwnPropertyDescriptor(obj, k);
    return d && "value" in d ? d.value : undefined;
  } catch {
    return THROWS;
  }
}

// codeKeys: obj's own key names when most look like code, else the map
// marker; THROWS when they cannot be listed.
function codeKeys(obj) {
  let keys;
  try {
    keys = Object.keys(obj);
  } catch {
    return THROWS;
  }
  const code = keys.filter((k) => CODE_KEY.test(k));
  return code.length * 2 < keys.length ? "<map " + keys.length + ">" : code;
}

// shape: obj's entries; with nested, also the key names of the object-valued
// ones. A string when obj shows only as a marker.
function shape(obj, nested) {
  const keys = codeKeys(obj);
  if (keys === THROWS) return "<throws>";
  if (typeof keys === "string") return keys;
  const entries = {};
  const objects = {};
  for (const k of keys.slice(0, PROBE_KEYS)) {
    const v = ownValue(obj, k);
    entries[k] = safeValue(k, v);
    if (!nested || !plainObject(v)) continue;
    const inner = codeKeys(v);
    objects[k] = inner === THROWS ? "<throws>" : typeof inner === "string" ? inner : inner.slice(0, PROBE_OBJECT_KEYS);
  }
  return nested ? { entries, objects } : entries;
}

// methods: the names of the functions on obj's class chain (a service's
// API), drawn from budget so a deep probe stays small.
function methods(obj, budget) {
  const out = [];
  let proto = Object.getPrototypeOf(obj);
  for (let level = 0; proto && proto !== Object.prototype && level < PROBE_PROTO_LEVELS; level += 1, proto = Object.getPrototypeOf(proto)) {
    for (const k of Object.getOwnPropertyNames(proto)) {
      if (budget.methods <= 0) return out;
      if (k === "constructor" || !CODE_KEY.test(k) || out.includes(k) || typeof ownValue(proto, k) !== "function") continue;
      out.push(k);
      budget.methods -= 1;
    }
  }
  return out;
}

// spend takes what part costs serialized from budget; false (and the probe
// marked truncated) once the budget does not cover it.
function spend(budget, part) {
  const n = JSON.stringify(part).length;
  if (n > budget.bytes) {
    budget.truncated = true;
    return false;
  }
  budget.bytes -= n;
  return true;
}

function fiberEntry(p, i, budget) {
  try {
    const entry = { depth: i, props: shape(p, false) };
    const keys = codeKeys(p);
    const services = {};
    for (const k of Array.isArray(keys) ? keys.slice(0, PROBE_KEYS) : []) {
      const v = ownValue(p, k);
      if (!plainObject(v)) continue;
      try {
        if (Object.getPrototypeOf(v) === Object.prototype) continue;
        const names = methods(v, budget);
        if (names.length) services[k] = names;
      } catch {
        services[k] = "<throws>";
      }
    }
    if (Object.keys(services).length) entry.methods = services;
    const value = ownValue(p, "value");
    if (plainObject(value)) {
      const s = shape(value, true);
      if (typeof s === "string") entry.value = s;
      else {
        entry.value = s.entries;
        entry.value_objects = s.objects;
      }
    }
    return entry;
  } catch {
    return { depth: i, error: "unreadable" };
  }
}

function fiberShape(el, depth, budget) {
  const out = [];
  let f = fiberOf(el);
  for (let i = 0; f && i < Math.min(depth, PROBE_FIBER_MAX); i += 1, f = f.return) {
    const p = f.memoizedProps;
    if (!p || typeof p !== "object") continue;
    const entry = fiberEntry(p, i, budget);
    if (!spend(budget, entry)) break;
    out.push(entry);
  }
  return out;
}

function probeNode(el, fiber, budget) {
  const attrs = {};
  for (const a of [...(el.attributes || [])].slice(0, PROBE_ATTRS)) {
    if ((a.name.startsWith("data-") || a.name === "role") && CODE_KEY.test(a.name)) attrs[a.name] = safeValue(a.name, a.value);
  }
  const node = { visible: isVisible(el), path: classPath(el, 6), attrs, kids: el.children ? el.children.length : 0 };
  if (!spend(budget, node)) return null;
  if (fiber > 0) node.fiber = fiberShape(el, fiber, budget);
  return node;
}

// probe answers count (all matches), visible (among the first
// PROBE_VISIBLE) and the first nodes.
function probe(selector, fiber) {
  let all;
  try {
    all = [...document.querySelectorAll(selector)];
  } catch {
    throw new Error("bad selector");
  }
  const budget = { methods: PROBE_METHODS, bytes: PROBE_BYTES, truncated: false };
  const nodes = [];
  for (const el of all.slice(0, fiber > 0 ? PROBE_FIBER_NODES : PROBE_NODES)) {
    const node = probeNode(el, fiber, budget);
    if (!node) break;
    nodes.push(node);
  }
  const out = { count: all.length, visible: all.slice(0, PROBE_VISIBLE).filter(isVisible).length, nodes };
  if (budget.truncated) out.truncated = true;
  return out;
}

// Glass (agent) windows: Cursor's own services, reached through the
// workspace the Glass root renders with.
const GLASS_ROOT = '[data-component="root"]';
const SERVICE_NAMES = 2000;
let glassWorkspace = null;

function isGlass() {
  return !!document.body && document.body.getAttribute("data-cursor-glass-mode") === "true";
}

function glassInstantiation() {
  return isGlass() ? rootInstantiation() : null;
}

// rootInstantiation: the service container of the workspace the Glass root
// renders with, in whatever window shows that root.
function rootInstantiation() {
  const known = glassWorkspace && glassWorkspace.instantiationService;
  if (known && !known._isDisposed) return known;
  glassWorkspace = null;
  for (let f = fiberOf(document.querySelector(GLASS_ROOT)); f; f = f.return) {
    const ws = f.memoizedProps && typeof f.memoizedProps === "object" ? ownValue(f.memoizedProps, "workspace") : undefined;
    const inst = ws && ownValue(ws, "instantiationService");
    if (inst && typeof inst.invokeFunction === "function") {
      glassWorkspace = ws;
      return inst;
    }
  }
  return null;
}

// serviceIds: the service identifiers registered along inst's parent chain;
// each identifier's string is its service name.
function serviceIds(inst) {
  const out = [];
  for (let i = inst; i; i = i._parent) {
    const entries = i._services && i._services._entries;
    if (entries instanceof Map) out.push(...entries.keys());
  }
  return out;
}

let idCache = { inst: null, ids: new Map() };

function glassService(name) {
  return serviceIn(glassInstantiation(), name);
}

// serviceIn: the service registered as name along inst's chain, or null.
function serviceIn(inst, name) {
  if (!inst) return null;
  if (idCache.inst !== inst) idCache = { inst, ids: new Map() };
  let id = idCache.ids.get(name);
  if (!id) {
    id = serviceIds(inst).find((s) => String(s) === name);
    if (id) idCache.ids.set(name, id);
  }
  return id ? inst.invokeFunction((a) => a.get(id)) : null;
}

// A Glass window has no composer elements: which conversation is in front
// and how it runs come from Cursor's services, the input is the one prompt
// of the agent panel. Drafts (a new agent before its first message) are no
// conversation yet.
const GLASS_DRAFT = /^(?:empty-state-draft$|tile-draft-|draft-)/;
const GLASS_OPEN_MS = 5000;
const GLASS_NEW_MS = 10000;
// A sent draft turns into its conversation only once Cursor has made the
// agent, ten seconds and more with a folder. A new chat answers within
// GLASS_NEW_CHAT_MS of starting (the node gives it 45 s) and waits for the
// conversation as long as that allows; from its start until the
// conversation shows, and GLASS_CREATE_GRACE_MS after it gave up waiting,
// the window is "creating": reload answers busy and nothing else may change
// the agent in front, so neither cuts the agent off half made.
const GLASS_NEW_CHAT_MS = 40000;
const GLASS_CREATE_GRACE_MS = 30000;
const GLASS_AGENT = "[data-glass-agent-id]";
let creatingUntil = 0;

function glassCreating() {
  return performance.now() < creatingUntil;
}

function glassView() {
  if (!isGlass()) return null;
  try {
    const active = glassService("glassActiveAgentService");
    const data = glassService("composerDataService");
    if (!active || !data || typeof active.getActiveAgentId !== "function" || typeof data.getComposerDataIfLoaded !== "function") return null;
    const id = String(active.getActiveAgentId() || "");
    const draft = id === "" || GLASS_DRAFT.test(id);
    const d = draft ? undefined : data.getComposerDataIfLoaded(id);
    return { id, conv: draft ? "" : id, draft, status: d && typeof d.status === "string" ? d.status : "", child: !!d && childOf(id, d), active, data };
  } catch {
    return null;
  }
}

// glassViewOrRefuse: a Glass window whose services are out of reach does
// nothing at all (not-found), never the classic way.
function glassViewOrRefuse() {
  const view = glassView();
  if (!view) throw new Error("not-found");
  return view;
}

function glassPrompt() {
  const prompts = [...document.querySelectorAll(PROMPT)].filter((p) => isVisible(p) && !p.closest(".monaco-editor") && promptEditor(p));
  return prompts.length === 1 ? prompts[0] : null;
}

// glassPromptOf: the prompt, once the panel shows agent id (the panel
// follows the active agent a moment later). A draft's prompt is taken
// unless the panel still shows a conversation, or the agent stale.
function glassPromptOf(id, stale = "") {
  const prompt = glassPrompt();
  const shell = prompt && prompt.closest(GLASS_AGENT);
  const shown = shell ? String(shell.getAttribute("data-glass-agent-id") || "") : "";
  if (!prompt || shown === id) return prompt;
  if (stale && shown === stale) return null;
  return GLASS_DRAFT.test(id) && (shown === "" || GLASS_DRAFT.test(shown)) ? prompt : null;
}

// glassGenerating: any agent of the window generating. Whatever cannot be
// read counts as generating.
function glassGenerating(view) {
  if (view.status === "generating") return true;
  try {
    const ids = view.data.getLoadedComposers();
    if (!Array.isArray(ids) || ids.some((id) => typeof id !== "string")) return true;
    return ids.some((id) => {
      const d = view.data.getComposerDataIfLoaded(id);
      return !!d && d.status === "generating";
    });
  } catch {
    return true;
  }
}

// glassDraftHeld: the agent in front is a draft and its input holds text,
// or cannot be read: someone's unsent words, which a new agent may lose.
function glassDraftHeld(view) {
  if (!view.draft) return false;
  const prompt = glassPrompt();
  const el = prompt && promptEditor(prompt);
  if (!el || plainText(el) !== "") return true;
  try {
    const ctx = contextFrom(el);
    const data = ctx ? ctx.getSubmitData() : null;
    return !!(data && typeof data.text === "string" && data.text.trim() !== "");
  } catch {
    return true;
  }
}

// glassCommand runs one of Cursor's Glass commands (registered as
// "glass.<id>") and answers what it returns; what Cursor throws stays in
// the window.
async function glassCommand(name, args) {
  const commands = glassService("glassCommandService");
  if (!commands || typeof commands.executeCommand !== "function") throw new Error("not-found");
  try {
    return await commands.executeCommand(name, args);
  } catch {
    throw new Error("failed: Cursor refused " + name);
  }
}

async function glassSend(view, text, conversation) {
  if (conversation && view.conv !== conversation) throw new Error("not-found");
  if (!view.conv) throw new Error("not-found");
  const prompt = await waitFor(() => glassPromptOf(view.conv), GLASS_OPEN_MS);
  if (!prompt) throw new Error("not-found");
  if (view.status === "generating" || pendingAsks(view, view.conv).length) throw new Error("busy");
  const anchor = rightmostButton(prompt);
  if (!writeText(prompt, anchor, text)) throw new Error("not-found");
  if (!(await submit(prompt, anchor, text))) throw new Error("failed: send button did not take");
  return { sent: true, conversation: view.conv };
}

async function glassOpen(view, id) {
  if (!id || GLASS_DRAFT.test(id)) throw new Error("not-found");
  if (view.conv === id) return { opened: id };
  const repo = glassService("agentRepositoryService");
  let header = null;
  try {
    header = repo && typeof repo.getAgentHeader === "function" ? await repo.getAgentHeader(id) : null;
  } catch {
    header = null;
  }
  if (!header) throw new Error("not-found");
  // what the sidebar runs: the panel follows its select event, not a bare
  // setActiveAgentId
  if ((await glassCommand("glass.openAgentById", id)) === false) throw new Error("not-found");
  const ok = await waitFor(() => {
    const v = glassView();
    return v && v.conv === id && glassPromptOf(id);
  }, GLASS_OPEN_MS);
  if (!ok) throw new Error("failed: conversation did not open");
  return { opened: id };
}

// glassNewAgent runs Cursor's New Agent in folder, a file URI, and leaves
// the new agent for the user to write in. A draft in front that holds text
// is refused ("draft") before anything is pressed.
async function glassNewAgent(folder) {
  const view = glassViewOrRefuse();
  if (!folder) throw new Error("not-found");
  if (glassDraftHeld(view)) throw new Error("draft");
  await glassCommand("glass.newAgent", { folderUri: folder });
  return { opened: true };
}

// GLASS_SAME_DRAFT_MS: with an empty draft already in front, New Agent may
// reuse it rather than make another; this long for another to show. A
// reused draft takes a prompt only when no folder was asked for.
const GLASS_SAME_DRAFT_MS = 1500;

// glassNewChat runs Cursor's New Agent (in folder, a file URI, when given)
// and sends text from the new agent's input. A draft in front holding text
// is refused ("draft") before anything is pressed; the new agent is the
// draft that comes to the front after it, or the empty draft that was
// there already. modelId, when given, is set on that draft before the
// prompt is typed; a model Cursor would ask about is refused first.
// effort, when given, is resolved with the model into that config: the new
// agent is created from the draft's config and keeps it. The global
// parameter preferences (the default of later new chats) are left alone.
async function glassNewChat(view, text, folder, modelId, effort, fast, pictures = []) {
  const config = modelId || effort || fast === true || fast === false ? modelConfigFor(modelId, effort || "", fast) : null;
  if (pictures.length && !glassService("composerContextService")) throw new Error("refused: pictures: this window cannot attach them");
  if (glassDraftHeld(view)) throw new Error("draft");
  const deadline = performance.now() + GLASS_NEW_CHAT_MS;
  // bounded even if a step below never settles
  creatingUntil = deadline + GLASS_CREATE_GRACE_MS;
  try {
    const ran = glassCommand("glass.newAgent", folder ? { folderUri: folder } : {});
    const late = new Promise((_, reject) => setTimeout(() => reject(new Error("failed: Cursor did not finish glass.newAgent")), GLASS_NEW_MS));
    await Promise.race([ran, late]);
  } catch (e) {
    creatingUntil = 0;
    throw e;
  }
  let sent = false;
  try {
    const fresh = (v) => (v && v.draft ? glassPromptOf(v.id, view.id) : null);
    let prompt = await waitFor(() => {
      const v = glassView();
      return v && v.id !== view.id ? fresh(v) : null;
    }, view.draft ? GLASS_SAME_DRAFT_MS : GLASS_NEW_MS);
    // reused, the draft keeps whatever folder it had: only without one
    if (!prompt && view.draft && folder) throw new Error("failed: Cursor kept the open draft, its folder unconfirmed");
    if (!prompt && view.draft) prompt = fresh(glassView());
    if (!prompt) throw new Error("failed: no new agent appeared");
    if (glassDraftHeld(glassView() || view)) throw new Error("failed: the new agent holds a draft");
    if (config) {
      await glassDraftModel(config);
    }
    if (pictures.length) {
      await glassDraftPictures(pictures);
    }
    // the new conversation is one Cursor had not loaded before the send:
    // a loaded agent the user opens meanwhile is not taken for it; with no
    // list to tell them apart none is
    const loaded = glassLoaded(view);
    const known = loaded ? new Set([...loaded, view.conv]) : null;
    const anchor = rightmostButton(prompt);
    if (!writeText(prompt, anchor, text)) throw new Error("failed: could not type the prompt");
    if (!(await submit(prompt, anchor, text))) throw new Error("failed: send button did not take");
    sent = true;
    const conv = await waitFor(() => {
      const v = glassView();
      return v && v.conv && known && !known.has(v.conv) ? v.conv : null;
    }, Math.max(0, deadline - performance.now()));
    creatingUntil = conv ? 0 : Math.min(deadline + GLASS_CREATE_GRACE_MS, performance.now() + GLASS_CREATE_GRACE_MS);
    return { sent: true, conversation: conv || "" };
  } catch (e) {
    creatingUntil = sent ? Math.min(deadline + GLASS_CREATE_GRACE_MS, performance.now() + GLASS_CREATE_GRACE_MS) : 0;
    const reason = String((e && e.message) || e);
    throw new Error(reason.startsWith("failed:") ? reason : "failed: " + reason);
  }
}

// HANDLE_LOAD_MS bounds the wait for Cursor to load a handle it has not yet.
const HANDLE_LOAD_MS = 3000;

// glassHandle: the data handle of id, loading it the way Cursor does for a
// draft it has not loaded yet; null when there is none.
async function glassHandle(view, id) {
  const loaded = typeof view.data.getHandleIfLoaded === "function" ? view.data.getHandleIfLoaded(id) : null;
  if (loaded || typeof view.data.getComposerHandleById !== "function") return loaded || null;
  const late = new Promise((resolve) => setTimeout(() => resolve(null), HANDLE_LOAD_MS));
  try {
    return (await Promise.race([view.data.getComposerHandleById(id), late])) || null;
  } catch {
    return null;
  }
}

// glassDraftComposer is the draft Cursor's model picker writes. With no
// active agent the id is undefined, and the reference is
// getEmptyStateDraft(); a named draft the composer service did not load is
// that agent when its header says draft. Null when that path is not there.
// The empty-state reference is the window's, so it is not released; a
// getAgent reference is.
function glassDraftComposer(view) {
  const repo = glassService("agentRepositoryService");
  if (!repo || !view || !view.draft) return null;
  const id = view.id;
  if ((id === "" || id === "empty-state-draft") && typeof repo.getEmptyStateDraft === "function") {
    try {
      const draft = repo.getEmptyStateDraft();
      const handle = draft && draft.composerDataHandle;
      if (handle && handle.data) return { handle };
    } catch {
      // no empty-state handle; the composer service may still have one
    }
  }
  if (!id || id === "empty-state-draft" || !GLASS_DRAFT.test(id) || typeof repo.getAgent !== "function") return null;
  let ref = null;
  try {
    ref = repo.getAgent(id);
    const handle = ref && ref.header && ref.header.source === "draft" ? ref.composerDataHandle : null;
    if (!handle || !handle.data) {
      release(ref);
      return null;
    }
    return { handle, release: () => release(ref) };
  } catch {
    release(ref);
    return null;
  }
}

// glassDraftModel sets config on the draft in front, the new agent's, the
// way the picker does: on that draft's composer handle, not the global
// default. A composer handle for the draft id is the fallback. Neither
// path: refuse, never a guess.
async function glassDraftModel(config) {
  const v = glassView();
  if (!v || !v.draft) throw new Error("failed: could not set the model");
  const svc = glassService("modelConfigService");
  if (!svc || typeof svc.setModelConfigForComposer !== "function") throw new Error("failed: could not set the model");
  const via = glassDraftComposer(v);
  let handle = via && via.handle;
  try {
    if (!handle) handle = await glassHandle(v, v.id);
    if (!handle) throw new Error("failed: could not set the model");
    svc.setModelConfigForComposer(handle, config);
    const took = await waitFor(() => {
      const cfg = handle.data && handle.data.modelConfig;
      return cfg && cfg.modelName === config.modelName;
    }, MODEL_TAKEN_MS);
    if (!took) throw new Error("failed: model did not take");
  } finally {
    if (via && via.release) via.release();
  }
}

// Pictures a send carries: files the node stored, by path and size, given
// to Cursor the way its own composer records a picture added to it
// (context.selectedImages: uuid, path, dimension, loadedAt). Cursor reads
// each file from its path when it builds the request.
const PICTURES_MAX = 8;

// pictureArgs is the op's pictures, checked; refused before anything is
// done when they are not what the node sends.
function pictureArgs(args) {
  const list = args && args.images;
  if (list === undefined || list === null) return [];
  if (!Array.isArray(list) || list.length > PICTURES_MAX) throw new Error("refused: bad pictures");
  return list.map((p) => {
    const path = p && typeof p.path === "string" ? p.path : "";
    const width = p && Number.isInteger(p.width) && p.width >= 0 ? p.width : -1;
    const height = p && Number.isInteger(p.height) && p.height >= 0 ? p.height : -1;
    if (!path || path.length > 4096 || !(path.startsWith("/") || /^[A-Za-z]:[\\/]/.test(path)) || width < 0 || height < 0) throw new Error("refused: bad pictures");
    return { path, width, height };
  });
}

function pictureUuid() {
  try {
    if (globalThis.crypto && typeof globalThis.crypto.randomUUID === "function") return globalThis.crypto.randomUUID();
  } catch {
    // fall through
  }
  const b = new Uint8Array(16);
  globalThis.crypto.getRandomValues(b);
  return [...b].map((x) => x.toString(16).padStart(2, "0")).join("");
}

function pictureItems(pictures) {
  const now = Date.now();
  return pictures.map((p) => ({ uuid: pictureUuid(), path: p.path, dimension: { width: p.width, height: p.height }, loadedAt: now }));
}

// pictureContext is the context a submit with pictures carries: the
// conversation's own (what a submit without one takes, Cursor's input
// box of that conversation), its pictures replaced by these.
function pictureContext(handle, pictures) {
  let base = null;
  try {
    const ctx = handle && handle.data ? handle.data.context : null;
    // shallow: the other entries keep Cursor's own objects (URIs and the like)
    if (ctx && typeof ctx === "object") base = { ...ctx };
  } catch {
    base = null;
  }
  if (!base || typeof base !== "object") throw new Error("refused: pictures: the conversation's context cannot be read");
  base.selectedImages = pictureItems(pictures);
  return base;
}

// glassDraftPictures adds pictures to the draft in front, the new agent's,
// the way Cursor's own composer adds one (composerContextService.addContext,
// else the handle's context), and waits until the draft holds them all.
async function glassDraftPictures(pictures) {
  const v = glassView();
  if (!v || !v.draft) throw new Error("failed: could not attach the pictures");
  const via = glassDraftComposer(v);
  let handle = via && via.handle;
  try {
    if (!handle) handle = await glassHandle(v, v.id);
    if (!handle || !handle.data) throw new Error("failed: could not attach the pictures");
    const svc = glassService("composerContextService");
    const items = pictureItems(pictures);
    for (const img of items) {
      if (svc && typeof svc.addContext === "function") svc.addContext({ composerHandle: handle, contextType: "selectedImages", value: img });
      else if (typeof handle.setData === "function") handle.setData("context", "selectedImages", (o) => [...(o || []), img]);
      else throw new Error("failed: could not attach the pictures");
    }
    const took = await waitFor(() => {
      const held = handle.data && handle.data.context && handle.data.context.selectedImages;
      return Array.isArray(held) && items.every((i) => held.some((x) => x && x.uuid === i.uuid));
    }, MODEL_TAKEN_MS);
    if (!took) throw new Error("failed: the pictures did not take");
  } finally {
    if (via && via.release) via.release();
  }
}

// glassLoaded: the ids of the conversations Cursor has loaded, or null when
// the list cannot be read as ids.
function glassLoaded(view) {
  try {
    const ids = view.data.getLoadedComposers();
    return Array.isArray(ids) && ids.every((id) => typeof id === "string") ? ids : null;
  } catch {
    return null;
  }
}

// ---------------------------------------------------------------------------
// Glass without the screen: a message, a model or an answer goes to an agent
// through Cursor's services, whatever agent is in front.

// glassModels: what Cursor offers to pick, or null where it cannot say.
function glassModels() {
  const svc = glassService("modelConfigService");
  if (!svc || typeof svc.getAvailableDefaultModels !== "function") return null;
  try {
    const list = svc.getAvailableDefaultModels();
    return Array.isArray(list) ? list.filter((m) => m && typeof m.name === "string" && m.name) : null;
  } catch {
    return null;
  }
}

// effortSpec is the model's reasoning-effort parameter, when it has one:
// an enum whose id is "effort" or "reasoning_effort", or whose name is
// "Effort". efforts are the values that occur on a non-Max variant, in
// definition order; defaultEffort is the default non-Max variant's value.
function effortSpec(model) {
  const defs = model && Array.isArray(model.parameterDefinitions) ? model.parameterDefinitions : [];
  const def = defs.find((d) => {
    const values = d && d.parameterType && d.parameterType.enumParameter && d.parameterType.enumParameter.values;
    if (!Array.isArray(values)) return false;
    const id = String(d.id || "");
    const name = String(d.name || "").toLowerCase();
    return id === "effort" || id === "reasoning_effort" || name === "effort";
  });
  if (!def) return null;
  const id = String(def.id || "");
  const defined = [];
  const seen = new Set();
  for (const v of def.parameterType.enumParameter.values) {
    if (!v || v.value == null) continue;
    const value = clip(String(v.value));
    if (!value || seen.has(value)) continue;
    seen.add(value);
    defined.push(value);
  }
  const nonMax = new Set();
  const onMax = new Set();
  const variants = Array.isArray(model.variants) ? model.variants : [];
  for (const variant of variants) {
    if (!variant || !Array.isArray(variant.parameterValues)) continue;
    const p = variant.parameterValues.find((x) => x && x.id === id && x.value != null);
    if (!p) continue;
    (variant.isMaxMode ? onMax : nonMax).add(clip(String(p.value)));
  }
  let defaultEffort = "";
  const base = variants.find((v) => v && v.isDefaultNonMaxConfig && Array.isArray(v.parameterValues));
  if (base) {
    const p = base.parameterValues.find((x) => x && x.id === id && x.value != null);
    if (p) defaultEffort = clip(String(p.value));
  }
  return { id, efforts: defined.filter((v) => nonMax.has(v)), defaultEffort, nonMax, onMax };
}

// effortParam is the string value of id in a parameter list, or undefined
// when that parameter is not there.
function effortParam(params, id) {
  if (!Array.isArray(params) || !id) return undefined;
  const p = params.find((x) => x && x.id === id);
  return p && p.value != null ? String(p.value) : undefined;
}

// paramsExcept copies a parameter list without the effort parameter. Other
// parameters (context, fast, thinking) stay, values unchanged.
function paramsExcept(list, id) {
  if (!Array.isArray(list)) return [];
  const out = [];
  for (const p of list) {
    if (!p || p.id == null || p.id === id) continue;
    out.push({ id: p.id, value: p.value });
  }
  return out;
}

// baseParams is what a pick starts from: the model's saved preferences, or
// the default non-Max variant when there are none. stripId (the effort
// parameter) is left out so the requested value replaces it.
function baseParams(model, stripId) {
  const svc = glassService("modelConfigService");
  let prefs;
  if (svc && typeof svc.getModelParameterPreferences === "function") {
    try {
      prefs = svc.getModelParameterPreferences(model.name);
    } catch {
      prefs = undefined;
    }
  }
  if (Array.isArray(prefs) && prefs.length) return paramsExcept(prefs, stripId);
  const variants = Array.isArray(model.variants) ? model.variants : [];
  const base = variants.find((v) => v && v.isDefaultNonMaxConfig);
  return paramsExcept(base && base.parameterValues, stripId);
}

// fastParamId is how this model names Fast. Cursor uses id "fast" (values
// true/false, often the strings "true" and "false") or id "speed" (values
// "fast" and "default"). Variants win over the definition, and "fast" wins
// over "speed" when both appear. "" when the model has neither.
function fastParamId(model) {
  const defs = model && Array.isArray(model.parameterDefinitions) ? model.parameterDefinitions : [];
  const seen = new Set();
  for (const variant of Array.isArray(model && model.variants) ? model.variants : []) {
    for (const p of (variant && variant.parameterValues) || []) {
      if (p && (p.id === "fast" || p.id === "speed")) seen.add(p.id);
    }
  }
  if (seen.has("fast")) return "fast";
  if (seen.has("speed")) return "speed";
  if (defs.some((d) => d && d.id === "fast")) return "fast";
  if (defs.some((d) => d && d.id === "speed")) return "speed";
  return "";
}

function fastIsOn(id, value) {
  if (id === "speed") return value === "fast";
  return value === true || value === "true" || value === "fast";
}

function fastIsOff(id, value) {
  if (id === "speed") return value === "default";
  return value === false || value === "false";
}

function nonMaxVariants(model) {
  return (Array.isArray(model && model.variants) ? model.variants : []).filter((v) => v && !v.isMaxMode && Array.isArray(v.parameterValues));
}

function variantHasFast(variant, id, want) {
  return (variant.parameterValues || []).some((p) => p && p.id === id && (want ? fastIsOn(id, p.value) : fastIsOff(id, p.value)));
}

// fastOffer is set when Fast can be turned on without Max. A Fast value that
// exists only on a Max variant is not offered.
function fastOffer(model) {
  const id = fastParamId(model);
  if (!id) return null;
  const variants = nonMaxVariants(model);
  if (!variants.some((v) => variantHasFast(v, id, true))) return null;
  const base = variants.find((v) => v.isDefaultNonMaxConfig);
  return { fast: true, default_fast: !!(base && variantHasFast(base, id, true)) };
}

function fastOnNonMax(model, want) {
  const id = fastParamId(model);
  if (!id) return false;
  return nonMaxVariants(model).some((v) => variantHasFast(v, id, want));
}

// askedFast reads a client's Fast choice. undefined means leave it as it is.
function askedFast(value) {
  if (value == null || value === "") return undefined;
  if (value === true || value === "true") return true;
  if (value === false || value === "false") return false;
  throw new Error("refused: fast must be true or false");
}

// fastWriteValue is the parameter Cursor's resolver matches for this model:
// a boolean when its variants use booleans, otherwise the strings it lists
// ("true"/"false", or "fast"/"default" for speed).
function fastWriteValue(model, on) {
  const id = fastParamId(model);
  if (!id) return null;
  if (id === "speed") return { id, value: on ? "fast" : "default" };
  let asString = false;
  let asBool = false;
  for (const variant of nonMaxVariants(model)) {
    for (const p of variant.parameterValues || []) {
      if (!p || p.id !== "fast") continue;
      if (typeof p.value === "string") asString = true;
      if (typeof p.value === "boolean") asBool = true;
    }
  }
  if (asString && !asBool) return { id, value: on ? "true" : "false" };
  return { id, value: !!on };
}

function setFastParam(params, model, on) {
  const token = fastWriteValue(model, on);
  if (!token) return;
  for (let i = params.length - 1; i >= 0; i -= 1) {
    if (params[i] && params[i].id !== token.id && (params[i].id === "fast" || params[i].id === "speed")) params.splice(i, 1);
  }
  const next = { id: token.id, value: token.value };
  const at = params.findIndex((p) => p && p.id === token.id);
  if (at >= 0) params[at] = next;
  else params.push(next);
}

function hasFastParam(params) {
  return Array.isArray(params) && params.some((p) => p && (p.id === "fast" || p.id === "speed"));
}

// fastParamValue is true or false when the list carries Fast, else undefined.
function fastParamValue(params) {
  if (!hasFastParam(params)) return undefined;
  const p = params.find((x) => x && (x.id === "fast" || x.id === "speed"));
  if (!p) return undefined;
  if (fastIsOn(p.id, p.value)) return true;
  if (fastIsOff(p.id, p.value)) return false;
  return undefined;
}

// currentEffort reads the effort of cfg (the conversation's model config),
// then the model's global preferences. "" when neither has one.
function currentEffort(model, cfg) {
  const spec = effortSpec(model);
  if (!spec) return "";
  const selected = cfg && Array.isArray(cfg.selectedModels) ? cfg.selectedModels[0] : null;
  const params = selected && selected.parameters;
  if (Array.isArray(params) && params.some((p) => p && p.id === spec.id)) return clip(effortParam(params, spec.id) || "");
  const svc = glassService("modelConfigService");
  if (!svc || typeof svc.getModelParameterPreferences !== "function") return "";
  let prefs;
  try {
    prefs = svc.getModelParameterPreferences(model.name);
  } catch {
    return "";
  }
  const value = effortParam(prefs, spec.id);
  return value == null ? "" : clip(value);
}

// currentFast is the Fast value in use, or undefined when this model has no
// Fast choice that can be turned on without Max.
function currentFast(model, cfg) {
  if (!fastOffer(model)) return undefined;
  const selected = cfg && Array.isArray(cfg.selectedModels) ? cfg.selectedModels[0] : null;
  const params = selected && selected.parameters;
  if (hasFastParam(params)) return fastParamValue(params) === true;
  const svc = glassService("modelConfigService");
  if (!svc || typeof svc.getModelParameterPreferences !== "function") return undefined;
  let prefs;
  try {
    prefs = svc.getModelParameterPreferences(model.name);
  } catch {
    return undefined;
  }
  if (!hasFastParam(prefs)) return undefined;
  return fastParamValue(prefs) === true;
}

// sameEffort: an empty effort does not narrow "already this model". A given
// effort matches only when the conversation's parameters already carry it.
function sameEffort(cfg, modelId, effort) {
  if (!effort) return true;
  const models = glassModels() || [];
  const spec = effortSpec(models.find((x) => x && x.name === modelId));
  if (!spec) return false;
  const selected = cfg && cfg.selectedModels && cfg.selectedModels[0];
  const params = selected && selected.parameters;
  if (!Array.isArray(params) || !params.some((p) => p && p.id === spec.id)) return false;
  return effortParam(params, spec.id) === effort;
}

// sameFast: an omitted Fast does not narrow "already this model".
function sameFast(cfg, modelId, fast) {
  if (fast !== true && fast !== false) return true;
  const selected = cfg && cfg.selectedModels && cfg.selectedModels[0];
  const params = selected && selected.parameters;
  if (!hasFastParam(params)) return false;
  return fastParamValue(params) === fast;
}

// modelConfigFor: the model config Cursor's picker would set for modelId,
// refused before anything is done when Cursor would ask the user (Max only,
// a confirmation) or does not offer it. effort "" and an omitted fast keep
// today's config, parameters []. A named effort is healed onto a non-Max
// variant; one the healer cannot keep is refused rather than silently
// changed. fast true or false replaces only that parameter, and is refused
// when the resolved non-Max variant cannot keep it. Omitted fast leaves the
// saved value for the resolver to keep or heal, as before.
function modelConfigFor(modelId, effort, fast) {
  const models = glassModels();
  if (!models) throw new Error("unsupported");
  const m = models.find((x) => x.name === modelId);
  if (!m) throw new Error("refused: unknown model");
  if (modelId !== AUTO_MODEL && m.supportsNonMaxMode === false) throw new Error("refused: max-only");
  if (m.confirmationDialogue) throw new Error("refused: needs confirmation");
  if (fast !== undefined && fast !== true && fast !== false) throw new Error("refused: fast must be true or false");
  const spec = effortSpec(m);
  const wantsFast = fast === true || fast === false;
  if (wantsFast) {
    if (!fastParamId(m)) throw new Error("refused: no fast choice");
    if (!fastOnNonMax(m, fast)) throw new Error("refused: fast needs max");
  }
  if (!effort && !wantsFast) return { modelName: modelId, maxMode: false, selectedModels: [{ modelId, parameters: [] }] };
  const svc = glassService("modelConfigService");
  if (effort) {
    if (!spec || !svc || typeof svc.resolveModelParametersForSubmission !== "function") throw new Error("refused: no effort choice");
    if (!spec.efforts.includes(effort)) {
      // a value that exists only on a Max variant is not an unknown name
      if (spec.onMax.has(effort) && !spec.nonMax.has(effort)) throw new Error("refused: effort needs max");
      throw new Error("refused: unknown effort");
    }
  } else if (!svc || typeof svc.resolveModelParametersForSubmission !== "function") {
    throw new Error("refused: no fast choice");
  }
  const params = baseParams(m, spec ? spec.id : "");
  if (wantsFast) setFastParam(params, m, fast);
  if (effort) params.push({ id: spec.id, value: effort });
  let resolved;
  try {
    resolved = svc.resolveModelParametersForSubmission(modelId, params, false);
  } catch (e) {
    const reason = String((e && e.message) || e);
    throw new Error(reason.startsWith("refused:") ? reason : "refused: no effort choice");
  }
  if (!Array.isArray(resolved) || (effort && effortParam(resolved, spec.id) !== effort)) throw new Error("refused: effort needs max");
  if (wantsFast && fastParamValue(resolved) !== fast) throw new Error("refused: fast not available at this effort");
  return { modelName: modelId, maxMode: false, selectedModels: [{ modelId, parameters: resolved }] };
}

function glassModelOf(view, id) {
  try {
    const d = id ? view.data.getComposerDataIfLoaded(id) : undefined;
    const cfg = d && d.modelConfig;
    return cfg && typeof cfg.modelName === "string" ? cfg : null;
  } catch {
    return null;
  }
}

function glassModelList(view, conversation) {
  const models = glassModels();
  if (!models) return null;
  if (conversation && GLASS_DRAFT.test(conversation)) throw new Error("not-found");
  const id = conversation || view.id;
  const list = models.slice(0, 200).map((m) => {
    const spec = effortSpec(m);
    const offer = fastOffer(m);
    const row = {
      id: clip(m.name),
      display: clip(m.clientDisplayName || m.name),
      max_only: m.name !== AUTO_MODEL && m.supportsNonMaxMode === false,
      needs_confirmation: !!m.confirmationDialogue,
      efforts: spec ? spec.efforts : [],
      default_effort: spec ? spec.defaultEffort : "",
    };
    if (offer) {
      row.fast = true;
      row.default_fast = offer.default_fast;
    }
    return row;
  });
  const cfg = glassModelOf(view, id);
  const current = cfg ? cfg.modelName : "";
  const known = list.find((m) => m.id === current);
  const knownModel = models.find((m) => m.name === current);
  const fastNow = knownModel ? currentFast(knownModel, cfg) : undefined;
  return {
    conversation: conversation || view.conv,
    current: {
      model_id: clip(current),
      display: current === AUTO_MODEL ? "Auto" : known ? known.display : clip(current),
      max_mode: !!(cfg && cfg.maxMode),
      auto: current === AUTO_MODEL,
      effort: knownModel ? currentEffort(knownModel, cfg) : "",
      ...(typeof fastNow === "boolean" ? { fast: fastNow } : {}),
    },
    multi_model: false,
    models: list,
  };
}

// glassAgent: a reference to agent id from Cursor's agent repository, loaded
// if it is not; the caller disposes of it.
async function glassAgent(id) {
  const repo = glassService("agentRepositoryService");
  if (!repo || typeof repo.loadAgent !== "function") throw new Error("unsupported");
  let ref = null;
  try {
    ref = (typeof repo.getAgent === "function" ? repo.getAgent(id) : null) || (await repo.loadAgent(id));
  } catch {
    ref = null;
  }
  if (!ref) throw new Error("not-found");
  return ref;
}

function release(ref) {
  try {
    if (ref && typeof ref.dispose === "function") ref.dispose();
  } catch {
    // already gone
  }
}

function glassBusy(view, id) {
  try {
    const d = view.data.getComposerDataIfLoaded(id);
    const held = askHeld(view, id); // always, so generating can release the hold
    return (!!d && d.status === "generating") || pendingAsks(view, id).length > 0 || held;
  } catch {
    askHeld(view, id); // still expire a 15 s hold when the composer cannot be read
    return true;
  }
}

// glassSetModel sets the model of one conversation (or the draft in front)
// the way Cursor's picker does for it, leaving the default for new agents.
async function glassSetModel(view, modelId, conversation, effort, fast) {
  if (conversation && GLASS_DRAFT.test(conversation)) throw new Error("not-found");
  const id = conversation || view.id;
  if (!id) throw new Error("not-found");
  const config = modelConfigFor(modelId, effort || "", fast);
  if (glassBusy(view, id)) throw new Error("busy");
  const now = glassModelOf(view, id);
  // the same model at the requested effort (or any effort, when none was
  // named) and the requested Fast (or whatever it is, when none was named)
  // is already set
  if (now && now.modelName === modelId && !now.maxMode && sameEffort(now, modelId, effort || "") && sameFast(now, modelId, fast)) return { conversation: conversation || view.conv, model_id: modelId, max_mode: false };
  let ref = null;
  try {
    let handle = conversation ? (typeof view.data.getHandleIfLoaded === "function" ? view.data.getHandleIfLoaded(id) : null) : await glassHandle(view, id);
    if (!handle && conversation) {
      ref = await glassAgent(id);
      handle = ref.composerDataHandle;
    }
    if (!handle) throw new Error("not-found");
    glassService("modelConfigService").setModelConfigForComposer(handle, config);
    const took = await waitFor(() => {
      const cfg = glassModelOf(view, id) || (handle.data && handle.data.modelConfig);
      return cfg && cfg.modelName === modelId ? cfg : null;
    }, MODEL_TAKEN_MS);
    if (!took) throw new Error("failed: model did not take");
    return { conversation: conversation || view.conv, model_id: modelId, max_mode: !!took.maxMode };
  } finally {
    release(ref);
  }
}

// SUBMIT_TAKEN_MS bounds the wait for Cursor to take a message sent without
// the screen: it has sent the request, finished the turn, or the agent runs.
const SUBMIT_TAKEN_MS = 15000;

// followBehavior is the desktop's choice for a message sent while a turn
// runs: steer inserts it, anything else waits in Cursor's queue.
function followBehavior() {
  let v = "";
  try {
    const svc = glassService("configurationService");
    v = String((svc && typeof svc.getValue === "function" && svc.getValue("cursor.composer.queueMessageDefaultBehavior")) || "");
  } catch {
    v = "";
  }
  if (v === "steer" || v === "queue" || v === "send" || v === "stop-and-send") return v;
  return "queue";
}

// followWantsSteer is true when this conversation would insert the message
// into the running turn.
function followWantsSteer(ref) {
  if (followBehavior() !== "steer") return false;
  try {
    return typeof ref.isQueueSteeringAvailable === "function" && ref.isQueueSteeringAvailable() === true;
  } catch {
    return false;
  }
}

function queueIdSet(ref) {
  const ids = new Set();
  try {
    const items = typeof ref.getQueueItems === "function" ? ref.getQueueItems() : null;
    if (Array.isArray(items)) {
      for (const it of items) {
        if (it && typeof it.id === "string" && it.id) ids.add(it.id);
      }
    }
  } catch {
    // a window that cannot list its queue still sends
  }
  return ids;
}

// glassQueueRemove drops one of Cursor's own queued messages. The handle is
// always disposed. gone: the item is not in getQueueItems.
async function glassQueueRemove(conversation, itemId) {
  glassViewOrRefuse();
  if (!conversation || GLASS_DRAFT.test(conversation)) throw new Error("not-found");
  if (!QUEUED_ID.test(itemId)) throw new Error("gone");
  const ref = await glassAgent(conversation);
  try {
    if (typeof ref.getQueueItems !== "function" || typeof ref.removeFromQueue !== "function") throw new Error("unsupported");
    let items;
    try {
      items = ref.getQueueItems();
    } catch {
      throw new Error("unsupported");
    }
    if (!Array.isArray(items)) throw new Error("unsupported");
    if (!items.some((it) => it && it.id === itemId)) throw new Error("gone");
    try {
      await ref.removeFromQueue(itemId);
    } catch {
      throw new Error("unsupported");
    }
    return { ok: true };
  } finally {
    release(ref);
  }
}

// glassFollow says whether a new message joins the running turn ("steer")
// or waits ("queue").
async function glassFollow(conversation) {
  const view = glassViewOrRefuse();
  if (!view) throw new Error("unsupported");
  if (!conversation || GLASS_DRAFT.test(conversation)) throw new Error("not-found");
  const ref = await glassAgent(conversation);
  try {
    let available = false;
    try {
      available = typeof ref.isQueueSteeringAvailable === "function" && ref.isQueueSteeringAvailable() === true;
    } catch {
      available = false;
    }
    const native = typeof ref.getQueueItems === "function" && typeof ref.removeFromQueue === "function" && typeof ref.submitMessage === "function";
    return { mode: followWantsSteer(ref) ? "steer" : "queue", steering: available, native_queue: native };
  } finally {
    release(ref);
  }
}

// glassSubmit sends text to conversation through its agent, in front or
// not, and leaves the screen as it is. modelId, when given, becomes the
// conversation's model from this turn on, as a pick in Cursor would;
// effort, when given, is that model's reasoning effort. Neither is written
// to the global parameter preferences. now sends while the turn already
// runs: into it when Cursor steers, or straight out of Cursor's queue.
// pictures go in the message's context (pictureContext); a conversation
// whose context cannot be read is refused before anything is sent.
async function glassSubmit(text, conversation, modelId, effort, fast, now, pictures = [], enqueue = false) {
  const view = glassViewOrRefuse();
  if (!conversation || GLASS_DRAFT.test(conversation) || !text) throw new Error("not-found");
  let config = null;
  try {
    config = modelId || effort || fast === true || fast === false ? modelConfigFor(modelId, effort || "", fast) : null;
  } catch (e) {
    // "unsupported" here is a window without the model service, not an old
    // script: the node must not fall back to typing it in
    if (e && e.message === "unsupported") throw new Error("refused: this window cannot pick models");
    throw e;
  }
  const busy = glassBusy(view, conversation);
  if (busy && ((!now && !enqueue) || askHeld(view, conversation))) throw new Error("busy");
  const ref = await glassAgent(conversation);
  let released = false;
  const drop = () => {
    if (released) return;
    released = true;
    release(ref);
  };
  if (typeof ref.submitMessage !== "function") {
    drop();
    throw new Error("unsupported");
  }
  if (glassBusy(view, conversation) && ((!now && !enqueue) || askHeld(view, conversation))) {
    drop();
    throw new Error("busy");
  }
  let context = null;
  if (pictures.length) {
    try {
      const handle = ref.composerDataHandle || (typeof view.data.getHandleIfLoaded === "function" ? view.data.getHandleIfLoaded(conversation) : null);
      context = pictureContext(handle, pictures);
    } catch (e) {
      drop();
      throw e;
    }
  }
  // Queue-only requires a running composer, readable native rows and no steer.
  // Refuse before submit if any precondition changed since follow().
  let previous;
  if (enqueue) {
    try {
      const rows = queuedOf(view.data, conversation);
      const all = queuedItems();
      if (now || pictures.length || !rows || !all || all.incomplete || all.length >= QUEUED_MAX || rows.length >= QUEUED_MAX_CONV ||
          view.data.getComposerDataIfLoaded(conversation)?.status !== "generating" || pendingAsks(view, conversation).length ||
          followWantsSteer(ref) || typeof ref.removeFromQueue !== "function" || !Array.isArray(ref.getQueueItems())) throw new Error();
      previous = new Set(rows.map((r) => r.id));
    } catch {
      drop();
      throw new Error("busy");
    }
  }
  const before = now ? queueIdSet(ref) : null;
  let taken;
  const told = new Promise((resolve) => (taken = resolve));
  const opts = { onDidSendRequest: () => taken("sent") };
  if (config) opts.modelConfig = config;
  if (context) opts.context = context;
  let run;
  try {
    run = Promise.resolve(ref.submitMessage(text, opts));
  } catch (e) {
    run = Promise.reject(e);
  }
  if (enqueue) {
    // submitMessage also fires onDidSendRequest for a queued item. Require
    // the new native id and exact query; never promote, steer or re-submit.
    let failed = false;
    run.catch(() => { failed = true; });
    try {
      const entry = await waitFor(() => {
        const items = ref.getQueueItems();
        const matches = items.filter((it) => it && !previous.has(it.id) && (it.query ?? it.text) === text);
        if (matches.length !== 1) return failed ? { failed } : null;
        const id = matches[0].id;
        const rows = queuedOf(view.data, conversation) || [];
        const position = rows.findIndex((it) => it.id === id) + 1;
        return position ? { item_id: id, position } : null;
      }, SUBMIT_TAKEN_MS);
      if (!entry || entry.failed) throw new Error();
      report(true);
      return entry;
    } catch {
      throw new Error("failed: unconfirmed");
    } finally {
      drop();
    }
  }
  if (!now) {
    // the reference lives until submit settles; a running turn or the
    // request callback is what proves the message went out
    run.then(() => {}, () => taken("refused")).finally(drop);
    const running = waitFor(() => {
      try {
        const d = view.data.getComposerDataIfLoaded(conversation);
        return d && d.status === "generating" ? "running" : null;
      } catch {
        return null;
      }
    }, SUBMIT_TAKEN_MS);
    const how = await Promise.race([told, running]);
    if (how === "refused") throw new Error("failed: Cursor refused the message");
    if (!how) throw new Error("failed: unconfirmed");
    return { sent: true, conversation };
  }
  try {
    // already generating: a running status is not proof this message went out
    let mark = "pending";
    const finished = run.then(
      () => {
        if (mark === "pending") mark = "done";
        return mark;
      },
      () => {
        mark = "refused";
        taken("refused");
        return "refused";
      }
    );
    const first = await Promise.race([told, finished, sleep(SUBMIT_TAKEN_MS).then(() => "timeout")]);
    if (mark === "pending") await Promise.race([finished, sleep(2000)]);
    if (mark === "refused" || first === "refused") throw new Error("failed: Cursor refused the message");
    if (first === "timeout" && mark === "pending") throw new Error("failed: unconfirmed");
    const fresh = [...queueIdSet(ref)].filter((id) => !before.has(id));
    let how = "sent";
    if (fresh.length) {
      const id = fresh[fresh.length - 1];
      let promoted = false;
      if (followWantsSteer(ref) && typeof ref.promoteQueueItemToSteer === "function") {
        try {
          promoted = (await ref.promoteQueueItemToSteer(id)) === true;
        } catch {
          promoted = false;
        }
      }
      if (promoted) how = "steer";
      else {
        if (typeof ref.submitQueueItemNow !== "function") throw new Error("unsupported");
        await ref.submitQueueItemNow(id);
        how = "queue";
      }
    } else if (busy && followWantsSteer(ref) && (first === "sent" || mark === "done")) {
      how = "steer";
    }
    return { sent: true, conversation, how };
  } finally {
    drop();
  }
}

// Questions an agent waits on (Cursor's ask_question tool): Cursor shows a
// form in the conversation and the agent stands still, not generating,
// until it is answered or skipped. Reported bounded, ASK_TAIL the last
// messages of at most ASK_SCAN loaded conversations; ASKS_EVERY_MS between
// two looks.
const ASK_TOOL = "ask_question";
const ASK_OTHER = "__freeform_other__";
const ASK_MAX = 8;
const ASK_QUESTIONS = 128;
const ASK_OPTIONS = 256;
// UTF-8 bytes of one form. Eight of these, on their own message, stay under the node's 1 MiB read.
const ASK_FORM_BYTES = 96 * 1024;
const ASK_FRAME = 900 * 1024;
const ASK_TAIL = 40;
const ASK_SCAN = 64;
const ASKS_EVERY_MS = 1000;
const ASK_TAKEN_MS = 3000;
const ASK_HOLD_MS = 15000; // after an answer, submit stays busy until that turn has run and ended, or this long
const askHold = new Map(); // conversation id -> { since, from }

function holdAsk(view, id) {
  let from = "";
  try {
    const d = view.data.getComposerDataIfLoaded(id);
    from = (d && d.status) || "";
  } catch {
    // still hold: the form is gone and the turn may not have started
  }
  askHold.set(id, { since: performance.now(), from });
}

function askHeld(view, id) {
  const h = askHold.get(id);
  if (!h) return false;
  if (performance.now() - h.since >= ASK_HOLD_MS) {
    askHold.delete(id);
    return false;
  }
  try {
    const d = view.data.getComposerDataIfLoaded(id);
    if (!d) return true;
    const status = d.status || "";
    if (status === "generating") {
      h.ran = true;
      return true;
    }
    // after the answer's turn has run, the hold ends when it leaves generating
    if (h.ran && (status === "completed" || status === "aborted" || status === "none")) {
      askHold.delete(id);
      return false;
    }
    // only a change away from the status at hold-start counts as done: the
    // form often sits on an already-completed composer. An unread status
    // (from "") must not count as that change, or a later completed read
    // would drop the hold before generating starts.
    if (h.from && status !== h.from && (status === "completed" || status === "aborted" || status === "none")) {
      askHold.delete(id);
      return false;
    }
  } catch {
    return true;
  }
  return true;
}

// toolDecisions: the conversation's tool-call capability, the one that
// takes or skips a pending call.
function toolDecisions(handle) {
  const caps = handle && handle.data && handle.data.capabilities;
  const list = Array.isArray(caps) ? caps : caps && typeof caps === "object" ? Object.values(caps) : [];
  return list.find((c) => c && ["acceptToolCall", "rejectToolCall", "getPendingDecisionBubbleIdForToolCall", "getBubbleData"].every((f) => typeof c[f] === "function")) || null;
}

function askParams(p) {
  const v = p && p.case === "askQuestionParams" ? p.value : p;
  return v && Array.isArray(v.questions) ? v : null;
}

function askBytes(s) {
  return new TextEncoder().encode(String(s == null ? "" : s)).length;
}

function askOf(conversation, t) {
  const p = askParams(t.params);
  if (!p) return null;
  const toolCallId = clip(t.toolCallId);
  if (!toolCallId) return null;
  const shell = () => ({ conversation, tool_call_id: toolCallId, oversize: true });
  let bytes = askBytes(p.title);
  let count = 0;
  const questions = [];
  for (const q of p.questions) {
    if (!q || typeof q.id !== "string" || !q.id || q.id.length > 128) continue;
    count += 1;
    if (count > ASK_QUESTIONS) return shell();
    const all = Array.isArray(q.options) ? q.options : [];
    const prompt = String(q.prompt == null ? "" : q.prompt);
    bytes += askBytes(prompt);
    if (bytes > ASK_FORM_BYTES) return shell();
    const options = [];
    for (const o of all) {
      if (!o || typeof o.id !== "string" || !o.id || o.id.length > 128) continue;
      if (options.length >= ASK_OPTIONS) return shell();
      const label = String(o.label == null ? "" : o.label);
      bytes += askBytes(label);
      if (bytes > ASK_FORM_BYTES) return shell();
      options.push({ id: o.id, label });
    }
    questions.push({ id: q.id, prompt, allow_multiple: !!q.allowMultiple, options });
  }
  if (!questions.length) return null;
  const title = String(p.title == null ? "" : p.title);
  return { conversation, tool_call_id: toolCallId, title, questions };
}

// pendingAsks: the questions waiting in conversation only, or in every
// conversation Cursor has loaded.
function pendingAsks(view, only) {
  const out = [];
  if (typeof view.data.getHandleIfLoaded !== "function" || typeof view.data.getLoadedConversation !== "function") return out;
  let ids;
  try {
    ids = only ? [only] : view.data.getLoadedComposers();
  } catch {
    return out;
  }
  if (!Array.isArray(ids)) return out;
  for (const id of ids.slice(0, ASK_SCAN)) {
    if (typeof id !== "string" || !id || GLASS_DRAFT.test(id)) continue;
    try {
      const d = view.data.getComposerDataIfLoaded(id);
      if (d && d.status === "generating") continue;
      const handle = view.data.getHandleIfLoaded(id);
      const cap = toolDecisions(handle);
      const bubbles = cap ? view.data.getLoadedConversation(handle) : null;
      if (!Array.isArray(bubbles)) continue;
      for (const b of bubbles.slice(-ASK_TAIL)) {
        const t = b && b.toolFormerData;
        if (!t || t.name !== ASK_TOOL || typeof t.toolCallId !== "string" || !t.toolCallId || t.toolCallId.length > 128) continue;
        if (((t.additionalData && t.additionalData.status) || "pending") !== "pending") continue;
        if (cap.getPendingDecisionBubbleIdForToolCall(t.toolCallId) == null) continue;
        const ask = askOf(id, t);
        if (ask && d && childOf(id, d)) ask.subagent = true;
        if (ask) out.push(ask);
        if (out.length >= ASK_MAX) return out;
      }
    } catch {
      continue;
    }
  }
  return out;
}

let asksSeen = { at: -Infinity, asks: [] };

function glassAsks() {
  const now = performance.now();
  if (now - asksSeen.at < ASKS_EVERY_MS) return asksSeen.asks;
  const view = glassView();
  asksSeen = { at: now, asks: view ? pendingAsks(view) : [] };
  return asksSeen.asks;
}

// answerQuestion answers (or skips) the question tool call waiting in a
// conversation as Cursor's form would: a pick for every question, "Other"
// with its text where args.other gives one. Nothing is done unless the
// whole answer fits the questions.
async function answerQuestion(args) {
  const view = glassViewOrRefuse();
  const conversation = String(args.conversation || "");
  const tc = String(args.tool_call_id || "");
  if (!conversation || !tc || GLASS_DRAFT.test(conversation)) throw new Error("not-found");
  const handle = typeof view.data.getHandleIfLoaded === "function" ? view.data.getHandleIfLoaded(conversation) : null;
  const cap = toolDecisions(handle);
  if (!cap) throw new Error("gone");
  const bubble = cap.getPendingDecisionBubbleIdForToolCall(tc);
  const data = bubble == null ? null : cap.getBubbleData(bubble);
  const p = data && askParams(data.params);
  if (!p) throw new Error("gone");
  asksSeen.at = -Infinity;
  if (args.skip === true) {
    Promise.resolve(cap.rejectToolCall(tc, { skipReason: "user" })).catch(() => {});
    const gone = await waitFor(() => {
      if (cap.getPendingDecisionBubbleIdForToolCall(tc) == null) return true;
      const b = cap.getBubbleData(bubble);
      const s = b && b.additionalData && b.additionalData.status;
      return !!s && s !== "pending";
    }, ASK_TAKEN_MS);
    if (!gone) throw new Error("failed: skip did not take");
    asksSeen.at = -Infinity;
    holdAsk(view, conversation);
    return { skipped: true };
  }
  const picks = args.answers && typeof args.answers === "object" ? args.answers : {};
  const other = args.other && typeof args.other === "object" ? args.other : {};
  const ids = new Set(p.questions.map((q) => q && q.id));
  if ([...Object.keys(picks), ...Object.keys(other)].some((k) => !ids.has(k))) throw new Error("refused: unknown question");
  const selections = {};
  const texts = {};
  for (const q of p.questions) {
    const known = new Set((Array.isArray(q.options) ? q.options : []).map((o) => o && o.id));
    const chosen = [...new Set(Array.isArray(picks[q.id]) ? picks[q.id].map(String) : [])];
    if (chosen.some((id) => !known.has(id))) throw new Error("refused: unknown option");
    const free = typeof other[q.id] === "string" ? other[q.id].trim() : "";
    if (free) chosen.push(ASK_OTHER);
    if (!chosen.length) throw new Error("refused: unanswered");
    if (!q.allowMultiple && chosen.length > 1) throw new Error("refused: one answer only");
    selections[q.id] = chosen;
    if (free) texts[q.id] = free;
  }
  cap.setBubbleData(bubble, { additionalData: { ...(data.additionalData || {}), status: "pending", currentSelections: selections, freeformTexts: texts, freeformRichTexts: {} } });
  // may settle only once the agent goes on: the form's state tells
  Promise.resolve(cap.acceptToolCall(tc)).catch(() => {});
  const ok = await waitFor(() => {
    const b = cap.getBubbleData(bubble);
    return b && b.additionalData && b.additionalData.status === "submitted";
  }, ASK_TAKEN_MS);
  if (!ok) throw new Error("failed: answer did not take");
  asksSeen.at = -Infinity;
  holdAsk(view, conversation);
  return { answered: true };
}

// What runs in the window: every conversation Cursor has loaded and runs,
// in front or not, each with the tool call in progress where one shows,
// read from Cursor's services (in a classic window only where the same
// root carries them). RUNNING_MAX bounds the conversations a report names
// (a report that leaves some out says so), RUNNING_TAIL the messages
// looked at for the tool call, RUNNING_ARG each argument passed on,
// RUNNING_RAW the raw arguments read when nothing else names them.
const RUNNING_MAX = 32;
const RUNNING_TAIL = 20;
const RUNNING_ARG = 300;
const RUNNING_RAW = 64 * 1024;
// SUMMARY_KEYS are the arguments the node's one-line tool summary reads, in
// its order (summaryKeys in internal/cursor/hooks; a test keeps them the
// same): never a tool's output or a file's content.
const SUMMARY_KEYS = ["description", "commandDescription", "command", "file_path", "filePath", "target_file", "targetFile", "path", "relative_workspace_path", "relativeWorkspacePath", "query", "pattern", "glob_pattern", "globPattern", "search_term", "searchTerm", "url"];
// a tool call's status, or the status Cursor keeps beside it, once it is over
const TOOL_OVER = new Set(["completed", "success", "error", "failed", "cancelled", "canceled", "aborted", "rejected", "submitted", "skipped"]);

// runningConversations: the conversations Cursor runs in this window, in id
// order, drafts left out, at most RUNNING_MAX (out.incomplete when more
// run); null when its services cannot say, which is not "none runs".
function runningConversations() {
  const data = serviceIn(rootInstantiation(), "composerDataService");
  if (!data || typeof data.getLoadedComposers !== "function" || typeof data.getComposerDataIfLoaded !== "function") return null;
  try {
    const ids = data.getLoadedComposers();
    if (!Array.isArray(ids) || ids.some((id) => typeof id !== "string")) return null;
    const out = [];
    for (const id of [...new Set(ids)].sort()) {
      if (!id || id.length > 128 || GLASS_DRAFT.test(id)) continue;
      const d = data.getComposerDataIfLoaded(id);
      if (!d || d.status !== "generating") continue;
      if (out.length >= RUNNING_MAX) {
        out.incomplete = true;
        break;
      }
      const run = { conversation: id };
      const tool = toolInProgress(data, id);
      if (tool) run.tool = tool;
      out.push(run);
    }
    return out;
  } catch {
    return null;
  }
}

// toolInProgress: the newest tool call of conversation id that is not over,
// among its last RUNNING_TAIL messages and after its last message with text
// (what the agent wrote after a call is a later step); a task left running
// in the background is not it, a question is reported on its own. Null when
// none shows or it cannot be read.
function toolInProgress(data, id) {
  try {
    if (typeof data.getHandleIfLoaded !== "function" || typeof data.getLoadedConversation !== "function") return null;
    const handle = data.getHandleIfLoaded(id);
    const bubbles = handle ? data.getLoadedConversation(handle) : null;
    if (!Array.isArray(bubbles)) return null;
    for (const b of bubbles.slice(-RUNNING_TAIL).reverse()) {
      const t = b && b.toolFormerData;
      if (!t) {
        if (b && typeof b.text === "string" && b.text.trim()) return null;
        continue;
      }
      const beside = t.additionalData || {};
      if (TOOL_OVER.has(String(t.status || "")) || TOOL_OVER.has(String(beside.status || "")) || beside.backgrounded === true) continue;
      if (typeof t.name !== "string" || !t.name || t.name === ASK_TOOL) return null;
      return { name: clip(t.name), args: toolArgs(t) };
    }
  } catch {
    // no tool line rather than a wrong one
  }
  return null;
}

// toolArgs: of a tool call's arguments only the ones the node's summary
// reads, each cut at RUNNING_ARG, from the agent's call, else its
// parameters, else its raw arguments. A command's description that the
// parameters name commandDescription is left out next to a description.
function toolArgs(t) {
  const call = t.toolCall && t.toolCall.tool && t.toolCall.tool.value;
  const sources = [call && call.args, argsObject(t.params)];
  const out = {};
  const take = (k, v) => {
    if (k === "commandDescription" && Object.hasOwn(out, "description")) return;
    if (typeof v === "string" && v.trim()) out[k] = v.slice(0, RUNNING_ARG);
  };
  for (const k of SUMMARY_KEYS) {
    for (const src of sources) {
      if (!src || typeof src !== "object") continue;
      take(k, src[k]);
      if (Object.hasOwn(out, k)) break;
    }
  }
  if (Object.keys(out).length === 0) {
    const raw = argsObject(t.rawArgs);
    for (const k of SUMMARY_KEYS) take(k, raw && raw[k]);
  }
  return out;
}

// argsObject: a tool call's parameters as an object: a oneof's value, a
// message, or JSON text up to RUNNING_RAW; null otherwise.
function argsObject(p) {
  if (typeof p === "string") {
    if (p.length > RUNNING_RAW) return null;
    try {
      const v = JSON.parse(p);
      return v && typeof v === "object" ? v : null;
    } catch {
      return null; // still streaming
    }
  }
  if (!p || typeof p !== "object") return null;
  return typeof p.case === "string" && p.value && typeof p.value === "object" ? p.value : p;
}

// The terminals a window runs: shell calls its loaded conversations left
// running in the background (Cursor's "N Terminal" above the prompt),
// whether the conversation itself still runs or not. TERMINALS_MAX bounds
// them (a report that leaves some out says so), TERMINALS_TAIL the messages
// looked at in each conversation. Each names its conversation, the call's
// id, of its arguments only the ones the node's summary reads (as for a
// tool in progress), and when it started; never its output.
// A conversation's messages are read again only when stopKey changes, or
// TERMINALS_REFRESH_MS after a read that found a terminal (one ending need
// not change the key).
const TERMINALS_MAX = 16;
const TERMINALS_TAIL = 120;
const TERMINALS_REFRESH_MS = 5000;
const QUEUED_MAX = 32;
const QUEUED_MAX_CONV = 8;
const QUEUED_ID = /^[A-Za-z0-9_-]{1,64}$/;
let terminalCache = new Map();

// terminalsOf: the terminals conversation id runs, in their order.
function terminalsOf(data, id) {
  const handle = data.getHandleIfLoaded(id);
  const bubbles = handle ? data.getLoadedConversation(handle) : null;
  if (!Array.isArray(bubbles)) return [];
  const out = [];
  for (const b of bubbles.slice(-TERMINALS_TAIL)) {
    const t = b && b.toolFormerData;
    if (!t || (t.additionalData || {}).backgrounded !== true || toolOver(t)) continue;
    const args = toolArgs(t);
    if (!args.command) continue; // a task or a subagent left running is not a terminal
    const term = { conversation: id, args };
    if (typeof t.toolCallId === "string" && t.toolCallId && t.toolCallId.length <= 128) term.id = t.toolCallId;
    const at = typeof b.createdAt === "string" ? Date.parse(b.createdAt) : NaN;
    if (Number.isFinite(at) && at > 0) term.started_at = at;
    out.push(term);
  }
  return out;
}

// backgroundTerminals: the terminals still running, conversations in id
// order and calls in their order; null when Cursor's services cannot say.
function backgroundTerminals() {
  const data = serviceIn(rootInstantiation(), "composerDataService");
  if (!data || typeof data.getLoadedComposers !== "function" || typeof data.getComposerDataIfLoaded !== "function" || typeof data.getHandleIfLoaded !== "function" || typeof data.getLoadedConversation !== "function") return null;
  try {
    const ids = data.getLoadedComposers();
    if (!Array.isArray(ids) || ids.some((id) => typeof id !== "string")) return null;
    const now = Date.now();
    const next = new Map();
    const out = [];
    for (const id of [...new Set(ids)].sort()) {
      if (!id || id.length > 128 || GLASS_DRAFT.test(id)) continue;
      const d = data.getComposerDataIfLoaded(id);
      if (!d) continue;
      const key = stopKey(d);
      const known = terminalCache.get(id);
      let entry = known && known.key === key && (known.terms.length === 0 || now - known.at < TERMINALS_REFRESH_MS) ? known : null;
      if (!entry) {
        let terms = [];
        try {
          terms = terminalsOf(data, id);
        } catch {
          terms = [];
        }
        entry = { key, at: now, terms };
      }
      next.set(id, entry);
      for (const term of entry.terms) {
        if (out.length >= TERMINALS_MAX) {
          out.incomplete = true;
          break;
        }
        out.push(term);
      }
    }
    terminalCache = next;
    return out;
  } catch {
    return null;
  }
}

// queuedText is query on one line, cut at RUNNING_ARG UTF-16 code units
// (the same cut as a terminal argument).
function queuedText(s) {
  return String(s || "")
    .replace(/\s+/g, " ")
    .trim()
    .slice(0, RUNNING_ARG);
}

// queuedOf: Cursor's own send-queue items of a loaded conversation, in
// their order; null when this conversation's list cannot be read.
function queuedOf(data, id) {
  const handle = typeof data.getHandleIfLoaded === "function" ? data.getHandleIfLoaded(id) : null;
  const d = typeof data.getComposerDataIfLoaded === "function" ? data.getComposerDataIfLoaded(id) : null;
  const raw = handle && handle.data && Array.isArray(handle.data.queueItems) ? handle.data.queueItems : d && Array.isArray(d.queueItems) ? d.queueItems : null;
  if (!raw) return null;
  const out = [];
  for (const it of raw) {
    if (!it || typeof it.id !== "string" || !QUEUED_ID.test(it.id)) continue;
    if (out.length >= QUEUED_MAX_CONV) {
      out.incomplete = true;
      break;
    }
    const item = { conversation: id, id: it.id, text: queuedText(typeof it.query === "string" ? it.query : "") };
    if (typeof it.modelOverride === "string" && it.modelOverride && it.modelOverride.length <= 64) item.model = it.modelOverride;
    out.push(item);
  }
  return out;
}

// queuedItems: Cursor's own send queue of the loaded conversations, in id
// order; null when this is not an agent window or no conversation's list
// can be read ([] is none). Drafts are left out. QUEUED_MAX_CONV bounds each
// conversation, QUEUED_MAX the window (a report that leaves some out says so).
function queuedItems() {
  if (!isGlass()) return null;
  const data = serviceIn(rootInstantiation(), "composerDataService");
  if (!data || typeof data.getLoadedComposers !== "function" || typeof data.getComposerDataIfLoaded !== "function") return null;
  try {
    const ids = data.getLoadedComposers();
    if (!Array.isArray(ids) || ids.some((id) => typeof id !== "string")) return null;
    const out = [];
    let readable = false;
    for (const id of [...new Set(ids)].sort()) {
      if (!id || id.length > 128 || GLASS_DRAFT.test(id)) continue;
      let items;
      try {
        items = queuedOf(data, id);
      } catch {
        items = null;
      }
      if (!Array.isArray(items)) continue;
      readable = true;
      for (const item of items) {
        if (out.length >= QUEUED_MAX) {
          out.incomplete = true;
          break;
        }
        out.push(item);
      }
      if (items.incomplete) out.incomplete = true;
    }
    if (!readable) return null;
    return out;
  } catch {
    return null;
  }
}

// withRunning adds to a window's state what runs in it, the terminals it
// runs, and Cursor's own send queue, unless that cannot be read.
function withRunning(data) {
  const running = runningConversations();
  if (running) {
    data.running = running;
    if (running.incomplete) data.running_incomplete = true;
  }
  const terminals = backgroundTerminals();
  if (terminals) {
    data.terminals = terminals;
    if (terminals.incomplete) data.terminals_incomplete = true;
  }
  const queued = queuedItems();
  if (queued != null) {
    data.queued = queued;
    if (queued.incomplete) data.queued_incomplete = true;
  }
  return data;
}

// What stopped in an agent window: the loaded conversations that do not
// run and stand on an abnormal end, and never any text of them. Cursor
// keeps a turn's error on the conversation (submitErrorDetails, with
// resumeOnRetry once the turn had output; without it the failed message is
// back in the input box), a background task's failed wake-up as an error on
// its last message, and a turn whose stream ended without a closing message
// as an ordinary end. Shapes: error; midturn (after the user's last message
// the agent's last step is a tool call, thinking or empty); unanswered (the
// user's message is the last step). Left out: drafts, subagents, what runs
// or waits on a question or approval, stops by hand, closing answers (also
// one a finished turn closed with a notice on it, such as the model Cursor
// switched to after a safety filter, when Cursor offers no resume), and
// stops older than STOP_AGE_MS. Cursor stores a conversation without its
// abort reason, so one that came back from storage aborted, and that this
// window has not seen run since, may have been stopped by hand: left out
// too. A conversation is looked at again only when its status, messages or
// error changed, or STOP_REFRESH_MS has passed.
const STOP_MAX = 16;
const STOP_TAIL = 40;
const STOP_AGE_MS = 2 * 60 * 60 * 1000;
const STOP_REFRESH_MS = 30000;
const STATUSES_MAX = 128;
const RAN_MAX = 512;
const STATUS_WORD = /^[a-z][a-z_-]{0,31}$/;
const BUTTON_ID = /^[a-z0-9][a-z0-9-]{0,47}$/;
// aiserver.v1.ConversationMessage.MessageType
const BUBBLE_HUMAN = 1;
// the Stop button ("user"), a stop from another device, a conversation moved
// elsewhere: none is Cursor's to resume
const LEFT_ALONE = new Set(["user", "remote_control", "migration"]);
const BACKGROUND_RETRY = "retry-background-completion";
// the codes of a transport error (Connect's Code enum)
const CONNECT_CODES = ["", "canceled", "unknown", "invalid_argument", "deadline_exceeded", "not_found", "already_exists", "permission_denied", "resource_exhausted", "failed_precondition", "aborted", "out_of_range", "unimplemented", "internal", "unavailable", "data_loss", "unauthenticated"];

let stopCache = new Map();
// the conversations this window has seen run, oldest first
const ranHere = new Set();
const objIds = new WeakMap();
let objNext = 0;

function noteRan(id) {
  ranHere.delete(id);
  ranHere.add(id);
  if (ranHere.size > RAN_MAX) ranHere.delete(ranHere.values().next().value);
}

// objId: a number for an object, the same for as long as it lives.
function objId(o) {
  if (!o || typeof o !== "object") return 0;
  let id = objIds.get(o);
  if (!id) {
    id = ++objNext;
    objIds.set(o, id);
  }
  return id;
}

// childOf: a subagent of another conversation, by Cursor's own test, or a
// best-of-N sub-composer.
function childOf(id, d) {
  return d.isBestOfNSubcomposer === true || id.startsWith("task-") || !!(d.subagentInfo && d.subagentInfo.parentComposerId);
}

function messageCount(d) {
  return Array.isArray(d.fullConversationHeadersOnly) ? d.fullConversationHeadersOnly.length : -1;
}

// stopKey: what a stop is computed from; the same key, the same stop.
function stopKey(d) {
  const heads = d.fullConversationHeadersOnly;
  const lastId = Array.isArray(heads) && heads.length ? String((heads[heads.length - 1] || {}).bubbleId || "") : "";
  const last = lastId && d.conversationMap && typeof d.conversationMap === "object" ? d.conversationMap[lastId] : null;
  return [d.status, d.abortReason, messageCount(d), d.lastUpdatedAt, objId(d.submitErrorDetails), lastId, !!(last && last.errorDetails)].join("|");
}

function hasText(b) {
  return typeof b.text === "string" && b.text.trim() !== "";
}

// blankStep: an agent message with nothing in it (yet).
function blankStep(b) {
  return !b || (b.type !== BUBBLE_HUMAN && !hasText(b) && !b.toolFormerData && !b.thinking && !b.errorDetails);
}

function toolOver(t) {
  const beside = t.additionalData || {};
  return TOOL_OVER.has(String(t.status || "")) || TOOL_OVER.has(String(beside.status || ""));
}

// errorOf is what a stop tells of an error Cursor keeps: its kind, the
// transport's code, whether Cursor retries or resumes it, its buttons' ids.
function errorOf(e, onMessage) {
  const out = { retryable: e.isRetryable !== false, resume_on_retry: e.resumeOnRetry === true };
  const kind = e.error && e.error.error;
  if (Number.isInteger(kind) && kind >= 0 && kind <= 1000) out.kind = kind;
  const code = e.connectCode;
  if (typeof code === "string" && STATUS_WORD.test(code)) out.code = code;
  else if (Number.isInteger(code) && CONNECT_CODES[code]) out.code = CONNECT_CODES[code];
  const buttons = (Array.isArray(e.extraButtons) ? e.extraButtons : []).map((b) => b && b.id).filter((id) => typeof id === "string" && BUTTON_ID.test(id));
  if (buttons.length) out.buttons = [...new Set(buttons)].slice(0, 8);
  if (!onMessage && !Object.hasOwn(e, "resumeOnRetry")) out.put_back = true;
  const detail = errorDetail(e);
  if (detail) out.detail = detail;
  return out;
}

// offersResume: Cursor itself would resume past the error, or shows a
// button of its own on it.
function offersResume(e) {
  return e.resumeOnRetry === true || (Array.isArray(e.extraButtons) && e.extraButtons.some((b) => b && typeof b.id === "string" && BUTTON_ID.test(b.id)));
}

// composerDraft is the text Cursor put back into the composer. Empty, too
// long, or containing a NUL is dropped; the body is never logged.
function composerDraft(d) {
  const s = d && typeof d.text === "string" ? d.text : "";
  if (!s.trim() || s.length > 65536 || s.includes("\u0000")) return "";
  return s;
}

// errorDetail is the short reason Cursor shows: a hook's own sentence
// (details.detail), else the error's title. Never the message body or the
// stack, and never more than one line.
function errorDetail(e) {
  const nested = e.error && typeof e.error === "object" ? e.error.details : null;
  let s = "";
  if (nested && typeof nested.detail === "string") s = nested.detail;
  else if (nested && typeof nested.title === "string") s = nested.title;
  else if (typeof e.title === "string") s = e.title;
  s = s.replace(/[\r\n\t]+/g, " ").replace(/ {2,}/g, " ").trim();
  if (!s) return "";
  return [...s].slice(0, 160).join("");
}

// lastAtOf: when the conversation's last step came, Unix ms.
function lastAtOf(d, tail) {
  let at = Number.isFinite(d.lastUpdatedAt) ? d.lastUpdatedAt : 0;
  for (const b of tail) {
    const t = b && typeof b.createdAt === "string" ? Date.parse(b.createdAt) : NaN;
    if (Number.isFinite(t) && t > at) at = t;
  }
  return at;
}

// backgroundRuns: a task the conversation left running in the background,
// or a subagent of it, still runs; Cursor wakes it when that ends.
function backgroundRuns(data, d, tail) {
  for (const b of tail) {
    const t = b && b.toolFormerData;
    if (t && (t.additionalData || {}).backgrounded === true && !toolOver(t)) return true;
  }
  for (const child of Array.isArray(d.subagentComposerIds) ? d.subagentComposerIds.slice(0, 32) : []) {
    const c = typeof child === "string" ? data.getComposerDataIfLoaded(child) : null;
    if (c && c.status === "generating") return true;
  }
  return false;
}

// handStop is a stop the owner made, or one moved elsewhere. It is told,
// with the draft Cursor left in the composer when there is one, and it is
// not a stop to resume. Null when the conversation cannot be read, or it
// has no time.
function handStop(view, id, d) {
  const handle = view.data.getHandleIfLoaded(id);
  const bubbles = handle ? view.data.getLoadedConversation(handle) : null;
  if (!Array.isArray(bubbles)) return null;
  const tail = bubbles.slice(-STOP_TAIL);
  const count = messageCount(d);
  const stop = { conversation: id, status: STATUS_WORD.test(String(d.status || "")) ? d.status : "none", shape: "hand", steps: count >= 0 ? count : bubbles.length, last_at: lastAtOf(d, tail) };
  if (!stop.last_at) return null;
  if (typeof d.abortReason === "string" && STATUS_WORD.test(d.abortReason)) stop.abort_reason = d.abortReason;
  const restored = composerDraft(d);
  if (restored) stop.error = { put_back: true, restored };
  return stop;
}

// stopOf is conversation id's stop, null when it stands on none.
function stopOf(view, id, d) {
  if (LEFT_ALONE.has(d.abortReason)) return handStop(view, id, d);
  if (d.status === "aborted" && !d.abortReason && !ranHere.has(id)) return null;
  const handle = view.data.getHandleIfLoaded(id);
  const bubbles = handle ? view.data.getLoadedConversation(handle) : null;
  if (!Array.isArray(bubbles)) return null;
  const tail = bubbles.slice(-STOP_TAIL);
  let shape = "";
  let error = null;
  const details = d.submitErrorDetails;
  if (details && typeof details === "object") {
    shape = "error";
    error = errorOf(details, false);
  } else {
    let i = tail.length - 1;
    while (i >= 0 && blankStep(tail[i])) i -= 1;
    const last = i >= 0 ? tail[i] : null;
    if (!last) return null;
    if (last.type === BUBBLE_HUMAN) shape = i === tail.length - 1 ? "unanswered" : "midturn";
    else if (last.errorDetails && typeof last.errorDetails === "object") {
      if (d.status === "completed" && hasText(last) && !offersResume(last.errorDetails)) return null;
      shape = "error";
      error = errorOf(last.errorDetails, true);
    } else if (last.toolFormerData) {
      const t = last.toolFormerData;
      const cap = toolDecisions(handle);
      // a call that waits for an answer or an approval is no stop
      if (!toolOver(t) && cap && typeof t.toolCallId === "string" && cap.getPendingDecisionBubbleIdForToolCall(t.toolCallId) != null) return null;
      shape = "midturn";
    } else if (last.thinking) shape = "midturn";
    else return null;
  }
  const count = messageCount(d);
  const stop = { conversation: id, status: STATUS_WORD.test(String(d.status || "")) ? d.status : "none", shape, steps: count >= 0 ? count : bubbles.length, last_at: lastAtOf(d, tail) };
  if (typeof d.abortReason === "string" && STATUS_WORD.test(d.abortReason)) stop.abort_reason = d.abortReason;
  if (error && error.put_back) {
    const restored = composerDraft(d);
    if (restored) error.restored = restored;
  }
  if (error) stop.error = error;
  if (backgroundRuns(view.data, d, tail)) stop.background = true;
  return stop;
}

// stoppedConversations is the stopped list, newest first, and the
// in-memory status of every loaded conversation; null where Cursor's
// services cannot say (a classic window, or a Glass window still starting).
function stoppedConversations() {
  const view = glassView();
  const data = view && view.data;
  if (!data || typeof data.getLoadedComposers !== "function" || typeof data.getHandleIfLoaded !== "function" || typeof data.getLoadedConversation !== "function") return null;
  try {
    const ids = data.getLoadedComposers();
    if (!Array.isArray(ids) || ids.some((id) => typeof id !== "string")) return null;
    const now = Date.now();
    const stopped = [];
    const statuses = {};
    let counted = 0;
    const next = new Map();
    for (const id of [...new Set(ids)].sort()) {
      if (!id || id.length > 128 || GLASS_DRAFT.test(id)) continue;
      const d = data.getComposerDataIfLoaded(id);
      if (!d) continue;
      if (typeof d.status === "string" && STATUS_WORD.test(d.status) && counted < STATUSES_MAX) {
        statuses[id] = d.status;
        counted += 1;
      }
      if (d.status === "generating") noteRan(id);
      if (d.status === "generating" || childOf(id, d)) continue;
      const key = stopKey(d);
      const known = stopCache.get(id);
      let entry = known && known.key === key && now - known.at < STOP_REFRESH_MS ? known : null;
      if (!entry) {
        let stop = null;
        try {
          stop = stopOf(view, id, d);
        } catch {
          stop = null;
        }
        entry = { key, at: now, stop };
      }
      next.set(id, entry);
      if (entry.stop && now - entry.stop.last_at < STOP_AGE_MS) stopped.push(entry.stop);
    }
    stopCache = next;
    stopped.sort((a, b) => b.last_at - a.last_at || (a.conversation < b.conversation ? -1 : 1));
    return { stopped: stopped.slice(0, STOP_MAX), statuses };
  } catch {
    return null;
  }
}

// withStopped adds to an agent window's state what stopped in it and the
// statuses of what it has loaded, unless that cannot be read.
function withStopped(data) {
  if (!data.glass) return data;
  const found = stoppedConversations();
  if (found) {
    data.stopped = found.stopped;
    data.statuses = found.statuses;
  }
  return data;
}

// What the sidebar of an agent window shows for each agent, from Cursor's
// own headers (agentRepositoryService.agents): the turning mark (running,
// also while a background subagent works), the yellow dot (attention: a
// question, an approval or a plan waits), the red one (error) and the blue
// one (unread: done, and a turn ended that nobody has looked at since). An
// agent that shows none (done and read) is left out, so {} says every agent
// is read. Drafts, archived agents, subagents and side chats (they name a
// parent), agents that are not this computer's (cloud, Claude Code) and ids
// that are no conversation id are left out, and no text ever goes. null
// where Cursor's services cannot say. A header turning unread, or the list
// changing, reports again within SIDEBAR_SOON_MS instead of at the next tick.
const SIDEBAR_MAX = 128;
const SIDEBAR_ID = /^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$/;
const SIDEBAR_SOON_MS = 250;
let sidebarHooked = null;
let sidebarTimer = 0;

function observed(o) {
  return o && typeof o === "object" && "value" in o ? o.value : o;
}

function sidebarMark(h) {
  const status = observed(h.status);
  if (status === "in_progress") return "running";
  if (status === "needs_attention") return "attention";
  if (status === "error") return "error";
  return status === "done" && observed(h.hasUnreadMessages) === true ? "unread" : "";
}

function hookSidebar(repo) {
  if (sidebarHooked === repo) return;
  sidebarHooked = repo;
  const soon = () => {
    if (sidebarTimer) return;
    sidebarTimer = setTimeout(() => {
      sidebarTimer = 0;
      report(false);
    }, SIDEBAR_SOON_MS);
  };
  try {
    if (typeof repo.onDidAgentBecomeUnread === "function") repo.onDidAgentBecomeUnread(soon);
  } catch {}
  try {
    if (repo.agents && typeof repo.agents.onChange === "function") repo.agents.onChange(soon);
  } catch {}
}

function sidebarAgents() {
  try {
    const repo = glassService("agentRepositoryService");
    const list = repo && repo.agents ? repo.agents.value : undefined;
    if (!Array.isArray(list)) return null;
    hookSidebar(repo);
    const marks = new Map();
    for (const h of list) {
      if (!h || typeof h.id !== "string" || !SIDEBAR_ID.test(h.id) || GLASS_DRAFT.test(h.id) || h.source !== "local") continue;
      if (observed(h.isArchived) === true || (typeof h.subagentParentId === "string" && h.subagentParentId.trim())) continue;
      const mark = sidebarMark(h);
      if (mark) marks.set(h.id, mark);
    }
    const ids = [...marks.keys()].sort();
    const sidebar = {};
    for (const id of ids.slice(0, SIDEBAR_MAX)) sidebar[id] = marks.get(id);
    return { sidebar, incomplete: ids.length > SIDEBAR_MAX };
  } catch {
    return null;
  }
}

// withSidebar adds to an agent window's state what its sidebar shows,
// unless that cannot be read.
function withSidebar(data) {
  if (!data.glass) return data;
  const found = sidebarAgents();
  if (found) {
    data.sidebar = found.sidebar;
    if (found.incomplete) data.sidebar_incomplete = true;
  }
  return data;
}

// markRead does what selecting the agent in the sidebar does to its blue
// dot (agentRepositoryService.markAgentRead), for a conversation read
// elsewhere; one already read is left alone. unsupported where Cursor has no
// such call.
async function markRead(args) {
  if (!isGlass()) throw new Error("unsupported");
  const id = String((args && args.conversation) || "");
  if (!SIDEBAR_ID.test(id) || GLASS_DRAFT.test(id)) throw new Error("not-found");
  const repo = glassService("agentRepositoryService");
  if (!repo || typeof repo.markAgentRead !== "function") throw new Error("unsupported");
  const list = repo.agents ? repo.agents.value : undefined;
  const header = Array.isArray(list) ? list.find((h) => h && h.id === id) : typeof repo.getAgentHeader === "function" ? repo.getAgentHeader(id) : undefined;
  if (!header) throw new Error("not-found");
  if (observed(header.hasUnreadMessages) !== true) return { ok: true, read: false };
  try {
    await repo.markAgentRead(id);
  } catch {
    throw new Error("failed: Cursor refused");
  }
  return { ok: true, read: true };
}

// loginLink is Cursor's own "Copy sign in link"
// (authenticationService.loginLink): the window keeps a pending sign-in with
// its own device key and polls for it, switching to whoever approves the link
// without signing the current account out first. Only the link is answered.
// Refused in xAI identity mode, where Cursor signs in another way.
let ownLogin = null; // the pending sign-in the last login_link made

async function loginLink() {
  const inst = rootInstantiation();
  const spaceX = serviceIn(inst, "spaceXModeService");
  const kind = spaceX && spaceX.state ? spaceX.state.kind : "off";
  if (kind !== "off") throw new Error("refused: xai sign-in");
  const auth = serviceIn(inst, "authenticationService");
  if (!auth || typeof auth.loginLink !== "function") throw new Error("unsupported");
  let url;
  try {
    url = await auth.loginLink("login");
  } catch {
    throw new Error("failed: Cursor refused");
  }
  if (typeof url !== "string" || url.length > 4096 || !/^https:\/\/[^\s]+$/.test(url)) throw new Error("failed: no link");
  ownLogin = auth.pendingBrowserLogin || null;
  return { url };
}

// loginState: whether the sign-in the last login_link made is still waiting.
// Cursor drops it once approved, expired, refused or replaced by another.
function loginState() {
  const auth = serviceIn(rootInstantiation(), "authenticationService");
  if (!auth || typeof auth.loginLink !== "function") throw new Error("unsupported");
  return { pending: ownLogin !== null && auth.pendingBrowserLogin === ownLogin };
}

// RESUME_HOLD_MS bounds how long the agent reference a resume took is kept
// while the resumed turn runs.
const RESUME_HOLD_MS = 30 * 60 * 1000;

// backgroundWake is the background task's failed wake-up a conversation
// stands on: its message and Cursor's button on it, or null.
function backgroundWake(view, id) {
  const handle = view.data.getHandleIfLoaded(id);
  const bubbles = handle ? view.data.getLoadedConversation(handle) : null;
  if (!Array.isArray(bubbles)) return null;
  for (let i = bubbles.length - 1; i >= 0; i -= 1) {
    const b = bubbles[i];
    if (blankStep(b)) continue;
    const buttons = b && b.errorDetails && Array.isArray(b.errorDetails.extraButtons) ? b.errorDetails.extraButtons : [];
    const button = buttons.find((x) => x && x.id === BACKGROUND_RETRY);
    return button ? { bubble: b, button } : null;
  }
  return null;
}

// resumeConversation resumes a conversation that stands on a stop Cursor
// itself resumes, the way its own button does and without changing the
// agent in front: an error Cursor keeps with resumeOnRetry gets the agent's
// resume() (composerChatService.resumeChat on its handle, a turn that goes
// on without a new message), a background task's failed wake-up its
// button's own call. It answers once the conversation runs or the stop has
// cleared; busy while it runs or waits on a question, not-stopped on any
// other stop (a failed message back in the input box among them).
async function resumeConversation(args) {
  const view = glassViewOrRefuse();
  const id = String((args && args.conversation) || "");
  if (!id || id.length > 128 || GLASS_DRAFT.test(id)) throw new Error("not-found");
  const d = view.data.getComposerDataIfLoaded(id);
  if (!d) throw new Error("not-found");
  if (glassBusy(view, id)) throw new Error("busy");
  const details = d.submitErrorDetails;
  const now = () => view.data.getComposerDataIfLoaded(id) || {};
  if (details && typeof details === "object" && details.resumeOnRetry === true) {
    const ref = await glassAgent(id);
    let taken = null;
    try {
      if (typeof ref.resume !== "function") throw new Error("unsupported");
      if (glassBusy(view, id)) throw new Error("busy");
      await ref.resume();
      taken = await waitFor(() => now().status === "generating" || now().submitErrorDetails !== details, SUBMIT_TAKEN_MS);
    } catch (e) {
      release(ref);
      throw e && /^(busy|unsupported)$/.test(e.message) ? e : new Error("failed: Cursor refused the resume");
    }
    if (!taken) {
      release(ref);
      throw new Error("failed: unconfirmed");
    }
    waitFor(() => now().status !== "generating", RESUME_HOLD_MS).finally(() => release(ref));
    return { ok: true, how: "resume" };
  }
  const wake = backgroundWake(view, id);
  if (wake) {
    const agent = glassService("composerAgentService");
    let call = typeof wake.button.callback === "function" ? () => wake.button.callback() : null;
    if (!call && agent && typeof agent._retryBackgroundCompletions === "function" && wake.bubble.bubbleId) call = () => agent._retryBackgroundCompletions(id, wake.bubble.bubbleId);
    if (!call) throw new Error("unsupported");
    try {
      Promise.resolve(call()).catch(() => {});
    } catch {
      throw new Error("failed: Cursor refused the resume");
    }
    const taken = await waitFor(() => now().status === "generating" || !backgroundWake(view, id), SUBMIT_TAKEN_MS);
    if (!taken) throw new Error("failed: unconfirmed");
    return { ok: true, how: BACKGROUND_RETRY };
  }
  throw new Error("not-stopped");
}

function inspectServices() {
  const inst = glassInstantiation();
  const names = inst ? [...new Set(serviceIds(inst).map(String))].filter((s) => CODE_KEY.test(s)).sort().slice(0, SERVICE_NAMES) : [];
  return { glass: isGlass(), services: names };
}

// inspect never passes on what went wrong inside the window: an error's
// message may carry its data.
function inspect(args) {
  try {
    return inspectWindow(args);
  } catch (e) {
    throw new Error(e && e.message === "bad selector" ? "bad selector" : "inspect failed");
  }
}

function inspectWindow(args) {
  if (args && args.services) return inspectServices();
  const selector = String((args && args.selector) || "");
  if (selector) return probe(selector, Number((args && args.fiber) || 0));
  const counts = {};
  for (const [name, sel] of Object.entries(INSPECTED)) {
    const all = [...document.querySelectorAll(sel)];
    counts[name] = { all: all.length, visible: all.filter(isVisible).length };
  }
  const composer = activeComposer();
  const ctx = pickerFor(composer);
  const loose = [...document.querySelectorAll(PROMPT)].filter((p) => isVisible(p) && !p.closest(COMPOSER));
  return {
    counts,
    front: composer ? { has_id: !!composer.getAttribute("data-composer-id"), status: clip(composer.getAttribute("data-composer-status")), path: classPath(composer, 4) } : null,
    loose_prompts: loose.slice(0, 4).map((p) => classPath(p, 6)),
    picker: ctx ? { models: ctx.models.length, current: clip(selectedModel(ctx)), auto: ctx.models.some((m) => m && m.name === AUTO_MODEL) } : null,
    generating: { front: snapshot().generating, anywhere: document.querySelectorAll(GENERATING_ANYWHERE).length },
    focused: document.hasFocus(),
  };
}

// ---------------------------------------------------------------------------
// Subagent models. Each turn offers its subagents one model per model
// switched on in Cursor's settings, with that model's saved parameters
// (run options selectedSubagentModels, built by AgentCompatService, which
// is no service). With the switch on, the list also carries every other
// variant of those models that needs no Max Mode (every variant when the
// turn itself is Max), up to SUBAGENT_MAX entries, no two alike. The run
// options reach agentClientService.run (direct turns) and the agent host's
// execution strategy (executeTurn, and seedTurnPrewarm where there is one):
// those are wrapped once, and pass everything through while off. Whatever
// cannot be read leaves the list as Cursor made it.
const SUBAGENT_MARK = Symbol.for("tether.subagent-models");
const SUBAGENT_MAX = 64;
const SUBAGENT_TYPE = "agent.v1.RequestedModel";
const SUBAGENT_PARAM_LEN = 64;
const RUN_OPTIONS_ARG = 10; // agentClientService.run(ctx, state, action, details, listener, resources, blobs, actions, checkpoints, mcp, runOptions)
let subagentHook = null; // {state, targets} once the wraps are in
const subagentLists = new WeakSet(); // lists this script made

// subagentTargets: the methods to wrap, each {obj, name, wrap}, or null
// when the window does not have them the way this version does.
function subagentTargets() {
  if (!isGlass()) return null;
  const client = glassService("agentClientService");
  const host = glassService("agentHostService");
  if (!client || typeof client.run !== "function" || !host || typeof host !== "object") return null;
  const delegate = ownValue(host, "_delegate");
  if (!delegate || delegate === THROWS || typeof delegate !== "object") return null;
  const targets = [{ obj: client, name: "run", wrap: wrapClientRun }];
  if (!("_executionStrategy" in delegate)) {
    // the legacy host: its AgentCompatService runs turns through the client
    return typeof delegate._getHighLevelDelegate === "function" ? targets : null;
  }
  const strategy = delegate._executionStrategy;
  if (!strategy || typeof strategy !== "object" || typeof strategy.executeTurn !== "function") return null;
  targets.push({ obj: strategy, name: "executeTurn", wrap: wrapExecuteTurn });
  if (typeof strategy.seedTurnPrewarm === "function") targets.push({ obj: strategy, name: "seedTurnPrewarm", wrap: wrapSeedTurnPrewarm });
  return targets;
}

function wrapClientRun(orig, state) {
  return function (...args) {
    if (state.all) expandRunOptions(args[RUN_OPTIONS_ARG]);
    return orig.apply(this, args);
  };
}

function wrapExecuteTurn(orig, state) {
  return function (turn, ...rest) {
    if (state.all && turn && typeof turn === "object") expandRunOptions(turn.runOptions);
    return orig.call(this, turn, ...rest);
  };
}

function wrapSeedTurnPrewarm(orig, state) {
  return function (conversation, params, ...rest) {
    if (typeof params !== "function") return orig.call(this, conversation, params, ...rest);
    const expanded = async (...a) => {
      const out = await params(...a);
      if (state.all && out && typeof out === "object") expandRunOptions(out.runOptions);
      return out;
    };
    return orig.call(this, conversation, expanded, ...rest);
  };
}

// subagentInstall wraps the targets once (a wrap already in place is kept)
// and answers the switch's state, or null where the window lacks them.
function subagentInstall() {
  let targets;
  try {
    targets = subagentTargets();
  } catch {
    targets = null;
  }
  if (!targets) return null;
  try {
    const owner = targets[0].obj;
    let state = owner[SUBAGENT_MARK];
    if (!state || typeof state !== "object" || typeof state.all !== "boolean") {
      state = { all: false };
      Object.defineProperty(owner, SUBAGENT_MARK, { value: state, configurable: true });
    }
    for (const t of targets) {
      const cur = t.obj[t.name];
      if (typeof cur !== "function") return null;
      if (cur[SUBAGENT_MARK] === state) continue;
      const fn = t.wrap(cur, state);
      Object.defineProperty(fn, SUBAGENT_MARK, { value: state });
      t.obj[t.name] = fn;
      if (t.obj[t.name] !== fn) return null;
    }
    subagentHook = { state, targets };
    return state;
  } catch {
    return null;
  }
}

// subagentAll: the switch as this window applies it, or undefined while
// the wraps are not (or no longer) in place.
function subagentAll() {
  const hook = subagentHook;
  if (!hook) return undefined;
  try {
    return hook.targets.every((t) => t.obj[t.name] && t.obj[t.name][SUBAGENT_MARK] === hook.state) ? hook.state.all : undefined;
  } catch {
    return undefined;
  }
}

// subagentModels is the op: all on installs the wraps when they are not in
// yet; all off never installs them.
function subagentModels(args) {
  if (!args || typeof args.all !== "boolean") throw new Error("bad args");
  if (args.all) {
    const state = subagentInstall();
    if (state) {
      state.all = true;
      return { all: true, supported: true };
    }
  }
  if (subagentHook) subagentHook.state.all = false;
  if (args.all) return { all: false, supported: false };
  if (subagentAll() !== undefined) return { all: false, supported: true };
  let supported = false;
  try {
    supported = !!subagentTargets();
  } catch {
    supported = false;
  }
  return { all: false, supported };
}

function expandRunOptions(opts) {
  try {
    if (!opts || typeof opts !== "object") return;
    const next = expandSubagentModels(opts.selectedSubagentModels);
    if (next) opts.selectedSubagentModels = next;
  } catch {
    // left as Cursor made it
  }
}

// subagentParams: a parameter list as plain {id, value} strings, or null.
function subagentParams(list) {
  if (!Array.isArray(list)) return null;
  const out = [];
  const ids = new Set();
  for (const p of list) {
    if (!p || typeof p.id !== "string" || typeof p.value !== "string") return null;
    if (!p.id || p.id.length > SUBAGENT_PARAM_LEN || p.value.length > SUBAGENT_PARAM_LEN || ids.has(p.id)) return null;
    ids.add(p.id);
    out.push({ id: p.id, value: p.value });
  }
  return out;
}

// adminBlocked: the team disabled this value of the parameter.
function adminBlocked(model, p) {
  const defs = Array.isArray(model.parameterDefinitions) ? model.parameterDefinitions : [];
  const def = defs.find((d) => d && d.id === p.id);
  const values = def && def.parameterType && def.parameterType.enumParameter && def.parameterType.enumParameter.values;
  return Array.isArray(values) && values.some((x) => x && x.value === p.value && x.blockedByAdminAllowlist === true);
}

function subagentKey(modelId, params) {
  return modelId + "\u0000" + params.map((p) => p.id + "=" + p.value).sort().join("\u0000");
}

// expandSubagentModels: Cursor's list with the other variants of its
// models after it, or null to leave it alone. Cursor's own entries stay
// first and unchanged; the models are only those it listed (the ones
// switched on in its settings).
function expandSubagentModels(list) {
  if (!Array.isArray(list) || list.length === 0 || list.length >= SUBAGENT_MAX || subagentLists.has(list)) return null;
  const Entry = list[0] && list[0].constructor;
  if (typeof Entry !== "function" || Entry.typeName !== SUBAGENT_TYPE) return null;
  const max = list[0].maxMode;
  if (typeof max !== "boolean") return null;
  const seen = new Set();
  for (const e of list) {
    if (!(e instanceof Entry) || e.maxMode !== max || typeof e.modelId !== "string" || !e.modelId) return null;
    const params = subagentParams(e.parameters);
    if (!params) return null;
    seen.add(subagentKey(e.modelId, params));
  }
  const models = glassModels();
  if (!models) return null;
  const out = list.slice();
  const done = new Set();
  for (const e of list) {
    if (done.has(e.modelId)) continue;
    done.add(e.modelId);
    const model = models.find((m) => m.name === e.modelId);
    const variants = model && Array.isArray(model.variants) ? model.variants : [];
    for (const v of variants) {
      if (out.length >= SUBAGENT_MAX) break;
      if (!v || typeof v !== "object" || v.confirmationDialogue) continue;
      if (!max && (model.supportsNonMaxMode === false || v.isMaxMode === true)) continue;
      const params = subagentParams(v.parameterValues);
      if (!params || params.some((p) => adminBlocked(model, p))) continue;
      const key = subagentKey(e.modelId, params);
      if (seen.has(key)) continue;
      seen.add(key);
      out.push(new Entry({ modelId: e.modelId, maxMode: max, parameters: params }));
    }
  }
  if (out.length === list.length) return null;
  subagentLists.add(out);
  return out;
}

// generatingAnywhere: the composer in front, or any other in the window.
function generatingAnywhere() {
  if (isGlass()) {
    const glass = glassView();
    return !glass || glassGenerating(glass);
  }
  return snapshot().generating || !!document.querySelector(GENERATING_ANYWHERE);
}

// reloader: Glass windows only come back whole through Cursor's own reload
// (the host service); a bare reload of the page leaves them blank.
function reloader() {
  const host = glassService("hostService");
  if (host && typeof host.reload === "function") return () => host.reload();
  if (isGlass()) return null;
  const ipc = globalThis.vscode && globalThis.vscode.ipcRenderer;
  return ipc && typeof ipc.send === "function" ? () => ipc.send(RELOAD_CHANNEL) : null;
}

function reloadWindow() {
  if (inflight > 0 || glassCreating() || generatingAnywhere()) throw new Error("busy");
  const reload = reloader();
  if (!reload) throw new Error("no reload channel");
  reloading = true;
  setTimeout(() => {
    if (inflight > 0 || glassCreating() || generatingAnywhere()) {
      reloading = false;
      return;
    }
    Promise.resolve()
      .then(reload)
      .catch(() => {});
    setTimeout(() => (reloading = false), RELOAD_GIVE_UP_MS);
  }, RELOAD_DELAY_MS);
  return { reloading: true };
}

// folderArg is the file URI of a local path an op names as its folder, or
// "" (a share, file:////host, or a separator first, escaped or not, is no
// folder).
function folderArg(args) {
  const folder = String((args && args.folder) || "");
  return /^file:\/\/\/(?![/\\]|%2f|%5c)/i.test(folder) && folder.length <= 4096 ? folder : "";
}

// ops that change, or type into, the agent in front
const FRONT_OPS = new Set(["send", "continue", "open_conversation", "new_chat", "new_agent", "set_model"]);

async function perform(op, args) {
  if (reloading) throw new Error("busy");
  if (args && args.require_focus && !document.hasFocus()) throw new Error("not-focused");
  if (op === "reload") return reloadWindow();
  if (FRONT_OPS.has(op) && glassCreating()) throw new Error("creating");
  inflight += 1;
  try {
    return await performOp(op, args);
  } finally {
    inflight -= 1;
  }
}

async function performOp(op, args) {
  switch (op) {
    case "status": {
      const data = withSidebar(withStopped(withRunning(snapshot())));
      attachAsks(data);
      return data;
    }
    case "mark_read":
      return markRead(args || {});
    case "login_link":
      return loginLink();
    case "login_state":
      return loginState();
    case "send":
      // send types into the composer; effort and Fast are only the Glass submit path
      if (String((args && args.effort) || "")) throw new Error("refused: no effort choice");
      if (askedFast(args && args.fast) !== undefined) throw new Error("refused: no fast choice");
      return sendText(String((args && args.text) || ""), String((args && args.conversation) || ""));
    case "submit":
      return glassSubmit(String((args && args.text) || ""), String((args && args.conversation) || ""), String((args && args.model_id) || ""), String((args && args.effort) || ""), askedFast(args && args.fast), !!(args && args.now === true), pictureArgs(args), args?.enqueue === true);
    case "follow":
      return glassFollow(String((args && args.conversation) || ""));
    case "answer_question":
      return answerQuestion(args || {});
    case "resume":
      return resumeConversation(args || {});
    case "continue":
      return sendText(CONTINUE_TEXT);
    case "click":
      return clickCard(String(args.card_id || ""), String(args.label || ""));
    case "open_conversation":
      return openConversation(String((args && args.id) || ""));
    case "new_chat":
      return newChat(String((args && args.text) || ""), folderArg(args), String((args && args.model_id) || ""), String((args && args.effort) || ""), askedFast(args && args.fast), pictureArgs(args));
    case "new_agent":
      return glassNewAgent(folderArg(args));
    case "models":
      return listModels(String((args && args.conversation) || ""));
    case "set_model":
      return setModel(String((args && args.model_id) || ""), String((args && args.conversation) || ""), String((args && args.effort) || ""), askedFast(args && args.fast));
    case "inspect":
      return inspect(args);
    case "queue_remove":
      return glassQueueRemove(String((args && args.conversation) || ""), String((args && args.item_id) || ""));
    case "subagent_models":
      return subagentModels(args);
  }
  throw new Error("unsupported");
}

// ---------------------------------------------------------------------------
// connection to the node. Both sides prove they hold the bridge key:
//   node   -> {challenge}                  64 lowercase hex digits
//   script -> {hmac, nonce, bridge, hello:{version}}  hmac = HMAC(key, challenge), fresh nonce, bridge = BRIDGE_PROTOCOL
//   node   -> {ok, proof, labels}          proof = HMAC(key, "tether-node|" + nonce + "|" + challenge)
//   script -> {hello:{workspace, window_id, version, main_pid, main_start}}
// Until the proof checks out the script sends nothing but its answer (no
// window id or folder), runs no op, reports nothing and takes no labels. A malformed challenge, a missing
// or wrong proof, or no proof within 5 s closes the socket; the next attempt
// follows the usual backoff. The script only ever MACs a bare 64-hex
// challenge and every proof input starts with "tether-node|", so neither side
// can be made to compute the other's answer. Then: state reports + ops.

const BRIDGE_PROTOCOL = "__TETHER_BRIDGE_PROTOCOL__"; // a number once rendered; the node refuses scripts of another one
const HEX64 = /^[0-9a-f]{64}$/;
const NODE_PROOF = "tether-node|";
const HANDSHAKE_MS = 5000;

function hexBytes(hex) {
  const out = new Uint8Array(hex.length / 2);
  for (let i = 0; i < out.length; i += 1) out[i] = parseInt(hex.substr(i * 2, 2), 16);
  return out;
}

function hexOf(bytes) {
  return Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("");
}

function bridgeKey(usage) {
  return crypto.subtle.importKey("raw", hexBytes(TETHER_KEY), { name: "HMAC", hash: "SHA-256" }, false, [usage]);
}

async function answer(challenge) {
  const sig = await crypto.subtle.sign("HMAC", await bridgeKey("sign"), new TextEncoder().encode(challenge));
  return hexOf(new Uint8Array(sig));
}

// nodeProven checks the node's proof; WebCrypto's verify compares in
// constant time.
async function nodeProven(proof, nonce, challenge) {
  if (typeof proof !== "string" || !HEX64.test(proof)) return false;
  const data = new TextEncoder().encode(NODE_PROOF + nonce + "|" + challenge);
  return crypto.subtle.verify("HMAC", await bridgeKey("verify"), hexBytes(proof), data);
}

async function hello() {
  const out = { workspace: "", window_id: 0, version: BRIDGE_VERSION };
  if (TOKEN_DELIVER) out.token_deliver = true;
  try {
    const cfg = await globalThis.vscode.context.configuration();
    out.window_id = cfg.windowId || 0;
    // the main process this window belongs to, and when it started: a
    // restarted Cursor numbers its windows again (and may get the same
    // process id), and these tell them apart
    if (Number.isSafeInteger(cfg.mainPid) && cfg.mainPid > 0) out.main_pid = cfg.mainPid;
    const origin = Array.isArray(cfg.perfMarks) ? cfg.perfMarks.find((m) => m && m.name === "code/timeOrigin") : null;
    if (origin && Number.isFinite(origin.startTime) && origin.startTime > 0) out.main_start = Math.round(origin.startTime);
    const w = cfg.workspace;
    if (w && w.uri && w.uri.path) out.workspace = w.uri.path;
    else if (w && w.configPath && w.configPath.path) out.workspace = w.configPath.path;
  } catch (e) {
    // an empty window or an unexpected sandbox: no workspace
  }
  return out;
}

let socket = null;
let backoff = 1000;
let lastState = "";
let lastAsks = "";
let lastStateAt = 0;
let reportSoon = 0;

function scheduleReport() {
  if (reportSoon) return;
  reportSoon = setTimeout(() => {
    reportSoon = 0;
    report(true);
  }, 0);
}

function report(force) {
  if (!socket || socket.readyState !== WebSocket.OPEN || !socket.authed) return;
  let data;
  let aside = null;
  try {
    data = withSidebar(withStopped(withRunning(snapshot())));
    aside = attachAsks(data);
  } catch (e) {
    return;
  }
  const text = JSON.stringify(data);
  const asksText = aside ? JSON.stringify(aside) : "";
  const now = Date.now();
  if (!force && text === lastState && asksText === lastAsks && now - lastStateAt < 1500) return;
  lastState = text;
  lastAsks = asksText;
  lastStateAt = now;
  // asks first, so a state that only says asks_aside does not clear them
  if (aside) socket.send(JSON.stringify({ op: "asks", data: aside }));
  socket.send(JSON.stringify({ op: "state", data }));
}

async function serve(ws, msg) {
  let reply;
  try {
    reply = { id: msg.id, ok: true, result: await perform(msg.op, msg.args || {}) };
  } catch (e) {
    reply = { id: msg.id, ok: false, error: String((e && e.message) || e) };
  }
  if (ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify(reply));
  // after the reply, so a follow-up op is not delayed by withSidebar
  scheduleReport();
}

function connect() {
  let ws;
  try {
    ws = new WebSocket(TETHER_URL);
  } catch (e) {
    setTimeout(connect, backoff);
    backoff = Math.min(backoff * 2, 15000);
    return;
  }
  socket = ws;
  // stage: challenge -> proof -> authed; closed once refused or gone
  const hs = { stage: "challenge", challenge: "", nonce: "" };
  let inbox = Promise.resolve();
  const refuse = () => {
    hs.stage = "closed";
    ws.close();
  };
  const timer = setTimeout(() => {
    if (!ws.authed) refuse();
  }, HANDSHAKE_MS);
  const handshake = async (msg) => {
    if (hs.stage === "challenge" && msg && typeof msg.challenge === "string" && HEX64.test(msg.challenge)) {
      hs.stage = "proof";
      hs.challenge = msg.challenge;
      hs.nonce = hexOf(crypto.getRandomValues(new Uint8Array(32)));
      // only the version (the node picks its card table by it); the window
      // and its folder are named once the node has proven the key
      const reply = JSON.stringify({ hmac: await answer(hs.challenge), nonce: hs.nonce, bridge: BRIDGE_PROTOCOL, hello: { version: BRIDGE_VERSION } });
      if (hs.stage === "proof" && ws.readyState === WebSocket.OPEN) ws.send(reply);
      return;
    }
    if (hs.stage === "proof" && msg && msg.ok === true && (await nodeProven(msg.proof, hs.nonce, hs.challenge))) {
      if (hs.stage !== "proof") return; // timed out or closed meanwhile
      hs.stage = "authed";
      const named = JSON.stringify({ hello: await hello() });
      if (hs.stage !== "authed" || ws.readyState !== WebSocket.OPEN) return;
      ws.send(named);
      clearTimeout(timer);
      ws.authed = true;
      backoff = 1000;
      setCardLabels(msg.labels);
      report(true);
      return;
    }
    refuse();
  };
  ws.onmessage = (event) => {
    // frames are taken in order, so handshake steps never overlap; once
    // authenticated, ops run side by side
    inbox = inbox
      .then(() => {
        if (hs.stage === "closed") return undefined;
        let msg = null;
        try {
          msg = JSON.parse(event.data);
        } catch (e) {
          msg = null;
        }
        if (!ws.authed) return handshake(msg);
        if (msg && msg.id && msg.op) serve(ws, msg);
        return undefined;
      })
      .catch(refuse);
  };
  ws.onclose = () => {
    hs.stage = "closed";
    clearTimeout(timer);
    if (reportSoon) {
      clearTimeout(reportSoon);
      reportSoon = 0;
    }
    if (socket === ws) socket = null;
    setTimeout(connect, backoff);
    backoff = Math.min(backoff * 2, 15000);
  };
  ws.onerror = () => {};
}

setInterval(() => report(false), 500);
connect();

// token deliver dials /molten-login as workbench only while the capability
// is on. The writer stays in this module. Off, connectMolten returns
// before any socket and the key constants above are empty.
const MOLTEN_CLIENT = "tether-molten-login/client";
const MOLTEN_NODE = "tether-molten-login/node";
let deliverStore = null;
let deliverEmail = null;
let deliverStorage = null;
let moltenSocket = null;
let moltenDelay = 500;

function moltenKey(usage) {
  return crypto.subtle.importKey("raw", hexBytes(MOLTEN_LOGIN_KEY), { name: "HMAC", hash: "SHA-256" }, false, [usage]);
}

async function moltenMac(prefix, challenge, nonce) {
  let s = prefix + "\n" + String(MOLTEN_LOGIN_PROTOCOL) + "\nworkbench\n" + challenge + "\n";
  if (nonce !== null) s += nonce + "\n";
  const sig = await crypto.subtle.sign("HMAC", await moltenKey("sign"), new TextEncoder().encode(s));
  return hexOf(new Uint8Array(sig));
}

function rememberWriter() {
  try {
    const auth = serviceIn(rootInstantiation(), "authenticationService");
    if (!auth || typeof auth.storeAccessRefreshToken !== "function") return;
    deliverStore = auth.storeAccessRefreshToken.bind(auth);
    deliverEmail = typeof auth.storeEmailAndSignUpType === "function" ? auth.storeEmailAndSignUpType.bind(auth) : null;
    deliverStorage = auth.storageService || null;
  } catch (e) {
    // the window has no sign-in service yet
  }
}

function refusedToken(access, refresh) {
  if (typeof access !== "string" || typeof refresh !== "string" || access.length === 0 || refresh.length === 0) return true;
  if (REFUSE_DEVICE !== "" && refresh.startsWith(REFUSE_DEVICE)) return true;
  if (REFUSE_ENCRYPTED !== "" && (access.startsWith(REFUSE_ENCRYPTED) || refresh.startsWith(REFUSE_ENCRYPTED))) return true;
  return false;
}

async function answerDeliver(msg) {
  const p = msg && msg.payload;
  const access = p && p.access;
  const refresh = p && p.refresh;
  if (refusedToken(access, refresh)) {
    return { ok: false, error: "refused: token" };
  }
  if (typeof deliverStore !== "function") rememberWriter();
  if (typeof deliverStore !== "function") return { ok: false, error: "refused: no-store" };
  // deliverStore writes both tokens before it returns, and a throw from it
  // can still mean those rows are already in memory. Answer ok either way so
  // the node treats the write as accepted and can deliver the previous login
  // back. Email and the device-key delete after that write are best-effort:
  // a miss is settled by the node's row check, not by claiming nothing was written.
  let partial = false;
  try {
    await deliverStore(access, refresh);
  } catch (e) {
    partial = true;
  }
  try {
    if (p && typeof p.email === "string") {
      if (typeof deliverEmail !== "function") {
        partial = true;
      } else {
        const sign = typeof p.signUpType === "string" && p.signUpType.length > 0 ? p.signUpType : "unknown";
        await deliverEmail(p.email, sign);
      }
    }
  } catch (e) {
    partial = true;
  }
  try {
    if (deliverStorage && typeof deliverStorage.remove === "function") {
      await deliverStorage.remove("cursorAuth/dpopKey", -1);
    }
  } catch (e) {
    partial = true;
  }
  const body = { ok: true };
  if (partial) body.partial = true;
  return body;
}

function moltenText(data) {
  if (typeof data === "string") return data;
  if (data && typeof data.text === "function") return data.text();
  return String(data);
}

function connectMolten() {
  if (!TOKEN_DELIVER || typeof MOLTEN_LOGIN_URL !== "string" || MOLTEN_LOGIN_URL === "" || MOLTEN_LOGIN_KEY === "") return;
  const WS = globalThis.WebSocket;
  if (typeof WS !== "function") return;
  let ws;
  try {
    ws = new WS(MOLTEN_LOGIN_URL);
  } catch (e) {
    return;
  }
  moltenSocket = ws;
  let stage = "challenge";
  let challenge = "";
  let nonce = "";
  ws.addEventListener("message", async (ev) => {
    if (moltenSocket !== ws) return;
    let text;
    try {
      text = await moltenText(ev.data);
    } catch (e) {
      try { ws.close(); } catch (err) {}
      return;
    }
    if (typeof text !== "string" || text.length > 65536) {
      try { ws.close(); } catch (e) {}
      return;
    }
    let msg;
    try {
      msg = JSON.parse(text);
    } catch (e) {
      try { ws.close(); } catch (err) {}
      return;
    }
    if (stage === "challenge") {
      if (!msg.challenge || msg.op) {
        try { ws.close(); } catch (e) {}
        return;
      }
      challenge = String(msg.challenge);
      nonce = hexOf(crypto.getRandomValues(new Uint8Array(32)));
      ws.send(JSON.stringify({
        hmac: await moltenMac(MOLTEN_CLIENT, challenge, null),
        nonce,
        protocol: MOLTEN_LOGIN_PROTOCOL,
        role: "workbench",
      }));
      stage = "proof";
      return;
    }
    if (stage === "proof") {
      if (!msg.ok || !msg.proof || msg.op) {
        try { ws.close(); } catch (e) {}
        return;
      }
      let proved = false;
      try {
        const body = MOLTEN_NODE + "\n" + String(MOLTEN_LOGIN_PROTOCOL) + "\nworkbench\n" + challenge + "\n" + nonce + "\n";
        proved = await crypto.subtle.verify("HMAC", await moltenKey("verify"), hexBytes(String(msg.proof)), new TextEncoder().encode(body));
      } catch (e) {
        proved = false;
      }
      if (!proved) {
        try { ws.close(); } catch (e) {}
        return;
      }
      ws.send(JSON.stringify({ ok: true }));
      stage = "ready";
      moltenDelay = 500;
      rememberWriter();
      return;
    }
    if (!msg || msg.op !== "session.deliver") {
      try { ws.close(); } catch (e) {}
      return;
    }
    const body = await answerDeliver(msg);
    body.id = msg.id;
    body.op = "session.deliver";
    try { ws.send(JSON.stringify(body)); } catch (e) {}
  });
  ws.addEventListener("close", () => {
    if (moltenSocket !== ws) return;
    moltenSocket = null;
    const wait = moltenDelay;
    moltenDelay = Math.min(moltenDelay * 2, 30000);
    setTimeout(connectMolten, wait);
  });
  ws.addEventListener("error", () => {});
}

connectMolten();
