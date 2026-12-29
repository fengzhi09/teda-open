// ACP v1 测试夹具：在容器内充当 agent。用法 node acp_peer.mjs <case>
// case: happy | permission_allow | permission_deny | hang | badframe | unsupported
// 响应与通知全部使用标准 schema 形状，由固定版本 SDK 严格解码。
import fs from "node:fs";

const caseName = process.argv[2] || "happy";
const sessionId = "fixture-session";
const model = process.env.FIXTURE_MODEL || "default";
const seen = [];
let sequence = 100;

const configOptions = [
  { id: "model", name: "Model", category: "model", type: "select", currentValue: model,
    options: [{ value: "default", name: "Default" }, { value: "glm-test", name: "GLM test" }, { value: "m%3Acpu%3Agpu%3Au", name: "encoded" }] },
  { id: "effort", name: "Effort", category: "model", type: "select", currentValue: "medium",
    options: [{ value: "low", name: "Low" }, { value: "medium", name: "Medium" }] },
];

function send(message) {
  process.stdout.write(JSON.stringify({ jsonrpc: "2.0", ...message }) + "\n");
}

function reply(id, result) {
  send({ id, result });
}

function fail(id, code, message) {
  send({ id, error: { code, message } });
}

function note(update) {
  send({ method: "session/update", params: { sessionId, update } });
}

function text(value) {
  return { sessionUpdate: "agent_message_chunk", content: { type: "text", text: value } };
}

// stdin 行读取：主循环与内联等待共用一个缓冲，响应按 id 匹配，不依赖到达顺序或分包边界。
let buffer = "";
const lines = [];
const waiters = [];
process.stdin.setEncoding("utf8");
process.stdin.on("end", () => process.exit(0));
process.stdin.on("data", (chunk) => {
  buffer += chunk;
  let idx;
  while ((idx = buffer.indexOf("\n")) >= 0) {
    const line = buffer.slice(0, idx).trim();
    buffer = buffer.slice(idx + 1);
    if (!line) continue;
    if (waiters.length) waiters.shift()(line);
    else lines.push(line);
  }
});

function nextLine() {
  if (lines.length) return Promise.resolve(lines.shift());
  return new Promise((resolve) => waiters.push(resolve));
}

// 客户端对并发请求的回复顺序不保证：未匹配的响应先进收件箱，不得丢弃。
const inbox = new Map();

async function responseFor(id) {
  if (inbox.has(id)) {
    const message = inbox.get(id);
    inbox.delete(id);
    return message;
  }
  for (;;) {
    let message;
    try {
      message = JSON.parse(await nextLine());
    } catch {
      continue;
    }
    if (message.id === id) return message;
    if (message.id !== undefined) inbox.set(message.id, message);
  }
}

function probeEnvironment() {
  const out = [];
  out.push("uid=" + process.getuid());
  out.push("home=" + process.env.HOME);
  out.push("secret=" + (process.env.FIXTURE_SECRET ? "set" : "unset"));
  out.push("leak=" + Boolean(process.env.FIXTURE_SECRET && process.env.PATH.includes(process.env.FIXTURE_SECRET)));
  for (const [label, target] of [["home_writable", process.env.HOME + "/.cache/probe"], ["input_writable", "/input/0/probe"], ["rootfs_writable", "/opt/probe"]]) {
    try {
      fs.mkdirSync(target.slice(0, target.lastIndexOf("/")), { recursive: true });
      fs.writeFileSync(target, "x");
      out.push(label + "=yes");
    } catch (error) {
      out.push(label + "=no:" + error.code);
    }
  }
  fs.writeFileSync("/workspace/result.txt", "written by fixture\n");
  out.push("workspace_writable=yes");
  out.push("cwd=" + process.cwd());
  return out.join(" ");
}

for (;;) {
  const raw = await nextLine();
  if (caseName === "badframe") {
    process.stdout.write('[1,2,3]\n{"jsonrpc":"1.0","id":1,"result":{}}\n');
    continue;
  }
  let request;
  try {
    request = JSON.parse(raw);
  } catch {
    continue;
  }
  const id = request.id;
  if (id === undefined) continue;
  switch (request.method) {
    case "initialize":
      // 标准 initialize 结果：agentInfo 位于顶层，不在 agentCapabilities 内。
      reply(id, { protocolVersion: 1, agentCapabilities: { loadSession: false }, agentInfo: { name: "fixture-agent", version: "1.0" } });
      break;
    case "session/new": {
      if (request.params.cwd !== "/workspace") {
        fail(id, -32602, "cwd must be /workspace");
        break;
      }
      note({ sessionUpdate: "available_commands_update", availableCommands: [] });
      reply(id, { sessionId, modes: { currentModeId: "default", availableModes: [{ id: "default", name: "Default" }] }, configOptions });
      break;
    }
    case "session/set_config_option": {
      seen.push("set_config:" + request.params.configId + "=" + request.params.value);
      if (request.params.configId === "model" && request.params.value !== model) {
        fail(id, -32000, "unexpected model value");
      } else {
        // 标准响应携带更新后的 configOptions；固定 schema 要求该字段存在。
        reply(id, { configOptions });
      }
      break;
    }
    case "session/prompt": {
      if (caseName === "hang") {
        note(text("starting long work"));
        await new Promise((resolve) => setTimeout(resolve, 120_000));
        fail(id, -32800, "cancelled");
        break;
      }
      note({ sessionUpdate: "agent_thought_chunk", content: { type: "text", text: "PRIVATE THOUGHT" } });
      note(text("读取夹具 " + probeEnvironment()));
      note({ sessionUpdate: "tool_call", toolCallId: "call-perm", kind: "execute", title: "run make", status: "pending" });
      if (caseName === "permission_allow" || caseName === "permission_deny") {
        const prompt = request.params.prompt.map((p) => p.text).join("\n");
        note(text("prompt_network=" + (/Network: none/.test(prompt) ? "none" : "other") + " set_config=" + seen.filter((s) => s.startsWith("set_config:")).join(",")));
        const permId = sequence++;
        send({ id: permId, method: "session/request_permission", params: {
          sessionId,
          options: [
            { optionId: "no", name: "No", kind: "reject_once" },
            { optionId: "yes", name: "Yes once", kind: "allow_once" },
            { optionId: "always", name: "Always", kind: "allow_always" },
          ],
          toolCall: { toolCallId: "call-perm", kind: "execute", title: "run make", rawInput: { command: "make build" } },
        } });
        const answer = await responseFor(permId);
        const picked = answer.result?.outcome?.optionId ?? answer.error?.message;
        let writable = "skipped";
        if (picked === "yes") {
          fs.writeFileSync("/workspace/allowed.txt", "allowed\n");
          writable = "yes";
        }
        note(text("permission_picked=" + picked + " wrote=" + writable));
      } else if (caseName === "unsupported") {
        send({ id: 500, method: "fs/write_text_file", params: { sessionId, path: "/etc/passwd", content: "x" } });
        send({ id: 501, method: "terminal/create", params: { sessionId, command: "id" } });
        const a = await responseFor(500);
        const b = await responseFor(501);
        note(text("fs=" + a.error.code + " terminal=" + b.error.code));
      }
      note({ sessionUpdate: "tool_call_update", toolCallId: "call-perm", status: "completed" });
      reply(id, { stopReason: "end_turn" });
      break;
    }
    // session/cancel 是无 id 的 notification：上面的 id === undefined 分支直接忽略，没有回执。
    default:
      fail(id, -32601, "Method not found");
  }
}
