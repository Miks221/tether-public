// The hosts the page takes over: Cursor, Codex, Kiro and DSH. Each is a table of
// the node's action names and of what the host can do from the phone; app.js
// asks the table instead of naming actions, so a conversation of one host
// never goes through another's actions, route or cache. Nothing here touches
// the page or the network: it is data, and a guard for refused actions.

export const HOST_IDS = ["cursor", "codex", "kiro", "dsh", "antigravity", "claude"];

// actions: the node's names for the page's verbs. queue: a message sent
// mid-turn waits in the node's queue (all four hosts; a node older than the
// queue of Codex, Kiro and DSH answers "busy" for them instead, and the
// message stays in the box). queueNow: Send Now on a tether row (Cursor).
// cursorQueue: Cursor's own desktop queue as cursor_items, drawn first.
// cont: the "continue" button. models: the host's
// model list leaves out its Auto (model "default", which a send may name all
// the same) and names models only the host's own window may pick: those are
// shown, not offered. asks: Codex, Kiro and DSH's approvals and questions reach
// the page as cards, and the composer stays: a message sent while one waits
// is queued. readsState: the host's read says whether a turn is running
// and what is still asked, so an event only hints at it; Codex's read
// lists what is still asked, and its events say whether a turn is running.
// pick: the model a send may name, which the host keeps using for the turns
// after it. list: the action answering the models, and with a conversation's
// id the one it uses now; fresh: list also answers without an id, for a new
// conversation; effort: a send may name a reasoning effort too; effortWithModel:
// an effort is refused unless the send also names its model. foregroundOnly:
// background reads must omit id and verify the returned conversation, since
// older Cursor bridges bring an id to the front in order to read its picker.
// questions: the action answering Cursor's questions (Plan mode's
// ask_question form), which come with the read and the events like Kiro's
// asks, and leave the composer as they do.
// stop / respond: Cursor's molten interrupt and interaction answer. Both
// are granted by name. The stop control is shown only while the open read
// says source molten, names a running turn, and cursor.status says the
// molten control plane is on.
// attach: a send may carry pictures uploaded over conversation.attach
// (attachments); the composer shows its attach button only while the
// node's cursor.status also says this host takes them now (takesPictures).
export const HOSTS = {
  cursor: {
    id: "cursor",
    label: "Cursor",
    actions: { list: "conversations.list", read: "conversation.read", send: "conversation.send", stop: "cursor.conversation.interrupt", respond: "cursor.interaction.respond", new: "conversation.new", open: "cursor.open", status: "cursor.status", restart: "cursor.restart", patch: "cursor.patch" },
    queue: true,
    queueNow: true,
    cursorQueue: true,
    cont: true,
    models: true,
    asks: false,
    readsState: false,
    pick: { list: "cursor.models", fresh: true, effort: true, effortWithModel: true, foregroundOnly: true },
    questions: "cursor.ask.respond",
    share: true,
    attach: true,
  },
  codex: {
    id: "codex",
    label: "Codex",
    immediateSend: true,
    codexQueue: true,
    actions: { list: "codex.conversations.list", read: "codex.conversation.read", send: "codex.conversation.send", stop: "codex.conversation.interrupt", respond: "codex.interaction.respond", new: "codex.conversation.new", open: "codex.open", status: "codex.status", restart: "codex.restart", resume: "codex.conversation.continue" },
    queue: true,
    cont: false,
    models: false,
    asks: true,
    readsState: false,
    pick: { list: "codex.models", fresh: true, effort: true },
    share: true,
    attach: true,
  },
  kiro: {
    id: "kiro",
    label: "Kiro",
    actions: { list: "kiro.conversations.list", read: "kiro.conversation.read", send: "kiro.conversation.send", stop: "kiro.conversation.interrupt", respond: "kiro.interaction.respond", new: "kiro.conversation.new", open: "kiro.open", status: "kiro.status", restart: "kiro.restart" },
    queue: true,
    cont: false,
    models: false,
    asks: true,
    readsState: true,
    pick: { list: "kiro.models", fresh: false, effort: false },
    share: true,
    attach: true,
  },
  dsh: {
    id: "dsh",
    label: "DSH",
    actions: { list: "dsh.conversations.list", read: "dsh.conversation.read", send: "dsh.conversation.send", stop: "dsh.conversation.interrupt", respond: "dsh.interaction.respond", new: "dsh.conversation.new", status: "dsh.status", restart: "dsh.restart" },
    queue: true,
    cont: false,
    models: false,
    asks: true,
    readsState: true,
    pick: { list: "dsh.models", fresh: true, effort: true },
    share: true,
    attach: true,
  },
  claude: {
    id: "claude",
    label: "Claude Code",
    actions: { list: "claude.conversations.list", read: "claude.conversation.read", send: "claude.conversation.send", stop: "claude.conversation.interrupt", respond: "claude.interaction.respond", new: "claude.conversation.new", status: "claude.status" },
    queue: false,
    cont: false,
    models: false,
    asks: true,
    readsState: true,
    pick: { list: "claude.models", fresh: true, effort: true, effortWithModel: true },
    share: false,
    attach: false,
  },
  antigravity: {
    id: "antigravity",
    label: "Antigravity",
    actions: { list: "antigravity.conversations.list", read: "antigravity.conversation.read", send: "antigravity.conversation.send", stop: "antigravity.conversation.interrupt", respond: "antigravity.interaction.respond", new: "antigravity.conversation.new", status: "antigravity.status", restart: "antigravity.restart" },
    queue: true,
    cont: false,
    models: false,
    asks: true,
    readsState: true,
    pick: { list: "antigravity.models", fresh: true, effort: false },
    share: true,
    attach: false,
  },
};

