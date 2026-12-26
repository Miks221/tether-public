// Runs the rendered tether bridge outside Cursor for bridge_script_test.go,
// with a minimal stand-in for the renderer globals the script touches.
//
//   node bridge_harness.mjs <rendered script .mjs> <dom>
//
// <dom> is the screen the script finds. With a TipTap prompt input:
//   empty: no composer on screen.
//   composer: composer c1 is in front and generating.
//   new-agent-late: a window that has just opened; its agent panel (the New
//     Agent button and the restored composer c-old) renders 300 ms after the
//     script first looks for the button, and a click on the button brings up
//     composer c-new 100 ms later.
//   no-new-agent: no New Agent button ever, and performance.now runs 20 times
//     fast, so the script's 10 s wait for the button takes half a second.
// With a composer bar whose input is a Lexical editor (a window on a folder,
// the agent panel beside the editor):
//   aislash: composer bar b1 is in front, idle, a draft in its input.
//   aislash-new-agent: composer bar b-old is in front and holds the focus; a
//     click on the New Agent button brings up composer bar b-new 100 ms later,
//     empty (no message yet), and hides b-old.
//   aislash-cold: like aislash-new-agent in a window that has just opened:
//     b-new's first input ignores Enter and 300 ms later is swapped for a
//     fresh, empty input that takes it, the old one detached.
//   aislash-cold-late: the same swap 2.5 s after b-new shows, after the
//     script's first Enter.
//   aislash-no-editor: b1's input has no Lexical editor behind it.
//   aislash-stuck: b1 ignores Enter, its input shows a new editor state at
//     once, and performance.now runs 20 times fast.
//   aislash-late-cleared: b1 is empty and idle and takes Enter, but shows it
//     (generating, no longer empty) only 5.5 s later; its input empties at
//     the Enter.
//   aislash-late-kept: the same, the text staying in the input until then.
// A Glass (agent) window, see showGlass:
//   glass: agent a1 in front, a2 open in the background; both idle.
//   glass-busy: the same with a2 generating.
//   glass-draft: the new agent page in front, "my own draft" in its input.
//   glass-empty-draft: the new agent page in front, its input empty.
//   glass-card: glass with a "Run" card outside any composer.
//   glass-unlisted: glass whose loaded agents list holds no ids.
//   glass-no-services: a Glass window whose services are out of reach.
//   glass-ask: glass with a question waiting in a2.
//   glass-slow-agent: glass whose agents never take a message sent without
//     the screen, performance.now running 20 times fast.
//   glass-running: a1 in front, idle; running in the background: a2 (a
//     shell call in progress, its description, output and a file's content
//     in the call), a3 (wrote text after its last call), a5 (an edit whose
//     path is 400 characters, its parameters a oneof), a6 (only a task left
//     running in the background and a call Cursor marked failed beside it),
//     a7 (a search whose only arguments are raw JSON), a8 (a shell call as
//     Cursor stores it, its description only in the parameters' JSON), and
//     the draft draft-7; a4 idle. The loaded list comes in another order
//     every call.
//   glass-running-many: a1 in front, 40 more agents running.
//   glass-running-unreadable: glass whose loaded agents list throws.
//   glass-queued-many: five idle agents, eight or nine of Cursor's own
//     queued messages each (past the window's 32).
//   glass-no-queue-api: glass whose agents have no getQueueItems /
//     removeFromQueue (an older Cursor); the report leaves queued out.
//   probe-huge: three nodes (selector ".huge") under deep, wide React props.
// The Glass fakes print {"harness":"open","composer":id},
// {"harness":"command","command":...,"folder":...},
// {"harness":"submit","composer":id,"text":...} and {"harness":"host-reload"}.
// The Lexical fakes print a JSON line for every editor state set and every
// message submitted: {"harness":"set","composer":id,"state":...} and
// {"harness":"submit","composer":id,"text":...}; a message to Cursor's main
// process prints {"harness":"ipc","channel":...}. Node.js 22+ provides
// WebSocket, crypto.subtle and TextEncoder.
import { writeSync } from "node:fs";
import { pathToFileURL } from "node:url";

const [script, dom = "empty"] = process.argv.slice(2);

const COMPOSER = "[data-composer-id]";
const PROMPT = ".ui-prompt-input";
const EDITOR = ".ui-prompt-input-editor__input, .ProseMirror";
const NEW_CHAT = 'a.action-label[aria-label^="New Agent"], a.action-label[aria-label^="New Chat"]';
const SEND = 'button[aria-label="Send message"]:not([disabled])';
const LEXICAL_INPUT = '.aislash-editor-input[contenteditable="true"]';
const GLASS_AGENT = "[data-glass-agent-id]";

function box(size) {
  return { top: 0, left: 0, width: size, height: size, right: size, bottom: size };
}

// element answers querySelectorAll / closest from fixed tables instead of
// matching selectors.
function element(attrs = {}, size = 0, classes = []) {
  const names = new Set(classes);
  return {
    attrs: { ...attrs },
    classList: { contains: (c) => names.has(c), remove: (c) => names.delete(c) },
    rect: box(size),
    kids: {},
    parents: {},
    style: {},
    dataset: {},
    isConnected: true,
    textContent: "",
    getAttribute(name) {
      return Object.hasOwn(this.attrs, name) ? this.attrs[name] : null;
    },
    setAttribute(name, value) {
      this.attrs[name] = String(value);
    },
    hasAttribute(name) {
      return Object.hasOwn(this.attrs, name);
    },
    getBoundingClientRect() {
      return this.rect;
    },
    querySelectorAll(selector) {
      return this.kids[selector] || [];
    },
    closest(selector) {
      return this.parents[selector] || null;
    },
    contains(other) {
      return other === this || Object.values(this.kids).some((list) => list.includes(other));
    },
    appendChild(child) {
      return child;
    },
    addEventListener() {},
    remove() {},
  };
}

// hide gives el and what it holds no size, like a tab that is not shown.
function hide(el) {
  el.rect = box(0);
  for (const list of Object.values(el.kids)) list.forEach(hide);
}

const onScreen = {};

// showComposer puts composer id in front, the only one on screen. Its editor
// carries the React fiber of a composer context with a TipTap-like editor,
// and its prompt an enabled send button, so the script can type and submit.
function showComposer(id, status) {
  const attrs = { "data-composer-id": id };
  if (status) attrs["data-composer-status"] = status;
  const composer = element(attrs, 400);
  const prompt = element({}, 300);
  const editor = element({}, 200);
  const send = element({ "aria-label": "Send message" }, 20);
  const tiptap = {
    isDestroyed: false,
    chain() {
      const chain = { focus: () => chain, setContent: () => chain, run: () => true };
      return chain;
    },
  };
  editor["__reactFiber$harness"] = { memoizedProps: { value: { editor: tiptap, getSubmitData: () => ({}) } }, return: null };
  send.click = () => {};
  composer.kids[PROMPT] = [prompt];
  prompt.kids[EDITOR] = [editor];
  prompt.kids[SEND] = [send];
  prompt.parents[COMPOSER] = composer;
  editor.parents[PROMPT] = prompt;
  editor.parents[COMPOSER] = composer;
  send.parents[PROMPT] = prompt;
  onScreen[COMPOSER] = [composer];
  onScreen[PROMPT] = [prompt];
}

function tell(kind, fields) {
  writeSync(1, JSON.stringify({ harness: kind, ...fields }) + "\n");
}

// stateText is the text a serialized editor state holds, its line breaks
// rendered as the DOM shows them (br: "") or as the message carries them.
function stateText(state, br) {
  return state.root.children.map((p) => p.children.map((n) => (n.type === "linebreak" ? br : n.text)).join("")).join(br);
}

// showComposerBar puts composer bar id in front and hides the bars already
// on screen; an empty bar holds no message yet. It returns the bar's input
// (see addLexicalInput for the rest of the options).
function showComposerBar(id, status, { empty = false, ...input } = {}) {
  for (const other of onScreen[COMPOSER] || []) hide(other);
  const bar = element({ "data-composer-id": id, "data-composer-status": status }, 400, ["composer-bar", "editor", ...(empty ? ["empty"] : [])]);
  onScreen[COMPOSER] = [...(onScreen[COMPOSER] || []), bar];
  return addLexicalInput(bar, input);
}

// reinit swaps a composer bar's input for a fresh, empty one that takes
// Enter, the old one detached, the way a window that has just opened
// re-initialises the composer it shows first.
function reinit(old) {
  old.isConnected = false;
  old.rect = box(0);
  if (document.activeElement === old) document.activeElement = null;
  addLexicalInput(old.parents[COMPOSER]);
}

