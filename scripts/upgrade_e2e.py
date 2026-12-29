#!/usr/bin/env python3
"""TEDA T64 Linux 离线升级、只读核对与本地回退演练。

只用 Python 标准库、调用方给定的两个版本四程序（teda、teda-backend、teda-model、
teda-mcp）和隔离临时目录。全部 HOME/XDG/配置/会话落在本次临时目录，服务只监听
127.0.0.1 动态端口，PATH 指向空目录，不读取真实账号、不联网、不启动用户工程。
不安装、不替换、不保留历史程序；只在临时副本上演练，V1 前不上用户机。

用法：
    python3 scripts/upgrade_e2e.py \
        --old-bin /path/to/old/bin \
        --new-bin ./bin

退出码 0 仅表示全部检查通过；详细日志和结果写入临时目录，失败时保留并打印路径。
"""
from __future__ import annotations

import argparse
import ctypes
import fcntl
import hashlib
import json
import os
import pathlib
import pty
import re
import select
import shutil
import signal
import socket
import stat
import struct
import subprocess
import sys
import tempfile
import termios
import threading
import time
import urllib.error
import urllib.request

BIN_NAMES = ("teda", "teda-backend", "teda-model", "teda-mcp")
ANSI_RE = re.compile(r"\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07]*\x07|\x1b[()][A-Z0-9]")
EVENT_BUDGET_RE = re.compile(r"(?m)^event_budget:\s*(\d+)\s*$")


def require(value, message):
    if not value:
        raise AssertionError(message)


def private_mkdir(path: pathlib.Path):
    """按 0700 创建目录，显式 chmod 抵消调用方 umask，不放宽配置保护。"""
    path.mkdir(parents=True, exist_ok=True)
    path.chmod(0o700)


def sha256_bytes(data: bytes) -> str:
    return "sha256:" + hashlib.sha256(data).hexdigest()


def sha256_file(path: pathlib.Path) -> str:
    digest = hashlib.sha256()
    with open(path, "rb") as handle:
        for chunk in iter(lambda: handle.read(1024 * 1024), b""):
            digest.update(chunk)
    return "sha256:" + digest.hexdigest()


def tree_manifest(root: pathlib.Path) -> dict:
    root = pathlib.Path(root)
    out = {}
    for path in sorted(root.rglob("*")):
        rel = path.relative_to(root).as_posix()
        mode = oct(stat.S_IMODE(path.lstat().st_mode))
        if path.is_symlink():
            out[rel] = "symlink:" + os.readlink(path)
        elif path.is_dir():
            out[rel] = "dir:" + mode
        elif path.is_file():
            out[rel] = mode + ":" + sha256_file(path)
        else:
            out[rel] = "other:" + mode
    return out


def manifest_digest(manifest: dict) -> str:
    payload = "\n".join(f"{key}\0{value}" for key, value in sorted(manifest.items()))
    return sha256_bytes(payload.encode())


def manifest_diff(old: dict, new: dict) -> str:
    changed = []
    for key in sorted(set(old) | set(new)):
        if old.get(key) != new.get(key):
            changed.append(f"{key}: {old.get(key)!r} -> {new.get(key)!r}")
    return "; ".join(changed[:8]) or "无差异"


def clean_terminal(raw: bytes) -> str:
    return ANSI_RE.sub("", raw.decode("utf-8", "replace"))


def adopt_detached_children():
    # PR_SET_CHILD_SUBREAPER assigns orphaned descendants to this harness
    # even when their parent created a new session with setsid().
    require(sys.platform == "linux", "此演练需要 Linux 以核对并回收独立执行所有者")
    libc = ctypes.CDLL(None, use_errno=True)
    pr_set_child_subreaper = 36
    if libc.prctl(pr_set_child_subreaper, 1, 0, 0, 0) != 0:
        raise OSError(ctypes.get_errno(), "无法启用子进程归属追踪")


def child_pids():
    data = pathlib.Path(f"/proc/self/task/{os.getpid()}/children").read_text(encoding="ascii")
    return [int(pid) for pid in data.split()]


def wait_child(pid, timeout):
    """Wait for an owned child to exit; a running child retains its PID."""
    until = time.monotonic() + timeout
    while True:
        try:
            if os.waitpid(pid, os.WNOHANG)[0] == pid:
                return True
        except ChildProcessError:
            return True
        delay = until - time.monotonic()
        if delay <= 0:
            return False
        time.sleep(min(0.05, delay))


