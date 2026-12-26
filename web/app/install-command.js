export function installCommand(value, role) {
  const input = String(value || "").trim();
  if (!input || /[\s'"`$\\]/.test(input) || !["node", "relay"].includes(role)) return "";
  let url;
  try {
    url = new URL(input.includes("://") ? input : `https://${input}`);
  } catch {
    return "";
  }
  if (!["https:", "wss:"].includes(url.protocol) || url.username || url.password || url.port || url.search || url.hash || url.pathname !== "/") return "";
  const hostname = url.hostname;
  if (hostname.length > 253 || !hostname.includes(".") || /^\d+(?:\.\d+){3}$/.test(hostname) || !hostname.split(".").every(label => /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(label))) return "";
  const argument = role === "node" ? `node --relay https://${hostname}` : `relay --host ${hostname}`;
  return `curl -fsSL https://github.com/Miks221/tether-public/releases/latest/download/install.sh | sh -s -- ${argument}`;
}