// addLexicalInput gives a composer bar its input, a Lexical editor holding
// draft: an editor state set through __lexicalEditor shows in textContent
// textDelay ms later, and Enter while the input is attached, has focus and
// holds text submits it (unless submits is false): takeDelay ms later the
// input is empty and the bar generating and no longer empty. With
// clearAtOnce the input empties at the Enter already.
function addLexicalInput(bar, { draft = "", editor = true, submits = true, textDelay = 100, takeDelay = 150, clearAtOnce = false } = {}) {
  const id = bar.getAttribute("data-composer-id");
  const input = element({ contenteditable: "true" }, 200, ["aislash-editor-input"]);
  input.textContent = draft;
  input.parents[COMPOSER] = bar;
  bar.kids[LEXICAL_INPUT] = [input];
  input.focus = () => {
    document.activeElement = input;
  };
  const draftState = { root: { type: "root", children: draft ? [{ type: "paragraph", children: [{ type: "text", text: draft }] }] : [] } };
  let current = { toJSON: () => draftState };
  if (editor) {
    input.__lexicalEditor = {
      parseEditorState(json) {
        const state = typeof json === "string" ? JSON.parse(json) : json;
        for (const p of state.root.children) {
          for (const n of p.children) {
            if (n.type === "text" && /[\r\n]/.test(n.text)) throw new Error("a Lexical text node holds no line break");
          }
        }
        return { toJSON: () => state };
      },
      setEditorState(state) {
        current = state;
        tell("set", { composer: id, state: state.toJSON() });
        const shown = stateText(state.toJSON(), "");
        if (textDelay) setTimeout(() => (input.textContent = shown), textDelay);
        else input.textContent = shown;
      },
      getEditorState: () => current,
      update() {},
      focus: () => input.focus(),
      dispatchCommand: () => false,
    };
  }
  input.dispatchEvent = (event) => {
    if (!submits || !input.isConnected || event.type !== "keydown" || event.key !== "Enter" || document.activeElement !== input || !input.textContent) {
      return true;
    }
    const text = stateText(current.toJSON(), "\n");
    if (clearAtOnce) input.textContent = "";
    setTimeout(() => {
      input.textContent = "";
      bar.attrs["data-composer-status"] = "generating";
      bar.classList.remove("empty");
      tell("submit", { composer: id, text });
    }, takeDelay);
    return false;
  };
  return input;
}

// addPicker gives a prompt input a model button whose React fiber leads to
// a model picker context. A pick shows 50 ms later as a new context value,
// the way React re-renders the provider, or with remount as a new composer
// c1 that replaces the old one; "stuck" never takes. With label the button
// carries no class and is found through its label. Every pick prints
// {"harness":"pick","model":name}.
const MODEL_TRIGGER = ".ui-model-picker__trigger, .ui-model-picker__trigger-text, .vscode-model-picker__trigger-text";

// revoked is a Proxy that throws on every touch.
function revoked() {
  const { proxy, revoke } = Proxy.revocable({}, {});
  revoke();
  return proxy;
}

// showHuge puts three nodes on screen, each under 60 levels of React props
// with many keys: far more than a probe may send back.
function showHuge() {
  const wide = (n, f) => Object.fromEntries(Array.from({ length: n }, (_, i) => ["key" + i, f(i)]));
  const nodes = [];
  for (let n = 0; n < 3; n += 1) {
    const el = element({}, 20);
    let fiber = null;
    for (let d = 0; d < 60; d += 1) fiber = { memoizedProps: { ...wide(40, () => true), value: wide(40, () => wide(40, () => 1)) }, return: fiber };
    el["__reactFiber$harness"] = fiber;
    nodes.push(el);
  }
  onScreen[".huge"] = nodes;
}

function addPicker(composer, prompt, { initial = "gpt-5", remount = false, label = false, both = false, wrap = false } = {}) {
  const trigger = element({}, 20);
  trigger.parents[COMPOSER] = composer;
  trigger.parents[".ui-model-picker__trigger"] = trigger;
  if (label || both) {
    const text = element({}, 12);
    text.parents[COMPOSER] = composer;
    text.parents.button = trigger;
    text.parents[".ui-model-picker__trigger"] = trigger;
    prompt.kids[MODEL_TRIGGER] = both ? [trigger, text] : [text];
  } else {
    prompt.kids[MODEL_TRIGGER] = [trigger];
  }
  const models = [
    { name: "gpt-5", clientDisplayName: "GPT-5" },
    { name: "opus-max", clientDisplayName: "Opus Max", supportsNonMaxMode: false },
    { name: "asks-first", confirmationDialogue: { title: "sure?" } },
    { name: "stuck" },
  ];
  const provider = { memoizedProps: {}, return: null };
  const show = (modelId) => {
    if (wrap && !composer) {
      composer = element({ "data-composer-id": "c-new", "data-composer-status": "completed" }, 400);
      composer.kids[PROMPT] = [prompt];
      prompt.parents[COMPOSER] = composer;
      for (const el of prompt.kids[MODEL_TRIGGER]) el.parents[COMPOSER] = composer;
      onScreen[COMPOSER] = [composer];
    }
    if (!remount) return render(modelId);
    hide(composer);
    composer.isConnected = false;
    showComposer(composer.getAttribute("data-composer-id"), "completed");
    addPicker(onScreen[COMPOSER][0], onScreen[PROMPT][0], { initial: modelId, remount });
  };
  const render = (modelId) => {
    provider.memoizedProps = {
      value: {
        models,
        byPath: { "/Users/me/secret plan.md": 1, 中文标题: 2, x: 3 },
        history: revoked(),
        state: { selections: [{ modelId, count: 1, parameters: [] }], maxMode: false, multiModelMode: false },
        selectModel(name) {
          tell("pick", { model: name });
          if (name !== "stuck") setTimeout(() => show(name), 50);
        },
        setAutoMode(on) {
          tell("pick", { model: "auto" });
          if (on) setTimeout(() => show("default"), 50);
        },
      },
    };
  };
  render(initial);
  trigger["__reactFiber$harness"] = {
    memoizedProps: {
      className: "ui-model-picker__trigger",
      composerId: "0746307f-2c9d-4e37-911d-0debe9a1e730",
      isRunning: false,
      label: "secret",
      title: "Fix the login bug",
      get mode() {
        throw new Error("a getter ran");
      },
      agents: new (class extends class { send() {} } { open() {} })(),
      hint: "hunter2",
      variant: "primary",
      gone: revoked(),
      byPath: { "/Users/me/secret plan.md": 1, 中文标题: 2, x: 3 },
    },
    return: provider,
  };
  onScreen[MODEL_TRIGGER] = [...(onScreen[MODEL_TRIGGER] || []), trigger];
}

