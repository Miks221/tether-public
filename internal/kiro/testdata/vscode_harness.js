// Runs the bridge extension under Node.js with a stand-in vscode module.
// KIRO_TEST_FOLDERS and KIRO_TEST_ENDPOINTS (JSON) are what the window
// shows; every executed command is printed as one JSON line.
"use strict";
const Module = require("module");

const folders = JSON.parse(process.env.KIRO_TEST_FOLDERS || "[]");
const endpoints = JSON.parse(process.env.KIRO_TEST_ENDPOINTS || "[]");
const vscode = {
  workspace: { workspaceFolders: folders.map((p) => ({ uri: { scheme: "file", fsPath: p } })) },
  commands: {
    async executeCommand(cmd, ...args) {
      console.log(JSON.stringify({ cmd, args }));
      if (cmd === "kiro.agentRegistry.getAgentEndpoints") return endpoints;
      if (cmd === "kiroAgent.sessions.create") return { sessionId: "sess_00000000-0000-4000-8000-0000000000ff" };
      if (cmd === "kiroAgent.sessions.switch" && args[0] === "fail") throw new Error("no such session");
      return undefined;
    },
  },
};
const load = Module._load;
Module._load = function (request, parent, isMain) {
  if (request === "vscode") return vscode;
  return load.call(this, request, parent, isMain);
};
require(process.argv[2]).activate({ subscriptions: [] });