// ATTACH_ACTION uploads a picture for a send of any host.
export const ATTACH_ACTION = "conversation.attach";

// takesPictures: host's sends carry pictures and the node, by its last
// cursor.status (status), takes them for that host now.
export function takesPictures(host, status) {
  const h = hostOf(host);
  return !!h.attach && status?.attach?.hosts?.[h.id] === true;
}

// pictureCap is the largest picture the node takes, as cursor.status says;
// 0 when it has not said.
export function pictureCap(status) {
  const n = Number(status?.attach?.max_bytes);
  return Number.isFinite(n) && n > 0 ? n : 0;
}

// hostOf is the table of a host id; anything unknown is Cursor, the page's
// first host.
export function hostOf(id) {
  return typeof id === "string" && Object.hasOwn(HOSTS, id) ? HOSTS[id] : HOSTS.cursor;
}

// convHash is the page address of a conversation: Cursor keeps #/c/<id>
// (links and notifications already carry it), the others #/<host>/<id>.
export function convHash(host, id) {
  return (host === "cursor" ? "#/c/" : `#/${host}/`) + encodeURIComponent(id);
}

// parseConversation reads the part of an address after "#" and returns
// {host, id} for a conversation route, or null for anything else.
export function parseConversation(path) {
  const m = /^\/(c|codex|kiro|dsh|antigravity|claude)\/(.+)$/.exec(path || "");
  if (!m) return null;
  let id;
  try {
    id = decodeURIComponent(m[2]);
  } catch {
    return null;
  }
  return id ? { host: m[1] === "c" ? "cursor" : m[1], id } : null;
}

// grantCommand is what to run on the node's computer to give a device actions.
// deviceId is the device id, never the note or the short number.
export function grantCommand(deviceId, ...actions) {
  return `tether devices grant ${deviceId} ${actions.join(" ")}`;
}

const knownDevices = new Map();
const deviceShort = /^[A-Z2-7]{4,24}$/;

// rememberDevices keeps the latest device.list rows so a later refusal can
// name the device. The note is display text; the id stays the identifier.
export function rememberDevices(rows) {
  if (!Array.isArray(rows)) return;
  for (const row of rows) {
    if (row && typeof row.id === "string" && row.id) knownDevices.set(row.id, row);
  }
}

export function knownDevice(id) {
  return knownDevices.get(id) || null;
}

function shownNote(value) {
  const s = String(value || "").replace(/[\u0000-\u001f\u007f]/g, "").trim();
  const chars = Array.from(s);
  return (chars.length > 64 ? chars.slice(0, 64).join("") : s) || "设备";
}