class Harness:
    def __init__(self, args):
        self.args = args
        self.old_bin = pathlib.Path(args.old_bin).resolve()
        self.new_bin = pathlib.Path(args.new_bin).resolve()
        self.timeout = args.timeout
        self.deadline = time.monotonic() + args.overall_timeout
        self.temp = pathlib.Path(tempfile.mkdtemp(prefix="teda-upgrade-e2e-"))
        os.chmod(self.temp, 0o700)
        self.logs_dir = self.temp / "logs"
        self.workspace = self.temp / "workspace"
        self.empty_bin = self.temp / "empty-bin"
        self.user_corpus = self.temp / "user-corpus"
        self.tmp_dir = self.temp / "tmp"
        for path in (self.logs_dir, self.workspace, self.empty_bin, self.user_corpus, self.tmp_dir):
            path.mkdir(parents=True, exist_ok=True)
        self.old_base = self.temp / "old-base"
        self.new_base = self.temp / "new-base"
        self.old_demo = self.temp / "old-demo"
        self.new_demo = self.temp / "new-demo"
        self.processes = []
        self.servers = {}
        self.stopped_owners = 0
        self.pty_procs = []
        self.captured = []
        self.secrets = set()
        self.cases = []
        self.facts = {}
        self.old_manifest = None
        self.new_manifest = None
        self.old_demo_manifest = None
        self.new_demo_manifest = None
        self.old_demo_notes_manifest = None
        self.new_demo_notes_manifest = None
        self.old_config_digest = None
        self.new_config_digest = None
        self.binary_digests = {}
        self.user_manifest = None
        self._write_user_corpus()

    def _write_user_corpus(self):
        (self.user_corpus / "project").mkdir()
        (self.user_corpus / "project" / "main.js").write_text(
            'console.log("synthetic user original");\n', encoding="utf-8")
        (self.user_corpus / "notes.txt").write_text(
            "合成用户原件，仅用于摘要核对，不作为工程启动。\n", encoding="utf-8")
        self.user_manifest = tree_manifest(self.user_corpus)

    def remaining(self, timeout):
        left = self.deadline - time.monotonic()
        if left <= 0:
            raise AssertionError("整体演练超时")
        return max(0.1, min(timeout, left))

    def redact(self, text):
        for token in self.secrets:
            text = text.replace(token, "<redacted-token>")
        return text

    def redact_obj(self, value):
        if isinstance(value, str):
            return self.redact(value)
        if isinstance(value, list):
            return [self.redact_obj(item) for item in value]
        if isinstance(value, dict):
            return {key: self.redact_obj(item) for key, item in value.items()}
        return value

    def tail(self, text, limit=600):
        text = self.redact(str(text)).strip()
        return text[-limit:] if len(text) > limit else text

    def save_manifest(self, name, manifest):
        path = self.logs_dir / (name + ".manifest.json")
        path.write_text(json.dumps(manifest, ensure_ascii=False, indent=2, sort_keys=True) + "\n",
                        encoding="utf-8")

    def scan_text(self, text, label):
        self.captured.append(text)
        for token in self.secrets:
            if token in text:
                raise AssertionError(f"{label} 的输出含令牌")

    def case(self, name, action):
        try:
            detail = action()
            result = {"name": name, "pass": True,
                      "detail": self.redact(detail if isinstance(detail, str) else "通过")}
        except Exception as exc:  # noqa: BLE001 - 演练逐项记录
            result = {"name": name, "pass": False, "detail": self.redact(str(exc))}
        self.cases.append(result)
        print(json.dumps(result, ensure_ascii=False), flush=True)

    def env_for(self, home: pathlib.Path, xdg: pathlib.Path):
        home.mkdir(parents=True, exist_ok=True)
        xdg.mkdir(parents=True, exist_ok=True)
        for name in ("config", "data", "cache", "state"):
            (xdg / name).mkdir(parents=True, exist_ok=True)
        env = {
            "PATH": str(self.empty_bin),
            "HOME": str(home),
            "XDG_CONFIG_HOME": str(xdg / "config"),
            "XDG_DATA_HOME": str(xdg / "data"),
            "XDG_CACHE_HOME": str(xdg / "cache"),
            "XDG_STATE_HOME": str(xdg / "state"),
            "CODEX_HOME": str(home / ".codex"),
            "TMPDIR": str(self.tmp_dir),
            "LANG": "C.UTF-8",
            "LC_ALL": "C.UTF-8",
            "TERM": "xterm-256color",
            "TZ": "UTC",
        }
        (home / ".codex").mkdir(parents=True, exist_ok=True)
        return env

    def stop_process(self, proc):
        if proc.poll() is None:
            try:
                os.killpg(proc.pid, signal.SIGTERM)
            except (ProcessLookupError, PermissionError):
                pass
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                pass
        if proc.poll() is None:
            try:
                os.killpg(proc.pid, signal.SIGKILL)
            except (ProcessLookupError, PermissionError):
                pass
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                pass
        if proc in self.servers and proc.returncode is not None:
            self.stop_execution_owners(self.servers[proc])

    def stop_execution_owners(self, relay_argv):
        # Once the relay is reaped, detached owners are direct children.
        # Compare exact launch arguments, executable identity and cwd before
        # signaling. A copied/stale discovery file has no bearing on ownership.
        for pid in child_pids():
            proc_dir = pathlib.Path("/proc") / str(pid)
            try:
                args = (proc_dir / "cmdline").read_bytes().split(b"\0")[:-1]
                address = args[-1] if args else b""
                matches = (
                    args[1:-2] == [os.fsencode(arg) for arg in relay_argv[1:]]
                    and args[-2:-1] == [b"--execution-owner-address"]
                    and re.fullmatch(rb"127\.0\.0\.1:[1-9][0-9]*", address)
                    and os.path.samefile(proc_dir / "exe", relay_argv[0])
                    and os.path.samefile(proc_dir / "cwd", self.workspace)
                )
            except FileNotFoundError:
                continue
            if not matches or wait_child(pid, 0):
                continue
            # SIGTERM uses the owner's normal shutdown path, including for a
            # build without stop-owner or before discovery has been published.
            try:
                os.kill(pid, signal.SIGTERM)
                if not wait_child(pid, 5):
                    os.kill(pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            require(wait_child(pid, 5), f"本次执行所有者 {pid} 未确认退出")
            self.stopped_owners += 1

    def stable_manifest(self, base):
        last = None
        end = time.monotonic() + 5
        while time.monotonic() < end:
            current = tree_manifest(base)
            if current == last:
                return current
            last = current
            time.sleep(0.4)
        return last

    def run_cmd(self, argv, env, cwd, name, check=True):
        log_path = self.logs_dir / (name + ".log")
        log = open(log_path, "w", encoding="utf-8", buffering=1)
        output = ""
        try:
            proc = subprocess.Popen(
                [str(x) for x in argv], cwd=str(cwd), env=env,
                stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                text=True, start_new_session=True)
            self.processes.append(proc)
            try:
                output, _ = proc.communicate(timeout=self.remaining(self.timeout))
            except subprocess.TimeoutExpired:
                self.stop_process(proc)
                output, _ = proc.communicate(timeout=5)
                raise AssertionError(f"{name} 超时，日志：{log_path}；尾部：{self.tail(output)}")
            finally:
                self.stop_process(proc)
                log.write(output or "")
        finally:
            log.close()
        output = output or ""
        self.scan_text(output, name)
        if check and proc.returncode != 0:
            raise AssertionError(f"{name} 退出码 {proc.returncode}；尾部：{self.tail(output)}")
        return proc.returncode, output

    def _read_line(self, proc, timeout):
        result = []

        def reader():
            try:
                result.append(proc.stdout.readline())
            except Exception:  # noqa: BLE001
                result.append("")

        thread = threading.Thread(target=reader, daemon=True)
        thread.start()
        thread.join(self.remaining(timeout))
        return result[0] if result else None

    def launch_server(self, bin_dir, config_path, home, xdg, name):
        log_path = self.logs_dir / (name + ".stderr.log")
        config_path = config_path.resolve()
        require(config_path.is_relative_to(self.temp.resolve()), "后台配置必须在本次临时目录中")
        argv = [str(bin_dir / "teda-backend"), "serve", "--config", str(config_path),
                "--listen", "127.0.0.1:0"]
        with log_path.open("w", encoding="utf-8", buffering=1) as log:
            proc = subprocess.Popen(
                argv, cwd=str(self.workspace), env=self.env_for(home, xdg),
                stdout=subprocess.PIPE, stderr=log, text=True, start_new_session=True)
        self.processes.append(proc)
        self.servers[proc] = argv
        return proc, log_path

    def start_server(self, bin_dir, config_path, home, xdg, name):
        proc, log_path = self.launch_server(bin_dir, config_path, home, xdg, name)
        line = self._read_line(proc, self.timeout)
        if not line:
            self.stop_process(proc)
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                pass
            err = log_path.read_text(encoding="utf-8", errors="replace")
            raise AssertionError(f"{name} 未输出 readiness；尾部：{self.tail(err)}")
        self.scan_text(line, name + ".readiness")
        try:
            ready = json.loads(line)
            address = ready.get("address", "")
            match = re.fullmatch(r"127\.0\.0\.1:(\d+)", address)
            require(match is not None, f"{name} 未监听回环动态地址：{address}")
            port = int(match.group(1))
            require(port != 0 and port != 8787, f"{name} 使用了默认或零端口：{port}")
            require(ready.get("http_url", "").startswith(f"http://{address}/"), f"{name} HTTP 地址异常")
        except Exception:
            self.stop_process(proc)
            raise
        return proc, ready

    def start_server_expect_failure(self, bin_dir, config_path, home, xdg, name):
        proc, log_path = self.launch_server(bin_dir, config_path, home, xdg, name)
        try:
            line = self._read_line(proc, self.timeout)
            require(not line, f"{name} 对不兼容目录启动了写服务并输出 readiness：{self.tail(line or '')}")
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired as exc:
                raise AssertionError(f"{name} 未在期限内拒绝退出") from exc
        finally:
            self.stop_process(proc)
        err = log_path.read_text(encoding="utf-8", errors="replace")
        self.scan_text(err, name + ".stderr")
        return proc.returncode, err

    def assert_port_closed(self, address):
        host, port = address.rsplit(":", 1)
        try:
            with socket.create_connection((host, int(port)), timeout=1):
                raise AssertionError(f"服务停止后 {address} 仍在监听")
        except (ConnectionRefusedError, ConnectionResetError, TimeoutError, OSError):
            pass

    def read_connection(self, base):
        path = base / "connection.json"
        require(stat.S_IMODE(path.stat().st_mode) == 0o600, "连接文件权限不是 0600")
        conn = json.loads(path.read_text(encoding="utf-8"))
        token = conn.get("token", "")
        require(len(token) >= 12, "连接文件缺少可用令牌")
        self.secrets.add(token)
        require(conn.get("url", "").startswith("http://127.0.0.1:"), "连接地址不是回环")
        return conn

    def http_caps(self, ready, token):
        payload = json.dumps({
            "func_name": "ui.capabilities.get",
            "func_auth": token,
            "func_args": {"api_version": "1", "request_id": "t64-upgrade-e2e"},
        }).encode()
        request = urllib.request.Request(
            ready["http_url"], data=payload,
            headers={"Content-Type": "application/json"})
        try:
            with urllib.request.urlopen(request, timeout=5) as response:
                body = response.read()
        except urllib.error.HTTPError as exc:
            raise AssertionError(f"capabilities HTTP {exc.code}") from exc
        obj = json.loads(body)
        require(obj.get("api_version") == "1", "capabilities api_version 异常")
        require(obj.get("instance_id"), "capabilities instance_id 缺失")
        require(obj.get("request_id") == "t64-upgrade-e2e", "capabilities request_id 异常")
        return obj

    def client_pty(self, binary, connection_path, home, xdg, name, markers):
        env = self.env_for(home, xdg)
        pid, fd = pty.fork()
        if pid == 0:  # pragma: no cover - 子进程
            try:
                fcntl.ioctl(0, termios.TIOCSWINSZ, struct.pack("HHHH", 50, 200, 0, 0))
                os.chdir(str(self.workspace))
                os.execve(str(binary), ["teda", "--backend-config", str(connection_path)], env)
            except BaseException:
                os._exit(127)
        self.pty_procs.append((pid, fd))
        raw = bytearray()

        def pump(seconds):
            end = time.monotonic() + seconds
            while time.monotonic() < end:
                ready, _, _ = select.select([fd], [], [], 0.1)
                if not ready:
                    continue
                try:
                    chunk = os.read(fd, 65536)
                except OSError:
                    return
                if not chunk:
                    return
                raw.extend(chunk)

        try:
            pump(2.0)
            os.write(fd, b"L@task\r")
            pump(4.0)
            try:
                os.write(fd, b"\x03")
            except OSError:
                pass
            pump(0.4)
        finally:
            self.stop_pty(pid, fd)
        text = clean_terminal(bytes(raw))
        terminal_path = self.logs_dir / (name + ".terminal.txt")
        terminal_path.write_text(self.redact(text), encoding="utf-8")
        self.scan_text(text, name)
        require(all(marker in text for marker in markers),
                f"{name} 未呈现同版客户端交互标记 {markers}；尾部：{self.tail(text)}")
        return text

    def stop_pty(self, pid, fd):
        if (pid, fd) not in self.pty_procs:
            return
        try:
            os.close(fd)
        except OSError:
            pass
        for sig in (signal.SIGTERM, signal.SIGKILL):
            if wait_child(pid, 0):
                break
            try:
                os.killpg(pid, sig)
            except ProcessLookupError:
                pass
            if wait_child(pid, 2):
                break
        self.pty_procs.remove((pid, fd))

    def init_base(self, bin_dir, base, demo, home, xdg, name):
        private_mkdir(base)
        demo.mkdir(parents=True)
        argv = [str(bin_dir / "teda-backend"), "init", "--base", str(base),
                "--demo", str(demo), "--profile", "mcode"]
        registration = self.args.boxlite_registration
        if registration is not None:
            argv += ["--isolation", "boxlite", "--boxlite-registration", str(registration.resolve())]
        else:
            argv += ["--isolation", "docker"]
        _, output = self.run_cmd(argv, self.env_for(home, xdg), self.workspace, name)
        try:
            result = json.loads(output.strip().splitlines()[-1])
        except ValueError as exc:
            raise AssertionError(f"{name} 输出不是 JSON：{self.tail(output)}") from exc
        config = base / "config.yaml"
        require(result.get("ConfigPath") == str(config), f"{name} 配置路径异常")
        require(config.is_file(), f"{name} 未生成配置")
        require(stat.S_IMODE(config.stat().st_mode) == 0o600, f"{name} 配置权限不是 0600")
        require(stat.S_IMODE(base.stat().st_mode) == 0o700, f"{name} 基目录权限不是 0700")
        return config

    def run(self):
        self.case("four_binaries_and_digests", self.check_binaries)
        self.case("auxiliary_programs_readonly", self.auxiliary_programs)
        self.case("fresh_new_install_and_start", self.fresh_new_install)
        self.case("new_same_version_client_server", self.new_client_server)
        self.case("old_synthetic_state_and_client", self.old_synthetic_state)
        self.case("new_readonly_check_old_original", self.new_readonly_old)
        self.case("new_compat_old_copy", self.new_compat_old_copy)
        self.case("incompatible_state_refused", self.incompatible_state)
        self.case("incompatible_config_refused", self.incompatible_config)
        self.case("event_budget_visibility_and_no_rewrite", self.event_budget_visibility)
        self.case("rollback_old_copy_usable", self.rollback_old_copy)

    def check_binaries(self):
        for label, bindir in (("old", self.old_bin), ("new", self.new_bin)):
            for name in BIN_NAMES:
                path = bindir / name
                require(path.is_file() and os.access(path, os.X_OK), f"{label}/{name} 不存在或不可执行")
                self.binary_digests[(label, name)] = sha256_file(path)
        self.facts["binary_digests"] = {
            f"{label}/{name}": self.binary_digests[(label, name)]
            for label, bindir in (("old", self.old_bin), ("new", self.new_bin))
            for name in BIN_NAMES
        }
        self.facts["old_version"] = self.read_version(self.old_bin, "old-version")
        self.facts["new_version"] = self.read_version(self.new_bin, "new-version")
        for program in ("teda", "teda-backend"):
            require(self.binary_digests[("old", program)] != self.binary_digests[("new", program)],
                    f"旧版与新版 {program} 的摘要相同，无法验证升级")
        self.facts["isolation_profile"] = ("registered_boxlite" if self.args.boxlite_registration
                                           else "offline_docker_config_only")
        self.facts["rehearsal_only"] = "no_install_no_retention"
        return f"old={self.facts['old_version']} new={self.facts['new_version']}"

    def auxiliary_programs(self):
        for label, bindir in (("old", self.old_bin), ("new", self.new_bin)):
            env = self.env_for(self.temp / (label + "-aux-home"),
                               self.temp / (label + "-aux-xdg"))
            rc, output = self.run_cmd([str(bindir / "teda-model"), "status"], env,
                                      self.workspace, label + "-model-status", check=False)
            require(rc == 0, f"{label}/teda-model status 退出码 {rc}；尾部：{self.tail(output)}")
            require("状态:" in output and "installed=false" in output,
                    f"{label}/teda-model status 未报告隔离状态；尾部：{self.tail(output)}")
            rc, output = self.run_cmd([str(bindir / "teda-mcp"), "serve", "--help"], env,
                                      self.workspace, label + "-mcp-help", check=False)
            require(rc == 0, f"{label}/teda-mcp serve --help 退出码 {rc}；尾部：{self.tail(output)}")
            require("Usage of teda-mcp serve" in output,
                    f"{label}/teda-mcp 未输出 serve 用法；尾部：{self.tail(output)}")
        return "两版 teda-model status 与 teda-mcp serve --help 均在隔离目录只读执行"

    def read_version(self, bindir, name):
        _, output = self.run_cmd([str(bindir / "teda"), "--version"],
                                 self.env_for(self.temp / (name + "-home"), self.temp / (name + "-xdg")),
                                 self.workspace, name)
        return output.strip().splitlines()[-1]

    def fresh_new_install(self):
        config = self.init_base(self.new_bin, self.new_base, self.new_demo,
                                self.temp / "new-install-home", self.temp / "new-install-xdg",
                                "new-init")
        text = config.read_text(encoding="utf-8")
        match = EVENT_BUDGET_RE.search(text)
        require(match is None or int(match.group(1)) == 0,
                "新工程配置不得自动写入 event_budget: 2000")
        self.new_config_digest = sha256_file(config)
        self.facts["new_config_event_budget"] = 0
        self.facts["new_config_has_event_budget"] = match is not None
        self.new_demo_manifest = tree_manifest(self.new_demo)
        self.new_demo_notes_manifest = tree_manifest(
            self.new_demo.with_name(self.new_demo.name + "-notes"))
        return f"新工程配置默认无次数上限，摘要 {self.new_config_digest[:19]}"

    def new_client_server(self):
        home = self.temp / "new-server-home"
        xdg = self.temp / "new-server-xdg"
        proc, ready = self.start_server(self.new_bin, self.new_base / "config.yaml", home, xdg,
                                        "new-server")
        try:
            conn = self.read_connection(self.new_base)
            caps = self.http_caps(ready, conn["token"])
            tasks = caps.get("tasks") or {}
            require(tasks.get("event_budget") == 0, f"新工程 capabilities event_budget={tasks.get('event_budget')}，应为 0")
            require(caps.get("workspace_label") == self.new_demo.name,
                    f"新工程 workspace_label={caps.get('workspace_label')!r}，应为 {self.new_demo.name!r}")
            self.facts["new_caps_event_budget"] = tasks.get("event_budget")
            self.client_pty(self.new_bin / "teda", self.new_base / "connection.json",
                            self.temp / "new-client-home", self.temp / "new-client-xdg",
                            "new-client", ["执行可用", "模式 persistent", "持久目标 0 个"])
        finally:
            self.stop_process(proc)
        self.assert_port_closed(ready["address"])
        require(sha256_file(self.new_base / "config.yaml") == self.new_config_digest,
                "新版后台启动改写了新工程配置")
        self.new_manifest = self.stable_manifest(self.new_base)
        self.save_manifest("new-base", self.new_manifest)
        self.facts["new_state_schema_version"] = self.read_state_schema(self.new_base)
        return "新版后台动态回环启动，同版客户端完成握手与目标面板读取"

    def old_synthetic_state(self):
        config = self.init_base(self.old_bin, self.old_base, self.old_demo,
                                self.temp / "old-install-home", self.temp / "old-install-xdg",
                                "old-init")
        text = config.read_text(encoding="utf-8")
        match = EVENT_BUDGET_RE.search(text)
        default_budget = int(match.group(1)) if match else 0
        self.facts["old_init_event_budget"] = default_budget
        self.facts["old_init_has_event_budget"] = match is not None
        if self.args.old_event_budget == "legacy-auto":
            require(match is not None and default_budget == 2000,
                    "旧版 init 未自动写入 event_budget: 2000")
            source = "legacy_init_default"
        else:
            require(default_budget == 0, "旧版 init 的 event_budget 应为 0")
            fixture = (EVENT_BUDGET_RE.sub("event_budget: 2000", text, count=1) if match
                       else text + "event_budget: 2000\n")
            config.write_text(fixture, encoding="utf-8")
            source = "explicit_test_input"
        self.facts["old_config_event_budget_source"] = source
        self.old_config_digest = sha256_file(config)
        self.facts["old_config_event_budget"] = 2000
        self.facts["old_config_has_event_budget"] = True
        self.old_demo_manifest = tree_manifest(self.old_demo)
        self.old_demo_notes_manifest = tree_manifest(
            self.old_demo.with_name(self.old_demo.name + "-notes"))
        home = self.temp / "old-server-home"
        xdg = self.temp / "old-server-xdg"
        proc, ready = self.start_server(self.old_bin, self.old_base / "config.yaml", home, xdg,
                                        "old-server")
        try:
            conn = self.read_connection(self.old_base)
            caps = self.http_caps(ready, conn["token"])
            tasks = caps.get("tasks") or {}
            require(tasks.get("event_budget") == 2000, "旧版 capabilities 未报告 event_budget 2000")
            require(caps.get("workspace_label") == self.old_demo.name,
                    f"旧版 workspace_label={caps.get('workspace_label')!r}，应为 {self.old_demo.name!r}")
            self.facts["old_caps_event_budget"] = tasks.get("event_budget")
            self.client_pty(self.old_bin / "teda", self.old_base / "connection.json",
                            self.temp / "old-client-home", self.temp / "old-client-xdg",
                            "old-client", ["执行可用", "模式 persistent", "持久目标 0 个"])
        finally:
            self.stop_process(proc)
        self.assert_port_closed(ready["address"])
        require(sha256_file(self.old_base / "config.yaml") == self.old_config_digest,
                "旧版后台启动改写了旧配置")
        self.old_manifest = self.stable_manifest(self.old_base)
        self.save_manifest("old-base", self.old_manifest)
        self.facts["old_state_schema_version"] = self.read_state_schema(self.old_base)
        return f"旧版合成状态已生成并经旧版客户端读取，配置 event_budget=2000，来源 {source}"

    def read_state_schema(self, base):
        path = base / "runtime" / "state.json"
        require(path.is_file(), f"{base} 缺少 runtime/state.json")
        state = json.loads(path.read_text(encoding="utf-8"))
        require(state.get("schema_version") == 1, f"{base} state schema_version={state.get('schema_version')}，应为 1")
        return state.get("schema_version")

    def new_readonly_old(self):
        home = self.temp / "readonly-home"
        xdg = self.temp / "readonly-xdg"
        argv = [str(self.new_bin / "teda-backend"), "preflight",
                "--config", str(self.old_base / "config.yaml")]
        rc, output = self.run_cmd(argv, self.env_for(home, xdg), self.workspace,
                                  "new-preflight-old", check=False)
        require(rc == 0, f"新版本只读 preflight 拒绝旧配置；尾部：{self.tail(output)}")
        try:
            report = json.loads(output.strip().splitlines()[-1])
        except ValueError as exc:
            raise AssertionError(f"preflight 输出不是 JSON：{self.tail(output)}") from exc
        require(report.get("config_path") == str(self.old_base / "config.yaml"), "preflight 配置路径异常")
        current = self.stable_manifest(self.old_base)
        require(current == self.old_manifest,
                "新版本只读核对改动了旧状态原件：" + manifest_diff(self.old_manifest, current))
        self.facts["new_readonly_old_config"] = "accepted"
        self.facts["old_config_unchanged_by_new_readonly"] = True
        return "新版本 preflight 只读接受旧配置，旧状态原件摘要不变"

    def new_compat_old_copy(self):
        compat = self.temp / "old-compat"
        shutil.copytree(self.old_base, compat)
        home = self.temp / "compat-home"
        xdg = self.temp / "compat-xdg"
        proc, ready = self.start_server(self.new_bin, compat / "config.yaml", home, xdg,
                                        "new-on-old-copy")
        try:
            conn = self.read_connection(compat)
            caps = self.http_caps(ready, conn["token"])
            tasks = caps.get("tasks") or {}
            require(tasks.get("event_budget") == 2000, "新版本读取旧副本未保留 event_budget 2000")
            self.facts["new_on_old_copy_caps_event_budget"] = tasks.get("event_budget")
        finally:
            self.stop_process(proc)
        self.assert_port_closed(ready["address"])
        require(sha256_file(compat / "config.yaml") == self.old_config_digest,
                "新版本在旧副本上改写了旧配置")
        self.facts["new_on_old_copy_state_schema_version"] = self.read_state_schema(compat)
        self.facts["old_config_unchanged_on_new_copy"] = True
        return "新版本在旧状态副本上启动并保留 event_budget: 2000，配置字节未改写"

    def incompatible_state(self):
        bad = self.temp / "incompat-state"
        shutil.copytree(self.old_base, bad)
        state_path = bad / "runtime" / "state.json"
        state = json.loads(state_path.read_text(encoding="utf-8"))
        state["schema_version"] = 999
        state_path.write_text(json.dumps(state, separators=(",", ":")), encoding="utf-8")
        conn_before = (bad / "connection.json").read_bytes()
        manifest_before = tree_manifest(bad)
        rc, err = self.start_server_expect_failure(
            self.new_bin, bad / "config.yaml", self.temp / "incompat-state-home",
            self.temp / "incompat-state-xdg", "new-on-incompat-state")
        require(rc != 0, "新版本对 schema_version=999 的目录返回 0")
        require(("schema" in err.lower()) or ("版本" in err),
                f"不兼容状态拒绝原因不可解释：{self.tail(err)}")
        require((bad / "connection.json").read_bytes() == conn_before,
                "不兼容状态启动改写了连接文件")
        current = tree_manifest(bad)
        require(current == manifest_before,
                "不兼容状态启动产生了写入：" + manifest_diff(manifest_before, current))
        self.facts["incompatible_state_refusal"] = "schema_version=999 rejected before readiness"
        return "新版本对不兼容状态在 readiness 前拒绝，未更新连接文件"

    def incompatible_config(self):
        bad = self.temp / "incompat-config"
        shutil.copytree(self.old_base, bad)
        config = bad / "config.yaml"
        text = config.read_text(encoding="utf-8")
        require("version: 1" in text, "旧配置缺少 version: 1")
        config.write_text(text.replace("version: 1", "version: 999", 1), encoding="utf-8")
        manifest_before = tree_manifest(bad)
        argv = [str(self.new_bin / "teda-backend"), "preflight", "--config", str(config)]
        rc, output = self.run_cmd(argv, self.env_for(self.temp / "incompat-config-home",
                                                     self.temp / "incompat-config-xdg"),
                                  self.workspace, "new-preflight-incompat-config", check=False)
        require(rc != 0, "新版本对 version=999 配置返回 0")
        require(("version" in output.lower()) or ("版本" in output),
                f"不兼容配置拒绝原因不可解释：{self.tail(output)}")
        current = tree_manifest(bad)
        require(current == manifest_before,
                "不兼容配置 preflight 产生了写入：" + manifest_diff(manifest_before, current))
        self.facts["incompatible_config_refusal"] = "version=999 rejected by preflight"
        return "新版本 preflight 明确拒绝 version=999 配置"

    def event_budget_visibility(self):
        old_text = (self.old_base / "config.yaml").read_text(encoding="utf-8")
        new_text = (self.new_base / "config.yaml").read_text(encoding="utf-8")
        old_match = EVENT_BUDGET_RE.search(old_text)
        require(old_match is not None and int(old_match.group(1)) == 2000,
                "旧配置基准不是 event_budget: 2000")
        new_match = EVENT_BUDGET_RE.search(new_text)
        require(new_match is None or int(new_match.group(1)) == 0,
                "新工程配置自动带入了 event_budget: 2000")

        user_base = self.temp / "user-set-base"
        shutil.copytree(self.new_base, user_base)
        user_config = user_base / "config.yaml"
        user_text = user_config.read_text(encoding="utf-8")
        if EVENT_BUDGET_RE.search(user_text):
            user_text = EVENT_BUDGET_RE.sub("event_budget: 2000", user_text, count=1)
        else:
            user_text += "event_budget: 2000\n"
        user_config.write_text(user_text, encoding="utf-8")
        user_digest = sha256_file(user_config)
        home = self.temp / "user-set-home"
        xdg = self.temp / "user-set-xdg"
        proc, ready = self.start_server(self.new_bin, user_config, home, xdg, "new-on-user-set")
        try:
            conn = self.read_connection(user_base)
            caps = self.http_caps(ready, conn["token"])
            tasks = caps.get("tasks") or {}
            require(tasks.get("event_budget") == 2000,
                    "新版本未保留用户手设 event_budget: 2000")
            self.facts["user_set_caps_event_budget"] = tasks.get("event_budget")
        finally:
            self.stop_process(proc)
        self.assert_port_closed(ready["address"])
        require(sha256_file(user_config) == user_digest, "新版本改写了用户手设 event_budget 文件")
        self.facts["old_and_user_set_same_value"] = True
        self.facts["user_set_config_unchanged"] = True
        self.facts["migration_choice"] = "preserve_verbatim_no_inference"
        return ("旧配置与新版手设配置都呈现 event_budget=2000，且文件字节未改写；"
                "仅凭值=2000 不能判断来源，脚本不做推断或迁移改写")

    def rollback_old_copy(self):
        rollback = self.temp / "rollback-base"
        shutil.copytree(self.old_base, rollback)
        home = self.temp / "rollback-home"
        xdg = self.temp / "rollback-xdg"
        proc, ready = self.start_server(self.old_bin, rollback / "config.yaml", home, xdg,
                                        "old-rollback")
        try:
            conn = self.read_connection(rollback)
            caps = self.http_caps(ready, conn["token"])
            tasks = caps.get("tasks") or {}
            require(tasks.get("event_budget") == 2000, "回退副本未保留旧 event_budget 2000")
            self.client_pty(self.old_bin / "teda", rollback / "connection.json",
                            self.temp / "rollback-client-home", self.temp / "rollback-client-xdg",
                            "old-rollback-client", ["执行可用", "模式 persistent", "持久目标 0 个"])
        finally:
            self.stop_process(proc)
        self.assert_port_closed(ready["address"])
        require(sha256_file(rollback / "config.yaml") == self.old_config_digest,
                "回退时旧程序改写了旧配置")
        self.facts["rollback_state_schema_version"] = self.read_state_schema(rollback)
        current_new = self.stable_manifest(self.new_base)
        require(current_new == self.new_manifest,
                "旧程序在回退演练中改动了新状态：" + manifest_diff(self.new_manifest, current_new))
        return "独立副本恢复旧程序与旧状态，旧服务/客户端可用，新状态未被旧程序写入"

    def close(self):
        errors = []
        for proc in reversed(self.processes):
            try:
                self.stop_process(proc)
            except (AssertionError, OSError) as exc:
                errors.append(str(exc))
        for pid, fd in list(self.pty_procs):
            self.stop_pty(pid, fd)
        # Only after all direct Popen/PTY waits can we reap any already exited
        # adoptees whose identity was no longer visible in /proc.
        remaining = False
        while True:
            try:
                pid, _ = os.waitpid(-1, os.WNOHANG)
            except ChildProcessError:
                break
            if pid == 0:
                remaining = True
                break
        self.facts["execution_owners_reaped"] = self.stopped_owners
        self.facts["remaining_child_pids"] = child_pids() if remaining else []
        require(not errors, "；".join(errors))
        require(not remaining, f"本次演练仍有未退出的子进程：{self.facts['remaining_child_pids']}")
        return f"已回收 {self.stopped_owners} 个经身份核对的独立执行所有者，无剩余子进程"

    def audit(self):
        self.case("no_token_in_logs_or_output", self.check_no_token)
        self.case("assets_and_user_originals_unchanged", self.check_unchanged)

    def check_no_token(self):
        require(self.secrets,
                "未采集到任何连接令牌，零凭据扫描不能写成通过；前置用例已失败")
        hits = []
        for path in sorted(self.logs_dir.glob("*")):
            if not path.is_file():
                continue
            text = path.read_text(encoding="utf-8", errors="replace")
            for token in self.secrets:
                if token in text:
                    hits.append(path.name)
        for text in self.captured:
            for token in self.secrets:
                if token in text:
                    hits.append("captured-output")
        require(not hits, "日志或输出含令牌：" + ",".join(sorted(set(hits))))
        return f"已扫描 {len(self.secrets)} 个令牌，日志与输出均未出现"

    def check_unchanged(self):
        require(tree_manifest(self.user_corpus) == self.user_manifest, "合成用户原件被改动")
        for label, bindir in (("old", self.old_bin), ("new", self.new_bin)):
            for name in BIN_NAMES:
                require(sha256_file(bindir / name) == self.binary_digests[(label, name)],
                        f"{label}/{name} 二进制被改动")
        require(self.old_manifest is not None and self.new_manifest is not None,
                "状态快照缺失，无法核对原件")
        require(self.old_demo_manifest is not None and self.new_demo_manifest is not None,
                "演示工程快照缺失，无法核对资产")
        require(tree_manifest(self.old_demo) == self.old_demo_manifest, "旧演示工程被改动")
        require(tree_manifest(self.new_demo) == self.new_demo_manifest, "新演示工程被改动")
        require(tree_manifest(self.old_demo.with_name(self.old_demo.name + "-notes"))
                == self.old_demo_notes_manifest, "旧演示说明被改动")
        require(tree_manifest(self.new_demo.with_name(self.new_demo.name + "-notes"))
                == self.new_demo_notes_manifest, "新演示说明被改动")
        current_old = self.stable_manifest(self.old_base)
        require(current_old == self.old_manifest,
                "旧状态原件被改动：" + manifest_diff(self.old_manifest, current_old))
        current_new = self.stable_manifest(self.new_base)
        require(current_new == self.new_manifest,
                "新状态被旧程序改动：" + manifest_diff(self.new_manifest, current_new))
        self.facts["old_manifest_digest"] = manifest_digest(self.old_manifest)
        self.facts["new_manifest_digest"] = manifest_digest(self.new_manifest)
        self.facts["user_manifest_digest"] = manifest_digest(self.user_manifest)
        self.facts["old_config_digest"] = self.old_config_digest
        self.facts["new_config_digest"] = self.new_config_digest
        return ("旧状态原件、新状态、演示工程与说明、合成用户原件和八个二进制摘要均未变化："
                f"old={self.facts['old_manifest_digest'][:19]} "
                f"new={self.facts['new_manifest_digest'][:19]}")

    def result(self):
        passed = sum(1 for item in self.cases if item["pass"])
        return {
            "passed": passed,
            "total": len(self.cases),
            "success": passed == len(self.cases) and len(self.cases) > 0,
            "cases": self.cases,
            "facts": self.facts,
            "not_proven": [
                "未执行真实模型、Agent、凭据或 L2 任务：PATH 为空目录，无账号，只验证本机回环协议。",
                "未证明持久任务历史、产物和事件日志的跨版本迁移：旧状态仅含空任务 schema_version=1。",
                "未证明真实用户目录、在用工程或进程的兼容性：仅使用隔离临时 HOME/XDG/配置。",
                "未证明跨平台打包、安装器、权限提升和系统服务注册。",
                "未证明旧版客户端连接新版后台或新版客户端连接旧版后台的混用。",
                "未证明外网连通性、代理、真实凭据源和实际执行链路。",
                "未证明四程序来自同一构建或发布校验和清单；仅核对文件存在、可执行与摘要。",
            ],
            "temp_dir": str(self.temp),
        }


def main():
    parser = argparse.ArgumentParser(description="TEDA T64 离线升级与回退演练")
    parser.add_argument("--old-bin", required=True, help="旧版四程序所在目录")
    parser.add_argument("--new-bin", required=True, help="新版四程序所在目录")
    parser.add_argument("--boxlite-registration", type=pathlib.Path,
                        help="使用获准的 BoxLite JSON 登记验证配置与本机协议。缺省使用显式 Docker 配置对照，不启动容器")
    parser.add_argument("--old-event-budget", choices=("unlimited", "legacy-auto"), default="unlimited",
                        help="unlimited 要求旧版默认无限制，再在合成旧配置写入 2000。legacy-auto 要求旧版 init 原生写入 2000")
    parser.add_argument("--timeout", type=float, default=20.0, help="单步进程超时秒数")
    parser.add_argument("--overall-timeout", type=float, default=180.0, help="整体演练超时秒数")
    parser.add_argument("--keep", action="store_true", help="成功后仍保留临时目录")
    args = parser.parse_args()
    harness = Harness(args)
    result = {"success": False, "passed": 0, "total": 0, "cases": [], "facts": {},
              "not_proven": [], "temp_dir": str(harness.temp)}
    try:
        adopt_detached_children()
        harness.run()
    except Exception as exc:  # noqa: BLE001 - 记录为失败项
        harness.cases.append({"name": "runner", "pass": False,
                              "detail": harness.redact(str(exc))})
    finally:
        harness.case("execution_processes_reaped", harness.close)
        harness.audit()
        raw_result = harness.result()
        raw_text = json.dumps(raw_result, ensure_ascii=False, indent=2)
        leaked = any(token in raw_text for token in harness.secrets)
        result = harness.redact_obj(raw_result)
        if leaked:
            result["cases"].append({"name": "summary_token_leak", "pass": False,
                                    "detail": "结果汇总含令牌，已停止输出"})
            result["passed"] = sum(1 for item in result["cases"] if item["pass"])
            result["total"] = len(result["cases"])
            result["success"] = False
        result_text = json.dumps(result, ensure_ascii=False, indent=2)
        (harness.temp / "results.json").write_text(result_text + "\n", encoding="utf-8")
        keep_temp = (not result["success"]) or args.keep
        print(json.dumps({
            "summary": True,
            "success": result["success"],
            "passed": result["passed"],
            "total": result["total"],
            "facts": result["facts"],
            "not_proven": result["not_proven"],
            "temp_dir": str(harness.temp) if keep_temp else None,
            "results": str(harness.temp / "results.json") if keep_temp else None,
        }, ensure_ascii=False), flush=True)
        if result["success"] and not args.keep:
            shutil.rmtree(harness.temp, ignore_errors=True)
    return 0 if result["success"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
