#!/usr/bin/env python3
"""scripts/upgrade_e2e.py 的轻量自测。

默认只跑标准库单元检查与 CLI 反例；设置 TEDA_UPGRADE_E2E_OLD_BIN 和
TEDA_UPGRADE_E2E_NEW_BIN 后，再完整跑一次两版本离线演练。
"""
from __future__ import annotations

import argparse
import json
import os
import pathlib
import shutil
import subprocess
import sys
import tempfile
import unittest

SCRIPT = pathlib.Path(__file__).with_name("upgrade_e2e.py")
sys.path.insert(0, str(SCRIPT.parent))
import upgrade_e2e as target  # noqa: E402


class UpgradeE2eUnitTest(unittest.TestCase):
    def test_manifest_includes_mode_and_digest(self):
        old_umask = os.umask(0o022)
        self.addCleanup(os.umask, old_umask)
        with tempfile.TemporaryDirectory(prefix="t64-unit-") as root:
            base = pathlib.Path(root)
            (base / "sub").mkdir()
            (base / "sub" / "a.txt").write_text("alpha", encoding="utf-8")
            manifest = target.tree_manifest(base)
            self.assertIn("0o644:sha256:", manifest["sub/a.txt"])
            self.assertEqual(manifest["sub"], "dir:0o755")
            self.assertTrue(target.manifest_digest(manifest).startswith("sha256:"))
            self.assertEqual(target.manifest_diff(manifest, manifest), "无差异")

    def test_terminal_cleanup_and_event_budget_regex(self):
        raw = b"\x1b[2J\x1b[1mTEDA\x1b[0m ok"
        self.assertEqual(target.clean_terminal(raw), "TEDA ok")
        self.assertIsNone(target.EVENT_BUDGET_RE.search("profiles: []\n"))
        match = target.EVENT_BUDGET_RE.search("version: 1\nevent_budget: 2000\n")
        self.assertIsNotNone(match)
        self.assertEqual(match.group(1), "2000")

    def test_private_mkdir_ignores_normal_umask(self):
        old_umask = os.umask(0o022)
        self.addCleanup(os.umask, old_umask)
        with tempfile.TemporaryDirectory(prefix="t64-private-") as root:
            base = pathlib.Path(root) / "base"
            target.private_mkdir(base)
            self.assertEqual(base.stat().st_mode & 0o777, 0o700)

    def test_zero_token_scan_is_not_pass(self):
        args = argparse.Namespace(old_bin="old", new_bin="new", timeout=1.0,
                                  overall_timeout=1.0)
        harness = target.Harness(args)
        self.addCleanup(shutil.rmtree, harness.temp, ignore_errors=True)
        with self.assertRaises(AssertionError) as caught:
            harness.check_no_token()
        self.assertIn("零凭据扫描不能写成通过", str(caught.exception))

    @unittest.skipUnless(sys.platform == "linux", "setsid 和子进程归属检查需要 Linux")
    def test_readiness_failure_reaps_own_detached_owner_but_leaves_foreign_process(self):
        with tempfile.TemporaryDirectory(prefix="t64-owner-") as tmp:
            root = pathlib.Path(tmp)
            fake = root / "fake.py"
            fake.write_text(
                "import os, pathlib, signal, subprocess, sys, time\n"
                "mark = pathlib.Path.cwd() / ('foreign.pid' if os.getenv('FOREIGN_FIXTURE') else 'own.pid')\n"
                "if '--execution-owner-address' in sys.argv:\n"
                "    mark.write_text(str(os.getpid()))\n"
                "    while True: signal.pause()\n"
                "subprocess.Popen([sys.executable, *sys.argv, '--execution-owner-address', '127.0.0.1:4040'],"
                " start_new_session=True)\n"
                "end = time.monotonic() + 5\n"
                "while not mark.exists() and time.monotonic() < end: time.sleep(0.01)\n"
                "sys.exit(23)\n",
                encoding="utf-8",
            )
            argv = [sys.executable, str(fake), "serve", "--config", str(root / "private.yaml"),
                    "--listen", "127.0.0.1:0"]
            # Exact same executable, config path, cwd and command shape. The
            # foreign process is a child of this test, never of the harness.
            foreign = subprocess.Popen([*argv, "--execution-owner-address", "127.0.0.1:4040"],
                                       cwd=root, env={**os.environ, "FOREIGN_FIXTURE": "1"})
            worker = """
import argparse, pathlib, shutil, subprocess, sys
sys.path.insert(0, sys.argv[1])
import upgrade_e2e as target
h = target.Harness(argparse.Namespace(old_bin="old", new_bin="new", timeout=1, overall_timeout=10))
h.workspace = pathlib.Path(sys.argv[2])
argv = sys.argv[3:]
try:
    target.adopt_detached_children()
    relay = subprocess.Popen(argv, cwd=h.workspace, start_new_session=True)
    h.processes.append(relay)
    h.servers[relay] = argv
    assert relay.wait(timeout=10) == 23
finally:
    h.close()
    shutil.rmtree(h.temp)
assert h.stopped_owners == 1
pid = (h.workspace / "own.pid").read_text()
assert not pathlib.Path("/proc", pid).exists()
"""
            try:
                proc = subprocess.run([sys.executable, "-c", worker, str(SCRIPT.parent), str(root), *argv],
                                      capture_output=True, text=True, timeout=25)
                self.assertEqual(proc.returncode, 0, proc.stderr)
                self.assertTrue((root / "foreign.pid").is_file())
                self.assertIsNone(foreign.poll())
            finally:
                foreign.terminate()
                foreign.wait(timeout=5)

    def test_help_exits_zero(self):
        proc = subprocess.run([sys.executable, str(SCRIPT), "--help"],
                              capture_output=True, text=True, timeout=20)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("--old-bin", proc.stdout)
        self.assertIn("--new-bin", proc.stdout)

    def test_missing_binaries_fail_closed(self):
        with tempfile.TemporaryDirectory(prefix="t64-negative-") as root:
            missing = pathlib.Path(root) / "missing"
            proc = subprocess.run(
                [sys.executable, str(SCRIPT), "--old-bin", str(missing),
                 "--new-bin", str(missing)],
                capture_output=True, text=True, timeout=60)
            self.assertNotEqual(proc.returncode, 0)
            lines = [line for line in proc.stdout.splitlines() if line.startswith("{")]
            self.assertTrue(lines)
            summary = json.loads(lines[-1])
            self.assertFalse(summary["success"])
            self.assertTrue(any("four_binaries" in item["name"] and not item["pass"]
                                for item in json.loads(pathlib.Path(summary["results"]).read_text())["cases"]))
            shutil.rmtree(summary["temp_dir"], ignore_errors=True)