// showGlass makes the window a Glass (agent) one: no composer elements, the
// Glass root carrying the workspace whose service container the script
// reads, one loose TipTap prompt in a panel showing an agent. An agent
// opens 100 ms after the openAgentById command (a bare setActiveAgentId
// throws) and the panel shows it 150 ms later; New Agent shows the
// empty-state draft 100 ms after it runs; the send button submits from the
// agent in front, a draft becoming agent a-new 300 ms later (with stray,
// that agent is opened 100 ms after the send, as by a person, and a-new
// comes to the front at 600 ms).
//
// Without the screen: agentRepositoryService.loadAgent hands out a
// reference whose submitMessage prints {"harness":"agent-submit",
// "composer":id,"text":...,"model":...} and runs the agent 100 ms later (the
// turn ends 300 ms after that; with slowAgent it never tells it sent);
// modelConfigService offers MODELS and a model set for a composer prints
// {"harness":"model","composer":id,"model":...,"parameters":[...]}.
// A write of the parameter preferences (the bridge makes none) prints
// {"harness":"prefs","model":id,"parameters":[...]}. A resolve prints
// {"harness":"resolve","model":id,"parameters":[...]}. ask puts a pending
// ask_question call in a2 (tool call "tc1", questions q1, one of o1/o2, and
// q2, any of m1/m2/m3); answering it prints {"harness":"answer",
// "composer":"a2","state":{selections, texts}}, skipping it
// {"harness":"skip","composer":"a2"}.
// synthetic parameter models. grok-synth names the effort parameter
// reasoning_effort and offers low|medium|high|xhigh on non-Max variants
// (default non-Max: 256k, high, fast). claude-synth names it effort;
// xhigh and max exist only on Max variants. composer-synth has only a
// boolean, so it has no effort. Values are synthetic, not a live account.
function enumParam(id, name, pairs) {
  return { id, name, parameterType: { enumParameter: { values: pairs.map(([value, displayName]) => ({ value, displayName })) } } };
}
function variant(pairs, flags = {}) {
  return {
    parameterValues: pairs.map(([id, value]) => ({ id, value })),
    isMaxMode: !!flags.max,
    isDefaultNonMaxConfig: !!flags.def,
    isDefaultMaxConfig: !!flags.defMax,
  };
}
const MODELS = [
  { name: "default", clientDisplayName: "Auto" },
  { name: "gpt-5", clientDisplayName: "GPT-5" },
  { name: "opus-max", supportsNonMaxMode: false },
  { name: "needs-ok", confirmationDialogue: { title: "terms" } },
  {
    name: "grok-synth",
    clientDisplayName: "Grok Synth",
    parameterDefinitions: [
      enumParam("context", "Context", [["256k", "256k"], ["500k", "500k"]]),
      enumParam("reasoning_effort", "Effort", [["low", "Low"], ["medium", "Medium"], ["high", "High"], ["xhigh", "Extra High"]]),
      { id: "fast", name: "Fast", parameterType: { booleanParameter: {} } },
    ],
    variants: [
      variant([["context", "256k"], ["reasoning_effort", "low"], ["fast", false]]),
      variant([["context", "256k"], ["reasoning_effort", "medium"], ["fast", false]]),
      variant([["context", "256k"], ["reasoning_effort", "high"], ["fast", true]], { def: true }),
      variant([["context", "256k"], ["reasoning_effort", "xhigh"], ["fast", false]]),
      variant([["context", "500k"], ["reasoning_effort", "high"], ["fast", true]], { max: true, defMax: true }),
    ],
  },
  {
    name: "claude-synth",
    clientDisplayName: "Claude Synth",
    parameterDefinitions: [
      enumParam("context", "Context", [["300k", "300k"], ["1m", "1m"]]),
      enumParam("effort", "Effort", [["low", "Low"], ["medium", "Medium"], ["high", "High"], ["xhigh", "Extra High"], ["max", "Max"]]),
      { id: "fast", name: "Fast", parameterType: { booleanParameter: {} } },
    ],
    variants: [
      variant([["context", "300k"], ["effort", "low"], ["fast", false]]),
      variant([["context", "300k"], ["effort", "medium"], ["fast", false]], { def: true }),
      variant([["context", "300k"], ["effort", "high"], ["fast", false]]),
      variant([["context", "300k"], ["effort", "xhigh"], ["fast", false]], { max: true }),
      variant([["context", "300k"], ["effort", "max"], ["fast", false]], { max: true }),
      variant([["context", "1m"], ["effort", "medium"], ["fast", true]], { max: true, defMax: true }),
    ],
  },
  {
    name: "composer-synth",
    clientDisplayName: "Composer Synth",
    parameterDefinitions: [{ id: "fast", name: "Fast", parameterType: { booleanParameter: {} } }],
    variants: [variant([["fast", false]], { def: true }), variant([["fast", true]])],
  },
  // Cursor stores Fast as the strings "true"/"false", or as speed "fast"/"default".
  {
    name: "grok-text",
    clientDisplayName: "Grok Text",
    parameterDefinitions: [
      enumParam("reasoning_effort", "Effort", [["low", "Low"], ["high", "High"]]),
      { id: "fast", name: "Fast", parameterType: { booleanParameter: {} } },
    ],
    variants: [
      variant([["reasoning_effort", "low"], ["fast", "false"]]),
      variant([["reasoning_effort", "high"], ["fast", "false"]]),
      variant([["reasoning_effort", "high"], ["fast", "true"]], { def: true }),
    ],
  },
  {
    name: "grok-speed",
    clientDisplayName: "Grok Speed",
    parameterDefinitions: [
      enumParam("reasoning_effort", "Effort", [["low", "Low"], ["high", "High"]]),
      enumParam("speed", "Speed", [["default", "Default"], ["fast", "Fast"]]),
    ],
    variants: [
      variant([["reasoning_effort", "low"], ["speed", "default"]]),
      variant([["reasoning_effort", "high"], ["speed", "default"]], { def: true }),
      variant([["reasoning_effort", "high"], ["speed", "fast"]]),
    ],
  },
];
const EFFORT_RANK = { low: 0, medium: 1, high: 2, xhigh: 3, max: 4 };
function resolveParams(modelId, params, maxMode) {
  const m = MODELS.find((x) => x.name === modelId);
  if (!m || !Array.isArray(m.parameterDefinitions) || m.parameterDefinitions.length === 0) return [];
  const want = new Map((Array.isArray(params) ? params : []).filter((p) => p && p.id != null).map((p) => [p.id, p.value]));
  const effortDef = m.parameterDefinitions.find((d) => d && (d.id === "effort" || d.id === "reasoning_effort"));
  const effortId = effortDef && effortDef.id;
  const wanted = effortId ? want.get(effortId) : undefined;
  const variants = (m.variants || []).filter((v) => v && !!v.isMaxMode === !!maxMode && Array.isArray(v.parameterValues));
  let best = null;
  let bestScore = -1;
  let bestDist = 99;
  for (const v of variants) {
    let score = 0;
    let dist = 99;
    for (const p of v.parameterValues) {
      if (want.has(p.id) && want.get(p.id) === p.value) score += 1;
      if (p.id === effortId) {
        const a = EFFORT_RANK[String(wanted)];
        const b = EFFORT_RANK[String(p.value)];
        dist = a == null || b == null ? 50 : Math.abs(a - b);
      }
    }
    if (score > bestScore || (score === bestScore && dist < bestDist)) {
      best = v;
      bestScore = score;
      bestDist = dist;
    }
  }
  return best ? best.parameterValues.map((p) => ({ id: p.id, value: p.value })) : [];
}
// Subagent models (glass-subagents-<kind>; kind host, legacy, no-host,
// plain or many): agentClientService.run and, for host, the agent host's
// execution strategy (executeTurn, seedTurnPrewarm), as Cursor reaches them
// from AgentCompatService. Every 150 ms a turn goes each way with the list
// Cursor builds (the models of SUB_ON, their saved parameters; plain: plain
// objects, not messages) and prints {"harness":"turn","path":client|host|
// seed,"max":bool,"models":["id|max|k=v,..."],"typed":bool,"same":bool}
// (same: the list Cursor made, untouched). Setting a wrapped method prints
// {"harness":"wrap","name":...}. Values are synthetic.
class ParamValue {
  constructor(d = {}) {
    this.id = d.id ?? "";
    this.value = d.value ?? "";
  }
}
ParamValue.typeName = "agent.v1.RequestedModel.ModelParameterValue";
class RequestedModel {
  constructor(d = {}) {
    this.modelId = d.modelId ?? "";
    this.maxMode = !!d.maxMode;
    this.parameters = (d.parameters || []).map((p) => (p instanceof ParamValue ? p : new ParamValue(p)));
  }
}
RequestedModel.typeName = "agent.v1.RequestedModel";
function subVariant(pairs, flags = {}) {
  return { ...variant(pairs, flags), ...(flags.confirm ? { confirmationDialogue: { title: "terms" } } : {}) };
}
function subModels(kind) {
  if (kind === "many") {
    return Array.from({ length: 12 }, (_, i) => ({
      name: "sub-many-" + i,
      parameterDefinitions: [enumParam("effort", "Effort", [["e0", "E0"]])],
      variants: Array.from({ length: 8 }, (_, j) => subVariant([["effort", "e" + j]], { def: j === 0 })),
    }));
  }
  return [
    {
      name: "sub-fast",
      parameterDefinitions: [
        enumParam("effort", "Effort", [["min", "Min"], ["low", "Low"], ["high", "High"], ["xhigh", "Extra High"]]),
        enumParam("fast", "Fast", [["false", "Off"], ["true", "On"]]),
      ],
      variants: [
        subVariant([["effort", "min"], ["fast", "false"]]),
        subVariant([["effort", "low"], ["fast", "false"]]),
        subVariant([["effort", "high"], ["fast", "false"]], { def: true }),
        subVariant([["effort", "high"], ["fast", "true"]]),
        subVariant([["fast", "true"], ["effort", "high"]]),
        subVariant([["effort", "low"], ["fast", "true"]], { confirm: true }),
        subVariant([["effort", "xhigh"], ["fast", "false"]], { max: true, defMax: true }),
      ],
    },
    { name: "sub-plain" },
    { name: "sub-maxonly", supportsNonMaxMode: false, parameterDefinitions: [enumParam("context", "Context", [["1m", "1m"]])], variants: [subVariant([["context", "1m"]], { max: true, defMax: true })] },
    { name: "sub-off", parameterDefinitions: [enumParam("effort", "Effort", [["low", "Low"]])], variants: [subVariant([["effort", "low"]], { def: true }), subVariant([["effort", "high"]])] },
  ];
}
// the team disabled effort "min" of sub-fast
function blockMin(models) {
  const fast = models.find((m) => m.name === "sub-fast");
  if (fast) fast.parameterDefinitions[0].parameterType.enumParameter.values[0].blockedByAdminAllowlist = true;
  return models;
}
const SUB_ON = { many: Array.from({ length: 12 }, (_, i) => "sub-many-" + i) };
const SUB_SAVED = { "sub-fast": [false, [["effort", "high"], ["fast", "false"]]], "sub-fast-max": [true, [["effort", "xhigh"], ["fast", "false"]]], "sub-maxonly-max": [true, [["context", "1m"]]] };
function cursorSubagentList(kind, max) {
  const on = SUB_ON[kind] || ["sub-fast", "sub-plain", "sub-maxonly"];
  return on.map((name) => {
    const saved = SUB_SAVED[name + (max ? "-max" : "")];
    const params = saved ? saved[1].map(([id, value]) => ({ id, value })) : name.startsWith("sub-many-") ? [{ id: "effort", value: "e0" }] : [];
    const e = { modelId: name, maxMode: max, parameters: params };
    return kind === "plain" ? e : new RequestedModel(e);
  });
}
function counted(obj, name, fn) {
  let cur = fn;
  Object.defineProperty(obj, name, {
    configurable: true,
    enumerable: true,
    get: () => cur,
    set: (v) => {
      cur = v;
      tell("wrap", { name });
    },
  });
}
function tellTurn(path, max, list, original) {
  const models = (list || []).map((e) => `${e.modelId}|${e.maxMode}|${(e.parameters || []).map((p) => p.id + "=" + p.value).join(",")}`);
  const typed = (list || []).every((e) => e instanceof RequestedModel && e.parameters.every((p) => p instanceof ParamValue));
  tell("turn", { path, max, models, typed, same: list === original });
}
function addSubagentServices(add, kind) {
  const client = {};
  counted(client, "run", (ctx, state, action, details, listener, resources, blobs, actions, checkpoints, mcp, runOptions) => {
    tellTurn("client", runOptions.max, runOptions.selectedSubagentModels, runOptions.original);
  });
  add("agentClientService", client);
  const host = {};
  if (kind === "legacy") host._delegate = { _getHighLevelDelegate() {} };
  else if (kind !== "no-host") {
    const strategy = {};
    counted(strategy, "executeTurn", (turn) => tellTurn("host", turn.runOptions.max, turn.runOptions.selectedSubagentModels, turn.runOptions.original));
    counted(strategy, "seedTurnPrewarm", async (conversation, params) => {
      const r = await params();
      tellTurn("seed", r.runOptions.max, r.runOptions.selectedSubagentModels, r.runOptions.original);
    });
    host._delegate = { _executionStrategy: strategy, _getHighLevelDelegate() {} };
  }
  add("agentHostService", host);
  const options = (max) => {
    const list = cursorSubagentList(kind, max);
    return { max, selectedSubagentModels: list, original: list };
  };
  setInterval(() => {
    client.run(null, null, null, null, null, null, null, null, null, [], options(false));
    client.run(null, null, null, null, null, null, null, null, null, [], options(true));
    const strategy = host._delegate && host._delegate._executionStrategy;
    if (strategy) {
      strategy.executeTurn({ conversationId: "a1", runOptions: options(false) });
      strategy.seedTurnPrewarm("a1", async () => ({ runOptions: options(false) }));
    }
  }, 150);
}

