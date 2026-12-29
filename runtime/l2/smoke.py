#!/usr/bin/env python3
"""TEDA L2 运行镜像冒烟。

宿主 Python stdlib 作为 ACP 客户端，通过 `docker run -i` 的 stdio 驱动镜像内的官方入口。
只做 SQLite in-memory 检查和三个入口的 initialize / session/new 握手，不使用凭据，不发模型请求。
每个入口 20 秒硬上限；结束后显式 stop/remove 并确认无 teda-p2- 前缀残留。
"""
import json
import os
import queue
import re
import subprocess
import sys
import threading
import time

IMAGE = os.environ.get("TEDA_L2_IMAGE", "teda-l2:dev")
HARD_LIMIT = 20.0
PREFIX = "teda-p2-"
RESULT_PATH = os.path.join(os.path.dirname(os.path.abspath(__file__)), "smoke-result.json")

ENTRIES = [
    ("codex-acp", ["/opt/l2/node_modules/@agentclientprotocol/codex-acp/dist/index.js"]),
    ("claude-agent-acp", ["/opt/l2/node_modules/@agentclientprotocol/claude-agent-acp/dist/index.js"]),
    ("mcode-acp", ["/opt/l2/node_modules/@minimax-ai/code/cli.js", "acp"]),
]

# 不挂宿主 HOME、socket 或任何卷；唯一可写目录是合成的 /workspace tmpfs，另给 /tmp 作临时 HOME。
HARDENING = [
    "--network", "none",
    "--read-only",
    "--tmpfs", "/tmp:rw,nosuid,nodev,size=64m,mode=1777",
    "--tmpfs", "/workspace:rw,nosuid,nodev,size=64m,mode=1777",
    "--cap-drop", "ALL",
    "--security-opt", "no-new-privileges",
    "--pids-limit", "128",
    "--memory", "512m",
    "--cpus", "1",
    "--user", "node",
]

SQLITE_JS = """
const Database = require('/opt/l2/node_modules/better-sqlite3');
const db = new Database(':memory:');
db.exec('CREATE TABLE t (x INTEGER)');
db.prepare('INSERT INTO t VALUES (?)').run(42);
const row = db.prepare('SELECT count(*) AS n, max(x) AS x FROM t').get();
const binding = require('/opt/l2/node_modules/better-sqlite3/package.json').version;
if (row.n !== 1 || row.x !== 42) { throw new Error('sqlite in-memory mismatch'); }
console.log(JSON.stringify({sqlite: 'ok', rows: row.n, value: row.x, betterSqlite3: binding,
  node: process.version, abi: process.versions.modules, arch: process.arch, libc: process.report.getReport().header.glibcVersionRuntime}));
"""

AUTH_HINT = re.compile(r"auth|login|credential|unauthenticated|signed in|sign in", re.I)
PASS_VERDICTS = ("session_new_ok", "auth_required")


def sh(args, timeout=HARD_LIMIT):
    return subprocess.run(args, capture_output=True, text=True, timeout=timeout)


def teda_p2_containers(status=None):
    cmd = ["docker", "ps", "-a", "--filter", f"name=^{PREFIX}", "--format", "{{.Names}}\t{{.Status}}"]
    if status:
        cmd[4:4] = ["--filter", f"status={status}"]
    out = sh(cmd).stdout.split("\n")
    return [line for line in out if line.strip()]


def remove(name):
    sh(["docker", "rm", "-f", name])


class Agent:
    def __init__(self, name, args):
        self.name = PREFIX + name
        self.lines = queue.Queue()
        self.stderr = []
        self.non_json = 0
        self.started = time.monotonic()
        cmd = ["docker", "run", "--name", self.name, "-i", *HARDENING, IMAGE, *args]
        self.proc = subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                     stderr=subprocess.PIPE, text=True, bufsize=1)
        threading.Thread(target=self._pump_stdout, daemon=True).start()
        threading.Thread(target=self._pump_stderr, daemon=True).start()

    def _pump_stdout(self):
        try:
            for line in iter(self.proc.stdout.readline, ""):
                self.lines.put(line)
        finally:
            self.lines.put(None)

    def _pump_stderr(self):
        for line in self.proc.stderr:
            self.stderr.append(line)

    def send(self, msg):
        self.proc.stdin.write(json.dumps(msg) + "\n")
        self.proc.stdin.flush()

    def wait_response(self, msg_id, deadline):
        while True:
            left = deadline - time.monotonic()
            if left <= 0:
                raise TimeoutError(f"timeout waiting for id={msg_id}")
            try:
                line = self.lines.get(timeout=left)
            except queue.Empty:
                raise TimeoutError(f"timeout waiting for id={msg_id}")
            if line is None:
                raise EOFError("agent closed stdout before answering")
            text = line.strip()
            if not text.startswith("{"):
                self.non_json += 1
                continue
            try:
                msg = json.loads(text)
            except json.JSONDecodeError:
                self.non_json += 1
                continue
            if msg.get("id") == msg_id:
                return msg


def cleanup(agent, deadline):
    try:
        agent.proc.stdin.close()
    except Exception:
        pass
    exit_on_eof = False
    wait_s = max(0.5, min(4.0, deadline - time.monotonic() - 2.0))
    try:
        agent.proc.wait(timeout=wait_s)
        exit_on_eof = True
    except subprocess.TimeoutExpired:
        pass
    if agent.proc.poll() is None:
        sh(["docker", "stop", "-t", "1", agent.name])
        try:
            agent.proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            pass
    remove(agent.name)
    return {"exit_on_stdin_eof": exit_on_eof, "docker_run_exit_code": agent.proc.returncode,
            "removed": agent.name not in (line.split("\t")[0] for line in teda_p2_containers())}