// deviceLabel is the note and, when the node sent one, its short number.
// The short number is display only and is never sent back as an id.
export function deviceLabel(row) {
  const note = shownNote(row && row.name);
  const short = String((row && row.short) || "");
  return deviceShort.test(short) ? `${note}（${short}）` : note;
}

const hostLabel = (action) => hostOf(action.split(".")[0]).label;

// callGuarded calls an action of a link and remembers, per connection, the
// ones the node refused (unauthorized) or does not know (unsupported): the
// node closes a session at its third refused request, and an old node will
// not learn the action by being asked again. The first refusal says what to
// do on the computer; later calls of that action fail the same way without
// being sent (guarded is true on that error). What a person taps (manual) is
// always sent: granting it on the computer and tapping again works, and a
// person who keeps tapping an action that is still refused costs the session,
// which the page opens again. An answer that goes through forgets the
// refusal. Any other failure, a busy answer included, passes through and is
// not remembered. link.denied is a Set of "<code>:<action>" (the page clears
// it when a connection starts and when it comes back into view). A refusal
// the node sent keeps its own words as detail: a send may be refused for the
// model it names, which is not the action missing.
export async function callGuarded(link, action, args, deviceId, { manual = false } = {}) {
  const denied = (link.denied ||= new Set());
  const refuse = (code) => {
    const row = knownDevice(deviceId);
    const who = row ? deviceLabel(row) : "这台设备";
    const text =
      code === "unauthorized"
        ? `${who}没有 ${action} 权限：在这台电脑上运行 ${grantCommand(deviceId, action)}，授权后回到本页再试`
        : `这台电脑还没打开 ${hostLabel(action)}：在电脑上的 tether 里打开它，或者升级 tether，再回来刷新`;
    return Object.assign(new Error(text), { code });
  };
  if (!manual) {
    for (const code of ["unauthorized", "unsupported"]) {
      if (denied.has(`${code}:${action}`)) throw Object.assign(refuse(code), { guarded: true });
    }
  }
  try {
    const result = await link.call(action, args);
    denied.delete(`unauthorized:${action}`);
    denied.delete(`unsupported:${action}`);
    return result;
  } catch (e) {
    if (e && (e.code === "unauthorized" || e.code === "unsupported")) {
      if (e.code === "unauthorized" || !manual) {
        denied.add(`${e.code}:${action}`);
        throw Object.assign(refuse(e.code), { detail: typeof e.raw === "string" ? e.raw : (typeof e.message === "string" ? e.message : "") });
      }
    }
    throw e;
  }
}

// An older node cuts the title and the command of an approval at 500 bytes
// (and folds their line breaks into spaces), without saying so. A cut leaves
// between 497 and 500 bytes. A question is never inferred that way: its text
// is sent whole, or the form is oversize and has no text. A node that says
// shortened or oversize is believed.
export const NODE_CUT = 500;
const ERRORS = {
  unauthorized: "被拒绝：设备未配对、未授权该操作，或手机时间与电脑相差超过 2 分钟",
  unsupported: "这台 node 还不支持这个操作",
  internal: "node 内部出错",
};

// A node error the page does not recognise. The node's own words, when there
// are any, sit in a muted line next to this, not in the sentence.
const UNKNOWN_NODE = "电脑返回了一个还不认识的错误";