const ASK = {
  title: "Pick a plan",
  questions: [
    { id: "q1", prompt: "Which way?", allowMultiple: false, options: [{ id: "o1", label: "Left" }, { id: "o2", label: "Right" }] },
    { id: "q2", prompt: "Which parts?", allowMultiple: true, options: [{ id: "m1", label: "A" }, { id: "m2", label: "B" }, { id: "m3", label: "C" }] },
  ],
};

function showGlass({ active = "a1", composers = { a1: "completed", a2: "completed" }, agents = ["a1", "a2"], draft = "", card = false, listed = true, stray = "", neverCreated = false, newThrows = false, ask = false, slowAgent = false, unresolvedDraft = false, blankActive = false, emptyState = false, namedDraft = "", conversations = {}, loadedThrows = false, shuffled = false, data = {}, headers = false, countWalks = false, pending = null, follow = "", queued = [], queueApi = true, sidebar = null, subagents = "", deliver = false, emailThrows = false, removeThrows = false } = {}) {
  document.body.attrs["data-cursor-glass-mode"] = "true";
  const state = { active, shown: active, composers: { ...composers }, text: draft, models: {}, configs: {}, data };
  const queueItems = queued.slice();
  let queueSeq = 0;
  const show = (id) => (state.active = state.shown = id);
  if (card) addLooseCard("Run", "Run the command ls -la in proj?");
  const services = new Map();
  const add = (name, service) => {
    const id = function () {};
    id.toString = () => name;
    services.set(id, service);
  };
  add("glassActiveAgentService", {
    getActiveAgentId: () => state.active,
    setActiveAgentId() {
      throw new Error("the panel does not follow a bare setActiveAgentId");
    },
  });
  const modelOf = (id) => state.configs[id] || { modelName: state.models[id] || "default", maxMode: false, selectedModels: [{ modelId: state.models[id] || "default", parameters: [] }] };
  // the pending question: its bubble, as the conversation and the tool-call
  // capability give it
  const askBubble = { status: "pending" };
  const askTool = () => ({ name: "ask_question", toolCallId: "tc1", params: ASK, additionalData: { ...askBubble } });
  const decisions = (id) => ({
    acceptToolCall(tc) {
      if (id !== "a2" || tc !== "tc1" || askBubble.status !== "pending") return;
      tell("answer", { composer: id, state: { selections: askBubble.currentSelections, texts: askBubble.freeformTexts } });
      setTimeout(() => (askBubble.status = "submitted"), 100);
      // the agent resumes after the form is gone and before generating shows
      setTimeout(() => (state.composers[id] = "generating"), 250);
      setTimeout(() => (state.composers[id] = "completed"), 550);
    },
    rejectToolCall(tc, opts) {
      if (id !== "a2" || tc !== "tc1" || askBubble.status !== "pending" || !opts || opts.skipReason !== "user") return;
      tell("skip", { composer: id });
      askBubble.status = "skipped";
    },
    getPendingDecisionBubbleIdForToolCall: (tc) => (pending && pending[id] === tc ? "b-pending" : ask && id === "a2" && tc === "tc1" && askBubble.status === "pending" ? "b-ask" : undefined),
    getBubbleData: (b) => (ask && id === "a2" && b === "b-ask" ? askTool() : undefined),
    setBubbleData(b, patch) {
      if (b === "b-ask" && patch.additionalData) Object.assign(askBubble, patch.additionalData);
    },
  });
  const handles = {};
  const draftId = (id) => id === "" || /^(?:empty-state-draft$|tile-draft-|draft-)/.test(id);
  const handleOf = (id) => {
    // a fresh Glass draft is not a composer id; getComposerHandleById("") misses
    if (unresolvedDraft && draftId(id)) return undefined;
    if (namedDraft && id === namedDraft) return undefined;
    if (!state.composers[id] && id !== state.active) return undefined;
    return (handles[id] ||= {
      composerId: id,
      data: {
        get modelConfig() {
          return modelOf(id);
        },
        // what the conversation's input box holds: a mention and a picture of the user's own
        context: { kept: "yes", selectedImages: [{ uuid: "typed-before", path: "/typed/before.png", dimension: { width: 1, height: 1 }, loadedAt: 1 }] },
        // Keep the getter live: spreading an object with a getter snapshots
        // its initial value before the first submit or remove.
        get queueItems() {
          return queueApi ? queueItems.filter((it) => it.composer === id)
            .map((it) => ({ id: it.id, query: it.query || it.text || "", modelOverride: it.modelOverride })) : undefined;
        },
        // with pending set, only the conversations it names have a tool-call capability (none is scanned for questions)
        capabilities: pending && !pending[id] ? [] : [{ type: "other" }, decisions(id)],
      },
    });
  };
  // the message list as Cursor's composer data keeps it: headers in order, the messages by id
  const withHeaders = (id, d) => {
    const conv = conversations[id];
    if (!headers || !conv) return d;
    const ids = conv.map((b, i) => b.bubbleId || id + "-" + i);
    return { ...d, fullConversationHeadersOnly: ids.map((bubbleId) => ({ bubbleId })), conversationMap: Object.fromEntries(ids.map((b, i) => [b, conv[i]])) };
  };
  let turn = 0;
  add("composerDataService", {
    getComposerDataIfLoaded: (id) => (state.composers[id] ? withHeaders(id, { status: state.composers[id], modelConfig: modelOf(id), ...(state.data[id] || {}) }) : undefined),
    getLoadedComposers: () => {
      if (loadedThrows) throw new Error("synthetic: the loaded list is out of reach");
      const ids = Object.keys(state.composers);
      if (shuffled) ids.push(...ids.splice(0, (turn += 1) % ids.length));
      return listed ? ids : ids.map((id) => ({ id }));
    },
    // as in Cursor, a draft is not loaded until something asks for it by id
    getHandleIfLoaded: (id) => (state.composers[id] ? handleOf(id) : undefined),
    getComposerHandleById: async (id) => handleOf(id),
    getLoadedConversation: (handle) => {
      if (countWalks) tell("walk", { composer: handle.composerId });
      return conversations[handle.composerId] || [{ text: "hello" }, ...(ask && handle.composerId === "a2" ? [{ toolFormerData: askTool() }] : [])];
    },
  });
  const emptyHandle = {
    composerId: "empty-state-draft",
    data: {
      get modelConfig() {
        return modelOf("empty-state-draft");
      },
      capabilities: [],
      context: {},
    },
  };
  // Cursor's composer adds a picture to a draft through this service; it
  // prints {"harness":"attach","composer":id,"text":path,"parameters":{width,height}}
  add("composerContextService", {
    addContext({ composerHandle, contextType, value }) {
      const ctx = (composerHandle.data.context ||= {});
      ctx[contextType] = [...(ctx[contextType] || []), value];
      tell("attach", { composer: composerHandle.composerId, text: value.path, parameters: { width: value.dimension.width, height: value.dimension.height, uuid: typeof value.uuid === "string" && value.uuid.length > 0, loaded: typeof value.loadedAt === "number" } });
    },
  });
  const agentOf = (id) => ({
    composerDataHandle: handleOf(id),
    submitMessage(text, opts = {}) {
      const model = opts.modelConfig ? opts.modelConfig.modelName : "";
      if (opts.modelConfig) state.configs[id] = opts.modelConfig;
      if (model) state.models[id] = model;
      const ev = { composer: id, text, model };
      const parameters = opts.modelConfig && opts.modelConfig.selectedModels && opts.modelConfig.selectedModels[0] && opts.modelConfig.selectedModels[0].parameters;
      if (parameters) ev.parameters = parameters;
      if (opts.context) {
        ev.pictures = (opts.context.selectedImages || []).map((p) => ({
          path: p.path,
          width: p.dimension && p.dimension.width,
          height: p.dimension && p.dimension.height,
          uuid: typeof p.uuid === "string" && p.uuid.length > 0 && p.uuid !== "typed-before",
          loaded: typeof p.loadedAt === "number" && p.loadedAt > 1,
          kept: opts.context.kept === "yes",
        }));
      }
      tell("agent-submit", ev);
      if (follow && state.composers[id] === "generating") {
        queueItems.push({ id: "q" + ++queueSeq, composer: id, text });
        if (typeof opts.onDidSendRequest === "function") opts.onDidSendRequest();
        return Promise.resolve();
      }
      return new Promise((resolve) => {
        if (slowAgent) return;
        setTimeout(() => {
          state.composers[id] = "generating";
          if (opts.onDidSendRequest) opts.onDidSendRequest();
        }, 100);
        setTimeout(() => {
          state.composers[id] = "completed";
          resolve();
        }, 400);
      });
    },
    // Cursor's resume: composerChatService.resumeChat on the agent's handle;
    // the turn runs 100 ms later, the error it stood on cleared
    async resume() {
      tell("resume", { composer: id });
      setTimeout(() => {
        state.composers[id] = "generating";
        if (state.data[id]) delete state.data[id].submitErrorDetails;
      }, 100);
      setTimeout(() => (state.composers[id] = "completed"), 400);
    },
    ...(queueApi
      ? {
          getQueueItems: () => queueItems.filter((it) => it.composer === id),
          async removeFromQueue(itemId) {
            const i = queueItems.findIndex((it) => it.id === itemId && it.composer === id);
            if (i < 0) return;
            queueItems.splice(i, 1);
            tell("queue-remove", { composer: id, id: itemId });
          },
        }
      : {}),
    isQueueSteeringAvailable: () => follow === "steer",
    async promoteQueueItemToSteer(itemId) {
      if (follow !== "steer") return false;
      const i = queueItems.findIndex((it) => it.id === itemId && it.composer === id);
      if (i < 0) return false;
      const [it] = queueItems.splice(i, 1);
      tell("promote", { composer: id, text: it.text });
      return true;
    },
    async submitQueueItemNow(itemId) {
      const i = queueItems.findIndex((it) => it.id === itemId && it.composer === id);
      if (i < 0) throw new Error("missing");
      const [it] = queueItems.splice(i, 1);
      tell("queue-now", { composer: id, text: it.text });
    },
    dispose: () => tell("dispose", { composer: id }),
  });
  const repo = {
    getAgentHeader: (id) => (agents.includes(id) ? { id } : undefined),
    getAgent(id) {
      if (namedDraft && id === namedDraft) {
        return {
          header: { id, source: "draft" },
          composerDataHandle: {
            composerId: id,
            data: {
              get modelConfig() {
                return modelOf(id);
              },
              capabilities: [],
            },
          },
          dispose() {
            tell("dispose", { composer: id });
          },
        };
      }
      if (!agents.includes(id)) return undefined;
      return agentOf(id);
    },
    async loadAgent(id) {
      if (!agents.includes(id)) return undefined;
      return agentOf(id);
    },
  };
  if (follow) {
    add("configurationService", {
      getValue: (key) => (key === "cursor.composer.queueMessageDefaultBehavior" ? follow : undefined),
    });
  }
  // a background task's wake-up tried again (what the button of "Error
  // resuming chat" calls when its callback is gone)
  add("composerAgentService", {
    _retryBackgroundCompletions(id, bubbleId) {
      tell("retry-background", { composer: id, text: bubbleId });
      setTimeout(() => (state.composers[id] = "generating"), 100);
      return Promise.resolve();
    },
  });
  if (emptyState) {
    repo.getEmptyStateDraft = () => ({
      header: { id: "empty-state-draft", source: "draft" },
      get composerDataHandle() {
        return emptyHandle;
      },
    });
  }
  if (sidebar) {
    // Cursor's agent headers: observables (value, onChange) for what the
    // sidebar shows. markAgentRead prints {"harness":"mark-read",
    // "composer":id}; unread(id) turns a header unread as a finished turn
    // does and fires onDidAgentBecomeUnread.
    const observable = (value) => {
      const fns = [];
      return {
        get value() {
          return value;
        },
        set(v) {
          value = v;
          for (const fn of fns) fn(v);
        },
        onChange(fn) {
          fns.push(fn);
          return { dispose() {} };
        },
      };
    };
    const unreadFns = [];
    const headers = sidebar.map((h) => ({
      id: h.id,
      source: h.source || "local",
      ...(h.parent ? { subagentParentId: h.parent } : {}),
      isArchived: observable(!!h.archived),
      status: observable(h.status || "done"),
      hasUnreadMessages: observable(!!h.unread),
      name: observable("SYNTHETIC-AGENT-NAME " + h.id),
    }));
    const list = observable(headers);
    repo.agents = list;
    repo.onDidAgentBecomeUnread = (fn) => {
      unreadFns.push(fn);
      return { dispose() {} };
    };
    repo.markAgentRead = async (id) => {
      tell("mark-read", { composer: id });
      const h = headers.find((x) => x.id === id);
      if (h) h.hasUnreadMessages.set(false);
    };
    state.unread = (id) => {
      const h = headers.find((x) => x.id === id);
      h.status.set("done");
      h.hasUnreadMessages.set(true);
      for (const fn of unreadFns) fn(h);
    };
    state.headers = headers;
  }
  add("agentRepositoryService", repo);
  // grok-synth has saved preferences that are not its default variant, so a
  // test can see the pick start from preferences (fast false) rather than
  // the default non-Max variant (fast true).
  const prefs = {
    "grok-synth": [
      { id: "context", value: "256k" },
      { id: "reasoning_effort", value: "low" },
      { id: "fast", value: false },
    ],
  };
  add("modelConfigService", {
    getAvailableDefaultModels: () => (subagents ? [...MODELS, ...blockMin(subModels(subagents))] : MODELS),
    getModelParameterPreferences: (modelId) => prefs[modelId],
    setModelParameterPreferences(modelId, params) {
      prefs[modelId] = params;
      tell("prefs", { model: modelId, parameters: params });
    },
    resolveModelParametersForSubmission(modelId, params, maxMode) {
      tell("resolve", { model: modelId, parameters: params, max: !!maxMode });
      return resolveParams(modelId, params, maxMode);
    },
    setModelConfigForComposer(handle, cfg) {
      state.configs[handle.composerId] = cfg;
      state.models[handle.composerId] = cfg.modelName;
      const selected = cfg.selectedModels && cfg.selectedModels[0];
      tell("model", { composer: handle.composerId, model: cfg.modelName, parameters: (selected && selected.parameters) || [] });
    },
  });
  add("glassCommandService", {
    async executeCommand(command, args) {
      if (!command.startsWith("glass.")) throw new Error("no such command: " + command);
      if (command === "glass.openAgentById") {
        if (!agents.includes(args)) return false;
        tell("open", { composer: args });
        if (neverCreated) show(args);
        else {
          setTimeout(() => (state.active = args), 100);
          setTimeout(() => (state.shown = args), 250);
        }
        return true;
      }
      tell("command", { command, folder: (args && args.folderUri) || "" });
      if (newThrows) throw new Error("synthetic newAgent failure");
      if (neverCreated) show("empty-state-draft");
      else if (blankActive) return;
      else setTimeout(() => show("empty-state-draft"), 100);
    },
  });
  add("hostService", { reload: () => tell("host-reload", {}) });
  if (deliver) {
    add("authenticationService", {
      storageService: {
        async remove(key) {
          tell("dpop-remove", { key });
          if (removeThrows) throw new Error("remove failed");
        },
      },
      async storeAccessRefreshToken(access, refresh) {
        tell("store", { access, refresh });
      },
      async storeEmailAndSignUpType(email, signUpType) {
        tell("email", { email, signUpType });
        if (emailThrows) throw new Error("email failed");
      },
    });
  }
  if (subagents) addSubagentServices(add, subagents);
  const parent = { _services: { _entries: new Map([...services].slice(0, 2)) }, _parent: null };
  const inst = { _services: { _entries: new Map([...services].slice(2)) }, _parent: parent, invokeFunction: (fn) => fn({ get: (id) => services.get(id) }) };
  const root = element({ "data-component": "root" }, 800);
  root["__reactFiber$harness"] = { memoizedProps: { className: "root" }, return: { memoizedProps: { workspace: { instantiationService: inst } }, return: null } };
  onScreen['[data-component="root"]'] = [root];

  const prompt = element({}, 300);
  const editor = element({}, 200);
  const send = element({ "aria-label": "Send message" }, 20);
  let blocks = [];
  const tiptap = {
    isDestroyed: false,
    chain() {
      const chain = {
        focus: () => chain,
        setContent(doc) {
          blocks = doc.content.map((p) => (p.content || []).map((c) => c.text).join(""));
          state.text = blocks.join("\n");
          return chain;
        },
        run: () => true,
      };
      return chain;
    },
    // like TipTap, a blank line between blocks
    getText: () => blocks.join("\n\n"),
  };
  editor["__reactFiber$harness"] = { memoizedProps: { value: { editor: tiptap, getSubmitData: () => ({ text: state.text }) } }, return: null };
  send.click = () => {
    tell("submit", { composer: state.active, text: state.text });
    state.text = "";
    // "" is the empty-state draft: Cursor reports no active agent id
    if (!/^(empty-state-draft|draft-)/.test(state.active) && !(blankActive && state.active === "")) {
      state.composers[state.active] = "generating";
      return;
    }
    if (neverCreated) return;
    if (stray) setTimeout(() => show(stray), 100);
    setTimeout(() => (state.composers["a-new"] = "generating"), 300);
    setTimeout(() => show("a-new"), stray ? 600 : 300);
  };
  const panel = element({}, 400);
  panel.getAttribute = (name) => (name === "data-glass-agent-id" ? state.shown : null);
  prompt.parents[GLASS_AGENT] = panel;
  prompt.kids[EDITOR] = [editor];
  prompt.kids[SEND] = [send];
  editor.parents[PROMPT] = prompt;
  send.parents[PROMPT] = prompt;
  onScreen[PROMPT] = [prompt];
  return state;
}