@unittest.skipUnless(os.environ.get("TEDA_UPGRADE_E2E_OLD_BIN")
                     and os.environ.get("TEDA_UPGRADE_E2E_NEW_BIN"),
                     "未设置 TEDA_UPGRADE_E2E_OLD_BIN/NEW_BIN，跳过完整演练")
class UpgradeE2eFullTest(unittest.TestCase):
    def _run_full(self, umask=None):
        proc = subprocess.run(
            [sys.executable, str(SCRIPT),
             "--old-bin", os.environ["TEDA_UPGRADE_E2E_OLD_BIN"],
             "--new-bin", os.environ["TEDA_UPGRADE_E2E_NEW_BIN"]],
            capture_output=True, text=True, timeout=300,
            preexec_fn=None if umask is None else (lambda: os.umask(umask)))
        lines = [line for line in proc.stdout.splitlines() if line.startswith("{")]
        self.assertTrue(lines, proc.stderr)
        summary = json.loads(lines[-1])
        self.assertTrue(summary["success"], proc.stdout[-2000:])
        self.assertEqual(summary["passed"], summary["total"])
        self.assertGreaterEqual(summary["total"], 14)
        self.assertEqual(summary["facts"]["remaining_child_pids"], [])
        self.assertEqual(summary["facts"]["new_config_event_budget"], 0)
        self.assertEqual(summary["facts"]["new_caps_event_budget"], 0)
        self.assertEqual(summary["facts"]["old_init_event_budget"], 0)
        self.assertEqual(summary["facts"]["old_config_event_budget_source"], "explicit_test_input")
        self.assertEqual(summary["facts"]["old_caps_event_budget"], 2000)
        self.assertEqual(summary["facts"]["new_on_old_copy_caps_event_budget"], 2000)
        self.assertEqual(summary["facts"]["user_set_caps_event_budget"], 2000)
        self.assertTrue(summary["facts"]["old_and_user_set_same_value"])

    def test_full_rehearsal(self):
        self._run_full()

    def test_full_rehearsal_under_normal_umask(self):
        self._run_full(0o022)

    def test_same_new_binary_as_old_is_rejected(self):
        new_bin = os.environ["TEDA_UPGRADE_E2E_NEW_BIN"]
        proc = subprocess.run(
            [sys.executable, str(SCRIPT), "--old-bin", new_bin, "--new-bin", new_bin],
            capture_output=True, text=True, timeout=300)
        self.assertNotEqual(proc.returncode, 0, proc.stdout[-2000:])
        lines = [line for line in proc.stdout.splitlines() if line.startswith("{")]
        summary = json.loads(lines[-1])
        self.assertFalse(summary["success"])
        results = json.loads(pathlib.Path(summary["results"]).read_text(encoding="utf-8"))
        cases = {item["name"]: item for item in results["cases"]}
        self.assertFalse(cases["four_binaries_and_digests"]["pass"])
        self.assertIn("摘要相同", cases["four_binaries_and_digests"]["detail"])
        shutil.rmtree(summary["temp_dir"], ignore_errors=True)


if __name__ == "__main__":
    unittest.main(verbosity=2)