// Stable fragments of node messages, matched on the lowercased text. Longer
// phrases that contain a shorter one are listed first.
const NODE_ERROR_RULES = [
  ["kiro cannot confirm this approve for me setting", "Kiro 未确认自动审查设置，消息未发出。请检查组织策略或改为「跟随 Kiro」"],
  ["dsh needs a bridge with permission presets", "请更新 DSH 插件并重启 DSH，或将执行权限改回「跟随 DSH」"],
  ["dsh cannot confirm the selected permission preset", "DSH 未确认权限预设，消息未发出。请检查预设或改为「跟随 DSH」"],
  ["managed turn changed", "这一轮已结束，没有中断新回复"],
  ["claude code unavailable", "无法启动 Claude Code，请检查电脑上的 CLI 和登录状态"],
  ["claude code cli not installed", "这台电脑未找到 Claude Code 命令行"],
  ["claude code disabled", "这台电脑已关闭 Claude Code"],
  ["claude code busy", "Claude Code 仍在运行，本条未发送，请稍后重试"],
  ["claude code session active", "会话仍在使用或无法确认空闲。请先在原终端退出这条会话"],
  ["claude code model or effort unavailable", "未找到该模型或力度，请刷新模型列表并确认 Magpie 可用"],
  ["claude code did not confirm", "Claude Code 未确认启动，请检查 CLI 版本、登录和权限"],
  ["claude code request expired", "这条请求已经失效，请刷新对话"],
  ["claude code turn expired", "这轮已经结束，未中断后续任务"],
  ["claude code history unavailable", "读不到这台电脑上的 Claude Code 记录"],
  ["codex is returning to the desktop", "正在交还桌面，消息未发出"],
  ["codex delivery is busy", "正在投递消息，请稍后再交还"],
  ["codex did not confirm interruption", "未确认中断，已暂停队列，请检查原对话"],
  ["still waiting for codex to release", "Codex 尚未释放对话，已暂停队列，请稍后刷新"],
  ["no space left on device", "电脑的磁盘满了，腾出空间再试"],
  ["not enough space on the disk", "电脑的磁盘满了，腾出空间再试"],
  ["tether's dsh bridge is out of date", "tether 的 DSH 插件是旧版，重启 DSH 后生效"],
  ["tether's dsh bridge is not installed", "tether 的 DSH 插件没装"],
  ["antigravity is not running", "Antigravity 没开，发不了；在电脑上打开它再试"],
  ["the codex app has not opened this conversation", "Codex 还没打开这条对话"],
  ["the codex app did not take the model or effort", "选的模型或力度没被接受，没有发出去"],
  ["could not set the model or effort in the codex app", "没能在 Codex 里设上模型或力度，没有发出去"],
  ["could not set the model in the kiro window", "没能在 Kiro 窗口里设上模型，没有发出去"],
  ["could not start the codex conversation", "Codex 没有建起对话"],
  ["could not start the codex app", "电脑上的 Codex 没能打开"],
  ["could not open the conversation in the codex app", "没能在 Codex 里打开这条对话"],
  ["the codex app did not open the conversation in time", "Codex 没有及时打开这条对话"],
  ["the codex app did not start in time", "Codex 没有及时打开"],
  ["the codex app refused", "Codex 拒绝了这次操作"],
  ["could not reach the codex app", "连不上 Codex"],
  ["no codex cli found", "这台电脑上没有 Codex 的命令行"],
  ["could not read codex's models", "读不到 Codex 的模型列表"],
  ["could not stop the first turn", "这一轮停不了"],
  ["model must be a model id as kiro.models", "模型得用 Kiro 列出的 id"],
  ["model must be a model slug", "模型名得是 Codex 列出的那个"],
  ["this kiro does not offer tether a choice of model", "这个 Kiro 不能在这边选模型，不选模型再发"],
  ["unknown model for this kiro", "选的模型没被接受，没有发出去"],
  ["did not take the model", "选的模型没被接受，没有发出去"],
  ["kiro has not run for this user", "电脑上的 Kiro 还没运行过"],
  ["codex has not run for this user", "电脑上的 Codex 还没运行过"],
  ["open this folder, and only it", "先在 Kiro 里只打开这个文件夹"],
  ["more than one kiro window", "不止一个 Kiro 窗口开着这个文件夹，先关掉多余的"],
  ["the kiro window that asked is not connected", "提问的那个 Kiro 窗口没连上"],
  ["could not reach the kiro window", "连不上 Kiro 的窗口"],
  ["kiro refused", "Kiro 拒绝了这次操作"],
  ["kiro could not start a conversation", "Kiro 没有建起对话"],
  ["did not report the new conversation", "新对话没有回报"],
  ["antigravity hub unavailable", "连不上 Antigravity"],
  ["antigravity did not start a conversation", "Antigravity 没有建起对话"],
  ["antigravity is disabled", "这台电脑上的 Antigravity 还没打开"],
  ["this antigravity card is handled on the computer", "这张卡请在电脑上处理"],
  ["refused: no effort choice", "没有力度可选，没有发出去"],
  ["did not stop midway; nothing to continue", "上一轮不是中途停下的，没有可继续的"],
  ["codex is busy with this conversation or has messages waiting", "Codex 还在忙或有消息在排队，没有继续"],
  ["no default model; nothing was sent", "没有默认模型，没有发出去"],
  ["unknown model; nothing was sent", "选的模型没被接受，没有发出去"],
  ["unknown effort; nothing was sent", "选的力度没被接受，没有发出去"],
  ["dsh refused the request", "DSH 拒绝了这次操作，没有发出去"],
  ["has not continued this question", "这个问题还没继续，没有发出去"],
  ["did not take the pictures", "这张图发不出去，没有发出去"],
  ["did not accept the request", "DSH 没有接受这次操作"],
  ["returned an unreadable", "DSH 返回的内容读不懂"],
  ["did not return a conversation id", "DSH 没有给出新对话"],
  ["questions are answered, not dismissed", "这个问题要回答，不能跳过，没有发出去"],
  ["answer must be non-empty", "回答不能是空的，没有发出去"],
  ["id and tool_call_id required", "缺少对话和要回答的那一项"],
  ["tool_call_id required", "缺少要回答的那一项"],
  ["an approval request takes one of its option ids", "批准要选卡片上的一项"],
  ["a question takes an answer", "这个问题要一个回答"],
  ["prompt required (at most 64 kib)", "内容不能为空，最多 64 KiB"],
  ["the node is stopping", "电脑上的 tether 正在退出"],
  ["dsh is not running", "电脑上的 DSH 没开"],
  ["could not start dsh", "电脑上的 DSH 没能打开，没有发出去"],
  ["dsh did not start in time", "DSH 没有及时打开，没有发出去；稍后再试"],
  ["effort is none, minimal, low, medium, high or xhigh", "力度只能是 none、minimal、low、medium、high 或 xhigh"],
  ["workspace must be a project folder", "工作区不能是家目录、点开头的目录，或放着程序的目录"],
  ["workspace must be an absolute local path", "工作区得是本机的绝对路径"],
  ["bridge not connected", "电脑上的 Cursor 旁路没连上"],
  ["bridge reconnecting", "旁路正在重连，稍后再试"],
  ["still queued on the computer", "这一轮还排在电脑上，取消不了"],
  ["may have gone out", "电脑没有及时回答，这次操作可能已经发出去了，先看一眼再试"],
  ["did not answer in time", "电脑没有及时回答"],
  ["did not list its models in time", "模型列表没能及时读到，再试一次"],
  ["conversation history unavailable", "读不到这台电脑上的对话记录"],
  ["codex history unavailable", "读不到这台电脑上的 Codex 记录"],
  ["kiro history unavailable", "读不到这台电脑上的 Kiro 记录"],
  ["dsh history unavailable", "读不到这台电脑上的 DSH 记录"],
  ["antigravity history unavailable", "读不到这台电脑上的 Antigravity 记录"],
  ["transcript unavailable", "读不到这条对话的记录"],
  ["picture unavailable", "这张图读不到"],
  ["unsent draft", "电脑上的输入框里还有没发出的草稿，先发出或清掉"],
  ["still making a new agent", "Cursor 还在新建对话，过几秒再试"],
  ["belongs to molten", "这条对话在 Molten 里，这边发不了"],
  ["not taking writes", "电脑上的 Cursor 现在只读，发不了"],
  ["belongs to another app", "这条排队属于别的程序，这里发不了"],
  ["no such queue item", "这条排队已经不在了"],
  ["queued in molten on the computer", "这条排在电脑上的 Molten 里，排序和编辑请在电脑上做"],
  ["molten does not take a model", "Molten 对话不能指定模型、力度或带图片"],
  ["molten did not take the message", "电脑上的 Cursor 没收下这条消息"],
  ["molten did not take it", "电脑上的 Cursor 没接受这次操作"],
  ["failed: unconfirmed", "电脑没确认这条已经开始，先看一眼对话再试"],
  ["has not settled", "上一条还在发，稍后再试"],
  ["being answered from another device", "另一台设备正在处理这一项"],
  ["invalid answer", "回答和问题对不上"],
  ["no longer waiting", "这一项已经不在等了：可能已在电脑上处理"],
  ["changed on the computer", "这一项刚在电脑上变过，看一眼再处理"],
  ["what waits on the computer could not be read", "现在读不到电脑上等你处理的内容，稍后再试"],
  ["the answer did not reach the computer", "回答没送到电脑，稍后再试"],
  ["fast needs max mode", "Fast 要开 Max Mode，在 Cursor 里选，没有发出去"],
  ["that effort needs max mode", "这个力度要开 Max Mode，在 Cursor 里选，没有发出去"],
  ["that model needs max mode", "这个模型要开 Max Mode，在 Cursor 里选，没有发出去"],
  ["that model has no fast choice", "这个模型没有 Fast，没有发出去"],
  ["that model has no reasoning effort", "这个模型没有力度可选，没有发出去"],
  ["no such effort", "这个模型没有这个力度，没有发出去"],
  ["no such model", "没有这个模型，没有发出去"],
  ["auto does not take an effort or fast", "Auto 不能选力度或更快，没有发出去"],
  ["name a model to set an effort", "要选力度就先选一个模型，没有发出去"],
  ["not in the molten window", "这条对话不在 Molten 窗口里，停不了"],
  ["does not apply to", "这个操作对不上这张卡"],
  ["the card belongs to another conversation", "这张卡属于另一条对话"],
  ["the card is no longer shown", "这张卡已经不在了"],
  ["the card is not an approval request", "这不是一张批准卡"],
  ["already been handled", "这条模型条款已经处理过了"],
  ["card shows no", "这张卡上没有这个按钮"],
  ["card is shown", "没有这张卡"],
  ["invalid card", "这张卡对不上"],
  ["workspace must be an existing absolute", "工作区得是本机上一个存在的绝对路径文件夹"],
  ["not trusted in cursor", "这个工作区在 Cursor 里还没被信任，没有发出去"],
  ["queued in cursor on the computer", "这条排在电脑上的 Cursor 里，这里只能删除"],
  ["has no steered delivery", "这版 Cursor 不能插话"],
  ["queued turn is not on this conversation", "这条排队不在当前对话里"],
  ["does not take pictures", "Molten 不能带图片，没有发出去"],
  ["cannot open a molten chat", "这版 Cursor 开不了 Molten 对话，没有发出去"],
  ["cannot run a molten chat", "这版 Cursor 不能在 Molten 里指定模型，没有发出去"],
  ["molten did not list models", "Molten 没有给出模型列表"],
  ["the daemon did not answer and the message was not sent", "电脑没有及时回答，消息没有发出去"],
  ["the session may have been opened", "电脑没有及时回答，对话可能已经建好，没有再试"],
  ["did not list its models", "模型列表没读到"],
  ["agent daemon is not reachable", "连不上 Cursor 的 agent 守护进程"],
  ["refused to list its models", "Cursor 的 agent 守护进程拒绝列出模型"],
  ["malformed answer from cursor's agent daemon", "Cursor 的 agent 守护进程返回的模型列表读不懂"],
  ["an attached picture is gone", "附上的图片已经不在了，这条排队被丢掉了"],
  ["molten is in use on this computer", "这台电脑正在用 Molten，只能在 Agents 窗口新建，没有发出去"],
  ["the cursor window is reloading", "Cursor 窗口正在重新加载，几秒后再试"],
  ["the prompt was not sent", "对话已在 Cursor 打开，但这条没有发出去"],
  ["the focused cursor conversation changed", "电脑上的前台对话换了，没有发出去"],
  ["codex queue change unconfirmed", "队列变更未确认，请核对后再操作"],
  ["codex queue unavailable", "暂时无法访问 Codex 队列"],
  ["codex follow-up setting unavailable", "读不到 Codex 偏好，请手动选择排队或插话"],
  ["codex cannot steer this turn", "当前轮次不能插话，请等待审批或改为排队"],
  ["queue unavailable", "排队暂时不可用"],
  ["text must be non-empty, at most 64 kib", "内容不能为空，最多 64 KiB"],
  ["queue cancel: the cursor bridge is older", "这版 Cursor 旁路太旧，取消不了排队：重新打补丁并重载"],
  ["cannot set session permissions", "这版 Cursor 设不了会话权限，没有发出去"],
  ["fast is not available at this effort", "这个力度没有 Fast，没有发出去"],
  ["that model asks for a confirmation", "这个模型要在 Cursor 里确认后才能用"],
  ["the first turn is still starting", "第一轮还在开始，过一会儿再试"],
  ["refused: unknown model", "选的模型没被接受，没有发出去"],
  ["cannot stop a running turn", "这台设备不能停掉正在进行的一轮，没有发出去"],
  ["stopping the running turn needs approval", "停掉这一轮要先批准，没有发出去"],
  ["molten did not", "电脑上的 Cursor 没完成这次操作"],
];