// addLooseCard puts a card outside any composer on screen: text and one
// button labelled label, which prints {"harness":"click","label":label}.
function addLooseCard(label, text) {
  const card = element({}, 200);
  card.textContent = text;
  const btn = element({}, 20);
  btn.textContent = label;
  btn.parentElement = card;
  btn.click = () => tell("click", { label });
  document.body.kids["button, [role=button], a.monaco-button"] = [btn];
}
// addLooseCards shows several such cards, each with its own box; a click
// prints {"harness":"click","label":label,"text":"card <n>"}, n the card's
// place in cards, so a test can tell which card took it.
function addLooseCards(cards) {
  const list = [];
  for (const [label, text] of cards) {
    const card = element({}, 200);
    card.textContent = text;
    const btn = element({}, 20);
    btn.textContent = label;
    btn.parentElement = card;
    const n = list.length;
    btn.click = () => tell("click", { label, text: "card " + n });
    list.push(btn);
  }
  document.body.kids["button, [role=button], a.monaco-button"] = list;
}

// addLooseBox shows one card whose box holds a button per label; a click
// prints {"harness":"click","label":label,"text":"button <n>"}.
function addLooseBox(labels, text) {
  const card = element({}, 200);
  card.textContent = text;
  document.body.kids["button, [role=button], a.monaco-button"] = labels.map((label, n) => {
    const btn = element({}, 20);
    btn.textContent = label;
    btn.parentElement = card;
    btn.click = () => tell("click", { label, text: "button " + n });
    return btn;
  });
}
// fastClock makes performance.now run times as fast, so the script's waits
// take 1/times of their nominal length.
function fastClock(times) {
  const now = performance.now.bind(performance);
  const start = now();
  performance.now = () => start + (now() - start) * times;
}