def classify_error(err):
    msg = str(err.get("message", ""))
    return "auth_required" if AUTH_HINT.search(msg) else "handshake_failed"


def probe_entry(name, args):
    rec = {"entry": name, "argv": ["node", *args]}
    agent = Agent(name, args)
    deadline = agent.started + HARD_LIMIT
    verdict = "handshake_failed"
    try:
        agent.send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {
            "protocolVersion": 1,
            "clientCapabilities": {"fs": {"readTextFile": True, "writeTextFile": True}, "terminal": True}}})
        init = agent.wait_response(1, deadline)
        if "error" in init:
            rec["initialize_error"] = init["error"]
            verdict = "initialize_failed"
        else:
            result = init["result"]
            rec["initialize"] = {
                "protocolVersion": result.get("protocolVersion"),
                "agentCapabilities": sorted(result.get("agentCapabilities", {}).keys()),
                "authMethods": [m.get("name") for m in result.get("authMethods", [])],
            }
            agent.send({"jsonrpc": "2.0", "id": 2, "method": "session/new",
                        "params": {"cwd": "/workspace", "mcpServers": []}})
            new = agent.wait_response(2, deadline)
            rec["handshake_s"] = round(time.monotonic() - agent.started, 2)
            if "result" in new and new["result"].get("sessionId"):
                res = new["result"]
                rec["session_new"] = {"sessionId_present": True, "modes": res.get("modes"),
                                      "configOptions": [c.get("id") for c in res.get("configOptions", [])]}
                verdict = "session_new_ok"
            elif "error" in new:
                rec["session_new_error"] = new["error"]
                verdict = classify_error(new["error"])
            else:
                rec["session_new_raw"] = new
    except (TimeoutError, EOFError, BrokenPipeError, OSError, ValueError) as exc:
        rec["failure"] = f"{type(exc).__name__}: {exc}"
    rec["verdict"] = verdict
    rec["non_json_stdout_lines"] = agent.non_json
    rec["cleanup"] = cleanup(agent, deadline)
    rec["total_s"] = round(time.monotonic() - agent.started, 2)
    rec["stderr_tail"] = "".join(agent.stderr[-4:])[-700:]
    return rec


def probe_sqlite():
    name = PREFIX + "sqlite"
    started = time.monotonic()
    rec = {"check": "sqlite_in_memory"}
    try:
        proc = subprocess.run(["docker", "run", "--name", name, "-i", *HARDENING, IMAGE, "-e", SQLITE_JS],
                              capture_output=True, text=True, timeout=HARD_LIMIT)
        rc, out, err = proc.returncode, proc.stdout, proc.stderr
    except subprocess.TimeoutExpired as exc:
        rc, out, err = "timeout", exc.stdout or "", exc.stderr or ""
        if isinstance(out, bytes):
            out, err = out.decode(), err.decode()
    remove(name)
    payload = None
    for line in out.splitlines():
        if line.startswith("{"):
            try:
                payload = json.loads(line)
            except json.JSONDecodeError:
                pass
    rec.update({"exit_code": rc, "result": payload, "elapsed_s": round(time.monotonic() - started, 2),
                "stderr_tail": err[-500:],
                "removed": name not in (line.split("\t")[0] for line in teda_p2_containers())})
    rec["verdict"] = "sqlite_ok" if rc == 0 and payload and payload.get("sqlite") == "ok" else "sqlite_failed"
    return rec


def main():
    running = teda_p2_containers(status="running")
    if running:
        print(f"ABORT: 正在运行的 {PREFIX}* 容器属于其他进程，不接管: {running}", file=sys.stderr)
        return 2
    for line in teda_p2_containers():
        remove(line.split("\t")[0])

    report = {"image": IMAGE, "image_id": sh(["docker", "image", "inspect", IMAGE, "--format", "{{.Id}}"]).stdout.strip(),
              "hardening": HARDENING, "hard_limit_s": HARD_LIMIT, "started_at": time.strftime("%Y-%m-%dT%H:%M:%S%z")}
    sqlite = probe_sqlite()
    entries = [probe_entry(name, args) for name, args in ENTRIES]
    report["sqlite"] = sqlite
    report["entries"] = entries
    residue = teda_p2_containers()
    report["residue"] = residue
    ok = (sqlite["verdict"] == "sqlite_ok"
          and all(e["verdict"] in PASS_VERDICTS for e in entries)
          and not residue)
    report["ok"] = ok
    report["exit_code"] = 0 if ok else 1
    with open(RESULT_PATH, "w", encoding="utf-8") as fh:
        json.dump(report, fh, ensure_ascii=False, indent=2)

    print(f"image={report['image_id']}")
    print(f"sqlite {sqlite['verdict']} rc={sqlite['exit_code']} {sqlite.get('result') or sqlite.get('stderr_tail')}")
    for e in entries:
        detail = e.get("session_new_error") or e.get("initialize_error") or e.get("failure") or e.get("session_new")
        print(f"{e['entry']:<16} {e['verdict']:<17} handshake={e.get('handshake_s')}s total={e['total_s']}s "
              f"cleanup={e['cleanup']} detail={detail}")
    print(f"residue={residue} exit_code={report['exit_code']} result={RESULT_PATH}")
    return report["exit_code"]


if __name__ == "__main__":
    sys.exit(main())
