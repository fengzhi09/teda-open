import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

SCRIPT = Path(__file__).with_name("feedback_governance.py")
HEADER = "batch,proposal,revision,scope,decider,decision,decided_at,withdrawn_by,withdrawn_at"
ACCEPTED = "b,p,1,s,human,accepted,2026-01-01T00:00:00Z,ai,2026-01-08T00:00:00Z"


class GovernanceCLITest(unittest.TestCase):
    def invoke(self, *rows, extra=()):
        with tempfile.TemporaryDirectory() as directory:
            source = Path(directory) / "decisions.csv"
            source.write_text("\n".join((HEADER, *rows)) + "\n", encoding="utf-8")
            return subprocess.run(
                [
                    sys.executable, "-B", str(SCRIPT), str(source),
                    "--as-of", "2026-01-08T08:00:00+08:00", *extra,
                ],
                text=True,
                capture_output=True,
            )

    def report(self, *rows, extra=()):
        result = self.invoke(*rows, extra=extra)
        self.assertEqual(result.returncode, 0, result.stderr)
        return json.loads(result.stdout)

    def test_default_window_includes_both_endpoints_and_deduplicates(self):
        data = self.report(
            ACCEPTED,
            ACCEPTED,
            "b,q,1,s,ai,accepted,2026-01-01T00:00:00Z,human,2026-01-01T00:00:00Z",
            "b,q,2,s,human,rejected,2026-01-01T00:00:00Z,,",
            "b,q,2,t,human,accepted,2026-01-08T00:00:00Z,,",
            "c,p,1,s,human,accepted,2026-01-01T00:00:00Z,,",
        )
        self.assertEqual(data["withdrawal_window_days"], 7)
        batch = data["batches"]["b"]
        half = {"numerator": 1, "denominator": 2, "rate": 0.5}
        self.assertEqual(batch["adoption"]["human"], half)
        self.assertEqual(batch["withdrawal"], {"human": half, "ai": half})
        self.assertEqual(batch["withdrawal_by_decider"]["human"]["ai"]["rate"], 1)
        self.assertEqual(data["batches"]["c"]["withdrawal"]["ai"]["rate"], 0)

    def test_key_whitespace_replay_does_not_add_a_record(self):
        padded = " b , p , 1 , s ,human,accepted,2026-01-01T00:00:00Z,ai,2026-01-08T00:00:00Z"
        self.assertEqual(self.report(ACCEPTED, padded), self.report(ACCEPTED))
        conflict = self.invoke(ACCEPTED, padded.replace("accepted", "partial"))
        self.assertEqual(conflict.returncode, 2)
        self.assertIn("CSV 第 3 行", conflict.stderr)

    def test_timezone_overflow_reports_the_csv_line(self):
        for timestamp in ("0001-01-01T00:00:00+01:00", "9999-12-31T23:59:59-01:00"):
            with self.subTest(timestamp=timestamp):
                result = self.invoke(ACCEPTED.replace("2026-01-01T00:00:00Z", timestamp))
                self.assertEqual(result.returncode, 2)
                self.assertEqual(result.stdout, "")
                self.assertIn("CSV 第 2 行", result.stderr)
                self.assertNotIn("Traceback", result.stderr)

    def test_custom_window_counts_only_mature_records_and_in_window_withdrawals(self):
        rows = (
            ACCEPTED,
            "b,q,1,s,human,accepted,2026-01-06T00:00:00Z,ai,2026-01-06T00:00:00Z",
        )
        data = self.report(*rows, extra=("--withdrawal-window-days", "6"))
        self.assertEqual(data["withdrawal_window_days"], 6)
        self.assertEqual(
            data["batches"]["b"]["withdrawal"]["ai"],
            {"numerator": 0, "denominator": 1, "rate": 0},
        )

    def test_empty_and_partial_only_inputs(self):
        self.assertEqual(self.report()["batches"], {})
        data = self.report(
            "b,p,1,s,human,partial,2026-01-01T00:00:00Z,ai,2026-01-08T00:00:00Z",
        )
        for metric_name in ("adoption", "withdrawal"):
            for metric in data["batches"]["b"][metric_name].values():
                self.assertEqual(metric, {"numerator": 0, "denominator": 0, "rate": None})

    def test_rejects_invalid_records_and_options(self):
        for rows, extra in (
            ((ACCEPTED, ACCEPTED.replace(",ai,", ",human,")), ()),
            ((ACCEPTED.replace("Z", ""),), ()),
            ((ACCEPTED.replace("accepted", "rejected"),), ()),
            ((ACCEPTED.replace("accepted", "unknown"),), ()),
            ((ACCEPTED.replace(",ai,", ",,"),), ()),
            ((ACCEPTED.replace("2026-01-08", "2025-12-31"),), ()),
            ((ACCEPTED,), ("--withdrawal-window-days", "0")),
        ):
            with self.subTest(rows=rows, extra=extra):
                result = self.invoke(*rows, extra=extra)
                self.assertEqual(result.returncode, 2)
                self.assertEqual(result.stdout, "")
