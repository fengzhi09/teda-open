#!/usr/bin/env python3
"""离线 ACP 夹具：按行读写 JSON-RPC，只实现 initialize、session/new、session/prompt、session/cancel。

不调用任何模型或网络。收到 prompt 后回一条 agent_message_chunk，内容是最后一行用户原句。
最后一行是 HOLD 的 prompt 只回一条部分回答并停在本轮，直到收到 session/cancel 才以 cancelled 结束。
启动时若设置 FAKE_MCODE_MARKER，则创建该空文件，供测试断言进程是否被启动过。
"""
import json
import os
import sys


def send(message):
    sys.stdout.write(json.dumps(message, ensure_ascii=False) + "\n")
    sys.stdout.flush()


marker = os.environ.get("FAKE_MCODE_MARKER")
if marker:
    open(marker, "a").close()

log_path = os.environ.get("FAKE_MCODE_LOG")

# pending 是停在本轮、等待 session/cancel 的 prompt 请求 id。
pending = None


def log(event):
    """把进程级事件记成一行：pid 与事件，供离线 PTY 自测核对启动次数。"""
    if log_path:
        with open(log_path, "a", encoding="utf-8") as handle:
            handle.write("%d %s\n" % (os.getpid(), event))


log("start")

for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    try:
        request = json.loads(line)
    except ValueError:
        continue
    method = request.get("method")
    request_id = request.get("id")
    if method is None:
        continue
    params = request.get("params") or {}
    if method == "initialize":
        log("initialize")
        result = {
            "protocolVersion": params.get("protocolVersion"),
            "agentCapabilities": {},
            "authMethods": [],
        }
    elif method == "session/new":
        session = "fake-session-%d" % os.getpid()  # 每个进程一个；跨轮相同才证明复用同一 session
        log("session " + session)
        result = {"sessionId": session}
    elif method == "session/prompt":
        blocks = [block for block in params.get("prompt") or [] if isinstance(block, dict)]
        text = "".join(block.get("text") or "" for block in blocks).rstrip()
        reply = "夹具已收到：" + text.splitlines()[-1] if text else "夹具收到空输入"
        log("prompt " + (text.splitlines()[-1] if text else ""))
        if text and text.splitlines()[-1] == "HOLD":
            pending = request_id
            send({
                "jsonrpc": "2.0",
                "method": "session/update",
                "params": {
                    "sessionId": params.get("sessionId"),
                    "update": {
                        "sessionUpdate": "agent_message_chunk",
                        "content": {"type": "text", "text": "夹具等待取消：" + text.splitlines()[-1]},
                    },
                },
            })
            continue
        send({
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {
                "sessionId": params.get("sessionId"),
                "update": {
                    "sessionUpdate": "agent_message_chunk",
                    "content": {"type": "text", "text": reply},
                },
            },
        })
        result = {"stopReason": "end_turn"}
    elif method == "session/cancel":
        log("cancel")
        if pending is not None:
            send({"jsonrpc": "2.0", "id": pending, "result": {"stopReason": "cancelled"}})
        continue
    else:
        send({"jsonrpc": "2.0", "id": request_id, "error": {"code": -32601, "message": "Method not found"}})
        continue
    send({"jsonrpc": "2.0", "id": request_id, "result": result})