// firstLookup[selector] runs once, the first time the script queries selector.
const firstLookup = {};

globalThis.document = {
  activeElement: null,
  body: element(),
  documentElement: element(),
  createElement: () => element(),
  querySelectorAll: (selector) => {
    if (selector.startsWith("[[[")) throw new SyntaxError("not a valid selector");
    const first = firstLookup[selector];
    delete firstLookup[selector];
    if (first) first();
    return onScreen[selector] || [];
  },
  querySelector: (selector) => (onScreen[selector] || [])[0] || null,
  hasFocus: () => !dom.endsWith("-unfocused"),
  getSelection: () => null,
};
globalThis.KeyboardEvent = class KeyboardEvent extends Event {
  constructor(type, init = {}) {
    super(type, init);
    for (const k of ["key", "code", "keyCode", "which"]) this[k] = init[k];
  }
};
globalThis.requestAnimationFrame = (fn) => setTimeout(() => fn(performance.now()), 50);
globalThis.CSS = { escape: (s) => String(s) };
globalThis.vscode = {
  context: { configuration: async () => ({ windowId: 7, mainPid: 4242, perfMarks: [{ name: "code/timeOrigin", startTime: 1761700000123.4 }, { name: "code/didStartMain", startTime: 1761700000150 }], workspace: { uri: { path: "/w/proj" } } }) },
  ipcRenderer: { send: (channel) => tell("ipc", { channel }) },
};

if (dom === "composer") showComposer("c1", "generating");
if (dom === "new-agent-late") {
  const button = element({ "aria-label": "New Agent" }, 20);
  button.click = () => setTimeout(() => showComposer("c-new"), 100);
  firstLookup[NEW_CHAT] = () =>
    setTimeout(() => {
      showComposer("c-old");
      onScreen[NEW_CHAT] = [button];
    }, 300);
}
if (dom === "no-new-agent") fastClock(20);
if (dom === "picker" || dom === "picker-generating" || dom === "picker-remount") {
  showComposer("c1", dom === "picker-generating" ? "generating" : "completed");
  addPicker(onScreen[COMPOSER][0], onScreen[PROMPT][0], { remount: dom === "picker-remount" });
}
if (dom === "picker-new-agent" || dom === "picker-two-loose") {
  const prompts = [element({}, 300)];
  if (dom === "picker-two-loose") prompts.push(element({}, 300));
  onScreen[PROMPT] = prompts;
  for (const p of prompts) addPicker(null, p, { initial: "grok", label: true });
}
if (dom === "aislash") showComposerBar("b1", "cancelled", { draft: "an old draft" });
if (dom === "aislash-new-agent") {
  showComposerBar("b-old", "completed").focus();
  const button = element({ "aria-label": "New Agent (Ctrl+N)\n[Alt] Replace Agent" }, 20);
  button.click = () => setTimeout(() => showComposerBar("b-new", "cancelled", { empty: true }), 100);
  onScreen[NEW_CHAT] = [button];
}
if (dom === "aislash-cold" || dom === "aislash-cold-late") {
  showComposerBar("b-old", "completed").focus();
  const button = element({ "aria-label": "New Agent (Ctrl+N)\n[Alt] Replace Agent" }, 20);
  button.click = () =>
    setTimeout(() => {
      const first = showComposerBar("b-new", "cancelled", { empty: true, submits: false });
      setTimeout(() => reinit(first), dom === "aislash-cold" ? 300 : 2500);
    }, 100);
  onScreen[NEW_CHAT] = [button];
}
if (dom === "aislash-no-editor") showComposerBar("b1", "cancelled", { editor: false });
if (dom === "aislash-stuck") {
  showComposerBar("b1", "cancelled", { submits: false, textDelay: 0 });
  fastClock(20);
}
if (dom === "aislash-late-cleared" || dom === "aislash-late-kept") {
  showComposerBar("b1", "cancelled", { empty: true, takeDelay: 5500, clearAtOnce: dom === "aislash-late-cleared" });
}

