import { installCommand } from "./install-command.js";

const host = document.getElementById("install-host");
const tabs = [...document.querySelectorAll("[data-role]")];
const copy = document.getElementById("install-copy");
const output = document.getElementById("install-command");
const error = document.getElementById("install-error");
const feedback = document.getElementById("install-copy-status");
let role = "node";

function render() {
  const command = installCommand(host.value, role);
  output.textContent = command || "填写域名后生成安装命令";
  copy.disabled = !command;
  const invalid = !!host.value.trim() && !command;
  error.hidden = !invalid;
  error.textContent = invalid ? "请输入完整域名或 HTTPS 网址，不要包含账号、端口、查询参数或路径。" : "";
  host.setAttribute("aria-invalid", String(invalid));
  feedback.textContent = "";
}

function select(next) {
  role = next;
  for (const tab of tabs) {
    const active = tab.dataset.role === role;
    tab.setAttribute("aria-selected", String(active));
    tab.tabIndex = active ? 0 : -1;
  }
  document.getElementById("install-panel").setAttribute("aria-labelledby", `install-${role}-tab`);
  document.getElementById("install-role-help").textContent = role === "node" ? "macOS / Linux · 以使用 AI 应用的普通用户运行" : "Linux + systemd · 需要 sudo、自己的域名和 Cloudflare 授权";
  document.getElementById("install-check").textContent = role === "node" ? "tether setup check" : "sudo tether setup check --relay";
  const steps = role === "node" ? ["在电脑终端运行命令，按提示安装。", "在自己的服务器登记电脑，等待连接。", "用手机打开输出的配对链接。"] : ["在服务器终端运行命令，安装服务和隧道。", "按提示完成 Cloudflare 授权，确认 HTTPS 入口可达。", "回到「我的电脑」，接入电脑并配对手机。"];
  document.getElementById("install-steps").replaceChildren(...steps.map(text => {
    const item = document.createElement("li");
    item.textContent = text;
    return item;
  }));
  render();
}

host.addEventListener("input", render);
for (const tab of tabs) {
  tab.addEventListener("click", () => select(tab.dataset.role));
  tab.addEventListener("keydown", event => {
    if (!["ArrowLeft", "ArrowRight", "Home", "End"].includes(event.key)) return;
    event.preventDefault();
    const target = event.key === "Home" ? tabs[0] : event.key === "End" ? tabs[1] : tabs.find(item => item !== tab);
    select(target.dataset.role);
    target.focus();
  });
}
copy.addEventListener("click", async () => {
  const command = installCommand(host.value, role);
  if (!command) return;
  try {
    await navigator.clipboard.writeText(command);
    feedback.textContent = "已复制，到目标电脑的终端粘贴运行。";
  } catch {
    feedback.textContent = "浏览器未允许复制，请选中命令手动复制。";
  }
});
render();