// nodeRaw is the protocol message. The connection keeps it on the error so a
// check for the node's own words still sees them after the page has a Chinese sentence.
export function nodeRaw(e) {
  if (!e) return "";
  if (typeof e.raw === "string") return e.raw;
  return typeof e.message === "string" ? e.message : "";
}

// knownNodeError is the Chinese sentence for a node error the page knows,
// or "" when the words should stay generic. A sentence this page already
// wrote (it contains Chinese and matched no fragment) is returned as it is.
function knownNodeError(e) {
  if (!e) return "";
  const code = String(e.code || "");
  const raw = nodeRaw(e);
  // a sentence the page wrote may quote the node's words: those are not matched again
  if (!e.node && typeof e.raw !== "string" && /[\u4e00-\u9fff]/.test(raw)) return raw;
  const low = raw.toLowerCase();
  if (low === "not-running" || code === "not-running") return "现在没有在生成";
  if (low === "changed" || code === "changed") return "这一轮已结束，新的一轮没有停";
  if (low === "gone") return "这一项已经不在等了：可能已在电脑上处理";
  if (low === "unavailable") return "现在读不到电脑上的这一项，稍后再试";
  if (low === "not_found" || /invalid\b.*conversation id/.test(low) || /no such\b.*conversation/.test(low)) return "没有这个对话";
  if (low.includes("is disabled in node.toml")) {
    const who = low.includes("kiro") ? "Kiro" : low.includes("dsh") ? "DSH" : low.includes("codex") ? "Codex" : "这个程序";
    return `这台电脑还没打开 ${who}：在电脑上的 tether 里打开它，或者升级 tether，再回来刷新`;
  }
  for (const [frag, text] of NODE_ERROR_RULES) {
    if (low.includes(frag)) return text;
  }
  if (/[\u4e00-\u9fff]/.test(raw)) return raw;
  if (code === "unauthorized") return ERRORS.unauthorized;
  if ((!raw || raw === code) && ERRORS[code]) return ERRORS[code];
  return "";
}