if (dom === "probe-huge") showHuge();
if (dom === "glass") showGlass();
if (dom.startsWith("glass-subagents-")) showGlass({ subagents: dom.slice("glass-subagents-".length) });
if (dom === "glass-create-grace") { showGlass({ neverCreated: true }); fastClock(100); }
if (dom === "glass-new-throws") showGlass({ newThrows: true });
if (dom === "glass-huge-card") {
  showGlass();
  addLooseCard("Accept", "Huge agreement " + "x".repeat(5000));
}
if (dom === "glass-many-cards") {
  // Control characters are escaped six to one in JSON: the budget must count that.
  showGlass();
  addLooseCards(Array.from({ length: 80 }, (_, i) => ["Accept", "Card " + i + " " + "\u0001".repeat(4000)]));
}
if (dom === "glass-same-prefix") {
  showGlass();
  const head = "Same prefix " + "y".repeat(4100);
  addLooseCards([["Accept", head + " tail one"], ["Accept", head + " tail two"]]);
}
if (dom === "glass-terms-then-many") {
  // A model-terms card alone, then 1.5 s later 11 escape-heavy cards in
  // front of it: the report leaves it out, a click by its id still finds it.
  showGlass();
  const terms = ["Accept", "Model terms of use " + "t".repeat(40)];
  addLooseCards([terms]);
  setTimeout(() => addLooseCards([...Array.from({ length: 11 }, (_, i) => ["Accept", "Card " + i + " " + "\u0001".repeat(4000)]), terms]), 1500);
}
if (dom === "glass-many-buttons") {
  // 20 buttons in one box, the label that tells the card apart last.
  showGlass();
  addLooseBox([...Array(19).fill("Accept"), "Run"], "A box with many buttons " + "z".repeat(40));
}
if (dom === "glass-long-card" || dom === "glass-private-card" || dom === "glass-message-card") {
  showGlass();
  addLooseCard("Accept", "Model agreement " + "Full sample text. ".repeat(100) + "END OF TERMS");
  const privateSelector = '.ui-prompt-input, .ProseMirror, [contenteditable="true"], .monaco-editor, [data-message-id], .markdown-body, .markdown';
  const cardBox = document.body.kids["button, [role=button], a.monaco-button"][0].parentElement;
  if (dom === "glass-private-card") cardBox.kids[privateSelector] = [element({}, 30)];
  if (dom === "glass-message-card") cardBox.parents[privateSelector] = element({"data-message-id": "user-message"}, 100);
}
if (dom === "picker-both" || dom === "picker-unfocused") {
 showComposer("c1", "completed");
 addPicker(onScreen[COMPOSER][0], onScreen[PROMPT][0], {both:true});
}
if (dom === "picker-wrap") {
 const p = element({}, 300);
 const editor = element({}, 200);
 editor.parents[PROMPT] = p;
 p.kids[EDITOR] = [editor];
 onScreen[PROMPT] = [p];
 addPicker(null, p, {wrap:true});
}
if (dom === "glass-busy") showGlass({ composers: { a1: "completed", a2: "generating" } });
if (dom === "glass-draft") showGlass({ active: "empty-state-draft", composers: {}, draft: "my own draft" });
if (dom === "glass-empty-draft") showGlass({ active: "empty-state-draft", composers: {} });
if (dom === "glass-blank-draft") showGlass({ active: "", composers: {}, agents: [], unresolvedDraft: true, blankActive: true, emptyState: true });
if (dom === "glass-orphan-draft") showGlass({ active: "empty-state-draft", composers: {}, agents: [], unresolvedDraft: true, emptyState: true });
if (dom === "glass-named-draft") showGlass({ active: "draft-9", composers: {}, agents: [], unresolvedDraft: true, blankActive: true, namedDraft: "draft-9" });
if (dom === "glass-blank-refuse") showGlass({ active: "", composers: {}, agents: [], unresolvedDraft: true, blankActive: true });
if (dom === "glass-card") showGlass({ card: true });
if (dom === "glass-unlisted") showGlass({ listed: false });
if (dom === "glass-stray") showGlass({ stray: "a2" });
if (dom === "glass-ask") showGlass({ ask: true });
if (dom === "glass-steer" || dom === "glass-queue") showGlass({ composers: { a1: "completed", a2: "generating" }, follow: dom === "glass-steer" ? "steer" : "queue" });
if (dom === "glass-slow-agent") {
  showGlass({ slowAgent: true });
  fastClock(20);
}
if (dom === "glass-no-services") document.body.attrs["data-cursor-glass-mode"] = "true";
if (dom === "glass-running") {
  // a call as Cursor keeps it in memory: the agent's call with the
  // description, the parameters' message (commandDescription), the raw
  // arguments, and output and file content, which no report may carry
  const command = "go build ./... && scp tether relay-demo:";
  const description = "Build abc1234 for three platforms";
  const shell = {
    name: "run_terminal_command_v2",
    toolCallId: "tc-shell",
    status: "loading",
    rawArgs: JSON.stringify({ command, contents: "SYNTHETIC-FILE-CONTENT" }),
    params: { command, cwd: "/w/proj", commandDescription: description, isBackground: false },
    toolCall: { tool: { case: "shellToolCall", value: { args: { command, workingDirectory: "/w/proj", description }, result: { output: "SYNTHETIC-TOOL-OUTPUT" } } } },
    result: { output: "SYNTHETIC-TOOL-OUTPUT" },
    additionalData: { status: "running" },
  };
  const done = (name, path) => ({ toolFormerData: { name, status: "completed", params: { path }, result: { contents: "SYNTHETIC-FILE-CONTENT" } } });
  // a shell call as Cursor stores it: no agent call, the parameters as JSON
  // text with the description as commandDescription
  const stored = {
    name: "run_terminal_command_v2",
    status: "loading",
    params: JSON.stringify({ command: "journalctl --vacuum-time=7d", commandDescription: "Tidy the relay's logs", cwd: "/w/proj" }),
  };
  showGlass({
    composers: { a1: "completed", a2: "generating", a3: "generating", a4: "completed", a5: "generating", a6: "generating", a7: "generating", a8: "generating", "draft-7": "generating" },
    agents: ["a1", "a2", "a3", "a4", "a5", "a6", "a7", "a8"],
    shuffled: true,
    conversations: {
      a2: [{ text: "build it" }, done("read_file_v2", "/w/proj/go.mod"), { text: "" }, { toolFormerData: shell }],
      a3: [{ text: "tidy" }, done("edit_file_v2", "/w/proj/a.go"), { text: "Done; now the notes." }],
      a5: [{ text: "rename" }, { toolFormerData: { name: "edit_file_v2", status: "loading", params: { case: "editFileV2Params", value: { path: "/w/" + "p".repeat(397), streamContent: "SYNTHETIC-FILE-CONTENT" } } } }],
      a6: [
        { text: "look" },
        { toolFormerData: { name: "task_v2", status: "loading", additionalData: { status: "running", backgrounded: true } } },
        { toolFormerData: { name: "ripgrep_raw_search", status: "loading", params: { pattern: "TODO" }, additionalData: { status: "error" } } },
      ],
      a7: [{ text: "find" }, { toolFormerData: { name: "glob_file_search", status: "loading", rawArgs: JSON.stringify({ globPattern: "**/*.go", targetDirectory: "/w/proj" }) } }],
      a8: [{ text: "tidy logs" }, { toolFormerData: stored }],
      // idle, with a server it left running in the background and one that
      // ended there
      a4: [
        { text: "serve it" },
        {
          createdAt: "2026-11-24T10:00:00.000Z",
          toolFormerData: {
            name: "run_terminal_command_v2",
            toolCallId: "tc-serve",
            status: "loading",
            params: JSON.stringify({ command: "go run ./cmd/tether node", commandDescription: "Run the node locally", cwd: "/w/proj" }),
            result: { output: "SYNTHETIC-TOOL-OUTPUT" },
            additionalData: { status: "running", backgrounded: true },
          },
        },
        { toolFormerData: { name: "run_terminal_command_v2", toolCallId: "tc-ended", status: "completed", params: { command: "sleep 1" }, additionalData: { status: "success", backgrounded: true } } },
        { text: "It runs in the background." },
      ],
    },
    queued: [
      { composer: "a4", id: "qi-a4", query: "queued\nlocally", modelOverride: "gpt-5" },
      { composer: "a4", id: "qi bad", query: "skip this id" },
      { composer: "a4", id: "qi-long", query: "x".repeat(400) },
      { composer: "a4", id: "qi-obj", query: "obj model", modelOverride: { name: "gpt-5" } },
      { composer: "draft-7", id: "qi-draft", query: "draft queued" },
    ],
  });
}
if (dom === "glass-running-many") {
  const composers = { a1: "completed" };
  for (let i = 0; i < 40; i += 1) composers["c" + String(i).padStart(2, "0")] = "generating";
  showGlass({ composers, agents: Object.keys(composers) });
}
if (dom === "glass-queued-many") {
  const composers = { a1: "completed" };
  const queued = [];
  for (let i = 0; i < 5; i += 1) {
    const id = "q" + i;
    composers[id] = "completed";
    const n = i === 4 ? 9 : 8;
    for (let j = 0; j < n; j += 1) queued.push({ composer: id, id: id + "-" + j, query: "item " + j });
  }
  showGlass({ composers, agents: Object.keys(composers), queued });
}
if (dom === "glass-running-unreadable") showGlass({ loadedThrows: true });
if (dom === "glass-no-queue-api") showGlass({ queueApi: false, queued: [{ composer: "a1", id: "qi-1", query: "desk" }] });
// glass-stopped: a1 in front (a closing answer) and, as Cursor keeps them in
// memory, conversations that stand on stops of every shape and ones that
// are left out; every text is a canary no report may carry. With walks the
// harness prints {"harness":"walk","composer":id} for every read of a
// conversation's messages, and 1.5 s in s-mid gets one more message.
if (dom === "glass-stopped" || dom === "glass-stopped-walks") {
  const now = Date.now();
  const at = (ago) => new Date(now - ago).toISOString();
  const user = (ago) => ({ type: 1, text: "SYNTHETIC-USER-TEXT", createdAt: at(ago) });
  const done = (ago) => ({ type: 2, text: "", createdAt: at(ago), toolFormerData: { name: "read_file_v2", status: "completed", params: { path: "/w/SYNTHETIC-PATH" }, result: { contents: "SYNTHETIC-FILE-CONTENT" } } });
  const resumeButton = { id: "resume", label: "Resume", variant: "primary", callback: () => tell("callback", { composer: "s-err" }) };
  let glass = null; // the window's state, once shown
  const wakeAgain = () => {
    tell("wake", { composer: "s-wake" });
    setTimeout(() => (glass.composers["s-wake"] = "generating"), 100);
  };
  const conversations = {
    a1: [user(60000), { type: 2, text: "SYNTHETIC-ANSWER", createdAt: at(59000) }],
    "s-mid": [user(40000), done(39000)],
    "s-think": [user(42000), { type: 2, text: "", createdAt: "", thinking: { text: "SYNTHETIC-THOUGHT" } }],
    "s-blank": [user(44000), done(43500), user(43000), { type: 2, text: "" }],
    "s-unans": [done(46000), user(45000)],
    "s-err": [user(30000), done(29000)],
    "s-back": [user(50000), { type: 2, text: "SYNTHETIC-ANSWER", createdAt: at(49000) }],
    "s-note": [user(12000), { type: 2, text: "SYNTHETIC-ANSWER", createdAt: at(11000), errorDetails: { error: { error: 29, details: { title: "Switched to SYNTHETIC-MODEL", detail: "SYNTHETIC-NOTE" } }, title: "Switched to SYNTHETIC-MODEL", extraButtons: [{ label: "Learn more", variant: "primary" }] } }],
    "s-hook": [user(10000), { type: 2, text: "SYNTHETIC-HOOK-MESSAGE", createdAt: at(9000), errorDetails: { error: { error: 53, details: { title: "Submission blocked by hook", detail: "SYNTHETIC-HOOK-MESSAGE" } }, message: "SYNTHETIC-HOOK-MESSAGE" } }],
    "s-wake": [user(20000), done(19000), { type: 2, text: "", bubbleId: "b-wake", createdAt: at(18000), errorDetails: { title: "Error resuming chat", message: "SYNTHETIC-WAKE-MESSAGE", stackTrace: "SYNTHETIC-STACK", isRetryable: false, extraButtons: [{ id: "retry-background-completion", label: "Resume", variant: "primary", callback: wakeAgain }] } }],
    "s-wake2": [user(22000), { type: 2, text: "", bubbleId: "b-wake2", createdAt: at(21000), errorDetails: { title: "Error resuming chat", isRetryable: false, extraButtons: [{ id: "retry-background-completion", label: "Resume" }] } }],
    "s-bg": [user(25000), { type: 2, text: "", createdAt: at(24000), toolFormerData: { name: "task_v2", status: "loading", additionalData: { status: "running", backgrounded: true } } }],
    "s-waits": [user(26000), { type: 2, text: "", createdAt: at(25500), toolFormerData: { name: "run_terminal_command_v2", toolCallId: "tc-wait", status: "loading", additionalData: { status: "pending" } } }],
    "s-hand": [user(27000), done(26500)],
    "s-old": [user(3 * 3600000), done(3 * 3600000 - 1000)],
    "task-1": [user(28000), done(27500)],
    "s-child": [user(28000), done(27500)],
    "s-run": [user(1000), done(500)],
  };
  const data = {
    a1: { lastUpdatedAt: now - 59000 },
    "s-mid": { lastUpdatedAt: now - 39000 },
    "s-blank": { abortReason: "error", lastUpdatedAt: now - 43000 },
    "s-err": {
      abortReason: "error",
      lastUpdatedAt: now - 29000,
      submitErrorDetails: { error: { error: 41, details: { title: "SYNTHETIC-TITLE", detail: "SYNTHETIC-DETAIL" } }, title: "SYNTHETIC-TITLE", message: "SYNTHETIC-MESSAGE", stackTrace: "SYNTHETIC-STACK", connectCode: 8, isRetryable: true, resumeOnRetry: true, extraButtons: [resumeButton] },
    },
    "s-back": { abortReason: "error", lastUpdatedAt: now - 48000, text: "PUT-BACK-DRAFT", submitErrorDetails: { error: { error: 59 }, title: "SYNTHETIC-TITLE", message: "SYNTHETIC-MESSAGE", isRetryable: true, extraButtons: [] } },
    "s-note": { lastUpdatedAt: now - 11000 },
    "s-hook": { abortReason: "error", lastUpdatedAt: now - 9000 },
    "s-wake": { abortReason: "error", lastUpdatedAt: now - 18000 },
    "s-wake2": { abortReason: "error", lastUpdatedAt: now - 21000 },
    "s-bg": { lastUpdatedAt: now - 24000 },
    "s-hand": { abortReason: "user", lastUpdatedAt: now - 26500 },
    "s-old": { lastUpdatedAt: now - 3 * 3600000 },
    "task-1": { lastUpdatedAt: now - 27500 },
    "s-child": { lastUpdatedAt: now - 27500, subagentInfo: { parentComposerId: "s-mid", subagentTypeName: "SYNTHETIC-TYPE" } },
  };
  const composers = { a1: "completed", "draft-3": "completed", "s-run": "generating", "s-blank": "aborted", "s-err": "aborted", "s-back": "aborted", "s-hook": "aborted", "s-wake": "aborted", "s-wake2": "aborted", "s-hand": "aborted" };
  for (const id of Object.keys(conversations)) composers[id] ||= "completed";
  glass = showGlass({ composers, agents: Object.keys(composers), conversations, data, headers: true, countWalks: dom === "glass-stopped-walks", pending: { "s-waits": "tc-wait" } });
  if (dom === "glass-stopped-walks") setTimeout(() => conversations["s-mid"].push(done(0)), 1500);
}
if (dom === "glass-stopped-many") {
  const now = Date.now();
  const conversations = {};
  const data = {};
  const composers = { a1: "completed" };
  for (let i = 0; i < 20; i += 1) {
    const id = "m" + String(i).padStart(2, "0");
    conversations[id] = [{ type: 1, text: "SYNTHETIC-USER-TEXT" }, { type: 2, text: "", toolFormerData: { name: "read_file_v2", status: "completed" } }];
    data[id] = { lastUpdatedAt: now - 60000 + i * 1000 };
    composers[id] = "completed";
  }
  showGlass({ composers, agents: Object.keys(composers), conversations, data, headers: true, pending: {} });
}
if (dom === "glass-subagent-front") {
  showGlass({ active: "task-7", composers: { "task-7": "completed", a1: "completed" }, agents: ["task-7", "a1"] });
}
// glass-stopped-restored: s-restored came back from storage aborted, with no
// abort reason (Cursor stores none); s-cut runs, and 1 s in it stops with no
// reason either, as a request that failed to go out leaves it in memory.
if (dom === "glass-stopped-restored") {
  const now = Date.now();
  const steps = () => [
    { type: 1, text: "SYNTHETIC-USER-TEXT", createdAt: new Date(now - 5000).toISOString() },
    { type: 2, text: "", createdAt: new Date(now - 4000).toISOString(), toolFormerData: { name: "read_file_v2", status: "completed" } },
  ];
  const conversations = { "s-restored": steps(), "s-cut": steps() };
  const data = { "s-restored": { lastUpdatedAt: now - 4000 }, "s-cut": { lastUpdatedAt: now - 4000 } };
  const glass = showGlass({ composers: { a1: "completed", "s-restored": "aborted", "s-cut": "generating" }, agents: ["a1", "s-restored", "s-cut"], conversations, data, headers: true, pending: {} });
  setTimeout(() => (glass.composers["s-cut"] = "aborted"), 1000);
}
// glass-sidebar: Cursor's headers, one of each mark and each kind left out;
// 2.5 s in, a2's turn ends while it is not shown and it turns unread.
if (dom === "glass-sidebar") {
  const glass = showGlass({
    sidebar: [
      { id: "a1", status: "done", unread: true },
      { id: "a2", status: "in_progress", unread: true },
      { id: "a3", status: "needs_attention" },
      { id: "a4", status: "error" },
      { id: "a5", status: "done" },
      { id: "draft-3", status: "done", unread: true, source: "draft" },
      { id: "a6", status: "done", unread: true, archived: true },
      { id: "task-1", status: "in_progress", parent: "a1" },
      { id: "bc-1", status: "done", unread: true, source: "cloud" },
      { id: "bad id", status: "done", unread: true },
    ],
  });
  setTimeout(() => glass.unread("a2"), 2500);
}
if (dom === "deliver") showGlass({ deliver: true });
if (dom === "deliver-no-store") showGlass();
if (dom === "deliver-email-throws") showGlass({ deliver: true, emailThrows: true });
if (dom === "deliver-remove-throws") showGlass({ deliver: true, removeThrows: true });
if (dom === "glass-sidebar-many") {
  const sidebar = [];
  for (let i = 0; i < 130; i += 1) sidebar.push({ id: "u" + String(i).padStart(3, "0"), status: "done", unread: true });
  showGlass({ sidebar });
}

await import(pathToFileURL(script).href);