export function errorText(e) {
  if (!e) return "失败";
  const known = knownNodeError(e);
  if (known) return known;
  if (e.node || e.code) return UNKNOWN_NODE;
  return nodeRaw(e) || "失败";
}

// errorRawMuted is the node's own text for a muted line, and only when the
// page has no sentence for it. e.hint is that line already chosen by a caller
// that wrapped the error in its own sentence.
export function errorRawMuted(e) {
  if (!e) return "";
  if (typeof e.hint === "string" && e.hint) return e.hint;
  if (knownNodeError(e)) return "";
  const raw = nodeRaw(e);
  if ((e.node || e.code) && raw && !/[\u4e00-\u9fff]/.test(raw)) return raw;
  return "";
}

// conversationGone is an id the node does not have, or one it will not accept.
export function conversationGone(e) {
  const low = nodeRaw(e).toLowerCase();
  return low === "not_found" || /invalid\b.*conversation id/.test(low) || /no such\b.*conversation/.test(low);
}

export function askShortened(ask) {
  if (ask?.oversize === true || ask?.shortened === true) return true;
  if (typeof ask?.shortened === "boolean") return ask.shortened;
  if (ask?.kind === "question") return false;
  const bytes = (s) => new TextEncoder().encode(typeof s === "string" ? s : "").length;
  const band = (n) => n >= NODE_CUT - 3 && n <= NODE_CUT;
  return band(bytes(ask?.title)) || band(bytes(ask?.detail));
}
