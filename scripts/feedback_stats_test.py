import csv
import subprocess
import sys
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory

from feedback_stats import HEADER, read_facts, report


class FeedbackStatsTest(unittest.TestCase):
    def setUp(self):
        directory = TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.path = Path(directory.name) / "feedback.csv"

    def write(self, rows, header=HEADER, batch="窗口A/口径1"):
        with self.path.open("w", encoding="utf-8", newline="") as target:
            writer = csv.writer(target)
            writer.writerow(header)
            writer.writerows((batch, *row) if batch is not None else row for row in rows)

    def cli(self):
        return subprocess.run(
            [sys.executable, str(Path(__file__).with_name("feedback_stats.py")), str(self.path)],
            capture_output=True, text=True,
        )

    def test_three_layer_chain_counts_three_category_handlings(self):
        first = ("01", "库存", "L1", "工具", 1, "transfer", "NA", "")
        self.write([
            ("01", "库存", "L3", "领域", 3, "direct", "", "check/01"),
            first,
            ("01", "库存", "L2", "规划", 2, "transfer", "10", ""),
            first,
        ])
        result = self.cli()
        self.assertEqual(result.returncode, 0, result.stderr)
        text = result.stdout
        self.assertEqual(text.count("\n## "), 5)
        self.assertIn("| L1 | 1 | 0 | 0 | 0 | 0/1 (0.00%) | 1 | 1/1 (100.00%) | 0/1 (0.00%) | 1/1 (100.00%) | 0 | 0 | 不适用 | 0/0 |", text)
        self.assertIn("| L2 | 1 | 0 | 0 | 0 | 0/1 (0.00%) | 1 | 1/1 (100.00%) | 1/1 (100.00%) | 1/1 (100.00%) | 0 | 0 | 10.00 | 1/1 |", text)
        self.assertIn("| L3 | 1 | 1 | 0 | 1 | 1/1 (100.00%) | 0 | 0/1 (0.00%) | 无样本 | 无样本 | 0 | 0 | 缺证 | 0/1 |", text)
        self.assertIn("| 库存 | 3 | 1 | 0 | 1 | 1/3 (33.33%) | 2 | 2/3 (66.67%) | 1/2 (50.00%) | 2/2 (100.00%) | 0 | 0 | 10.00 | 1/2 |", text)
        self.assertIn("| L1 | 工具 | L2 | 规划 | 库存 | 1 | 0 | 1 | 0 | 0 | 0/1 (0.00%) | 1/1 (100.00%) |", text)
        self.assertIn("| L2 | 规划 | L3 | 领域 | 库存 | 1 | 1 | 0 | 0 | 0 | 1/1 (100.00%) | 1/1 (100.00%) |", text)

    def test_different_owners_and_upward_skip(self):
        self.write([
            ("01", "售前", "L2", "售前规划", 1, "assisted", "0", "check/01"),
            ("02", "库存", "L2", "库存复核", 1, "transfer", "100", ""),
            ("02", "库存", "L4", "交付", 2, "failed", "NA", ""),
            ("03", "库存", "L2", "库存复核", 1, "transfer", "", ""),
            ("03", "库存", "L4", "交付", 2, "open", "NA", ""),
        ])
        text = report(*read_facts(self.path))
        self.assertIn("| L2 | 3 | 0 | 1 | 1 | 1/3 (33.33%) | 2 | 2/3 (66.67%) | 0/2 (0.00%) | 0/2 (0.00%) | 0 | 0 | 50.00 | 2/3 |", text)
        self.assertIn("| L2 | 售前规划 | 1 | 0 | 1 | 1 | 1/1 (100.00%) | 0 | 0/1 (0.00%) | 无样本 | 无样本 |", text)
        self.assertIn("| L2 | 库存复核 | 2 | 0 | 0 | 0 | 0/2 (0.00%) | 2 | 2/2 (100.00%) | 0/2 (0.00%) | 0/2 (0.00%) |", text)
        self.assertIn("| L2 | 库存复核 | L4 | 交付 | 库存 | 2 | 0 | 0 | 1 | 1 | 0/2 (0.00%) | 0/2 (0.00%) |", text)

    def test_empty_batch_and_missing_score(self):
        self.write([])
        text = report(*read_facts(self.path))
        self.assertTrue(text.startswith("批次：无样本。"))
        self.assertIn("| 无样本 | 0 | 0 | 0 | 0 | 无样本 | 0 | 无样本 | 无样本 | 无样本 |", text)
        self.assertIn("| 无样本 | — | — | — | — | 0 | 0 | 0 | 0 | 0 | 无样本 | 无样本 |", text)

    def test_batch_and_whitespace_normalization(self):
        base = ("窗口A/口径1", "01", "库存", "L1", "工具", "1", "direct", "NA", "check/01")
        self.write([base, tuple(f" {field} " for field in base)], batch=None)
        result = self.cli()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(result.stdout.startswith(
            "批次：窗口A/口径1。上送后最终解决率按上送次数计，不代表原始问题解决数。"
        ))
        self.assertIn("| 库存 | 1 | 1 | 0 | 1 | 1/1 (100.00%) |", result.stdout)

        for rows, reason in (
            ([("  ", *base[1:])], "批次标识不能为空"),
            ([base, ("窗口B/口径1", "02", *base[2:])], "批次与首条记录不一致"),
            ([base, (*base[:-1], "check/02")], "责任事实冲突"),
        ):
            with self.subTest(rows=rows):
                self.write(rows, batch=None)
                with self.assertRaisesRegex(ValueError, reason):
                    read_facts(self.path)

    def test_governance_keeps_l5_handling_without_scores(self):
        self.write([
            ("01", "治理", "L5", "独立复核", 1, "direct", "NA", "check/01"),
            ("02", "治理", "L5", "独立复核", 1, "open", "NA", ""),
            ("03", "治理", "L5", "独立复核", 1, "open", "NA", ""),
        ])
        result = self.cli()
        self.assertEqual(result.returncode, 0, result.stderr)
        cells = "3 | 1 | 0 | 1 | 1/3 (33.33%) | 0 | 0/3 (0.00%) | 无样本 | 无样本 | 2 | 0 | 不适用 | 0/0"
        self.assertIn(f"| L5 | {cells} |", result.stdout)
        self.assertIn(f"| L5 | 治理 | {cells} |", result.stdout)
        self.assertIn(f"| L5 | 独立复核 | {cells} |", result.stdout)
        for score in ("", "0", "60"):
            with self.subTest(score=score):
                self.write([("01", "治理", "L5", "独立复核", 1, "open", score, "")])
                with self.assertRaisesRegex(ValueError, "L5 困惑度须记为 NA"):
                    read_facts(self.path)

    def test_l5_cannot_join_a_business_handoff_or_change_owners(self):
        l5 = ("01", "治理", "L5", "独立复核", 1, "direct", "NA", "check/01")
        for rows in (
            [(*l5[:4], 2, *l5[5:])],
            [(*l5[:5], "transfer", *l5[6:])],
            [("01", "治理", "L1", "工具", 1, "transfer", "NA", ""),
             (*l5[:4], 2, *l5[5:])],
            [("01", "治理", "L4", "交付", 1, "transfer", "0", ""),
             (*l5[:4], 2, *l5[5:])],
        ):
            with self.subTest(rows=rows):
                self.write(rows)
                with self.assertRaisesRegex(ValueError, "L5 治理记录须独立"):
                    read_facts(self.path)

    def test_invalid_header(self):
        self.write([], header=(*HEADER[:-1], "notes"))
        with self.assertRaisesRegex(ValueError, "表头"):
            read_facts(self.path)

    def test_invalid_chains_and_conflicting_duplicates(self):
        first = ("01", "库存", "L1", "工具", 1, "transfer", "NA", "")
        last = ("01", "库存", "L2", "规划", 2, "direct", "", "check/01")
        for rows, reason in (
            ([first], "移交链"),
            ([last], "承接次序"),
            ([first, (*last[:4], 3, *last[5:])], "承接次序"),
            ([first, (*last[:4], 1, *last[5:])], "承接次序"),
            ([first, (*last[:1], "授权", *last[2:])], "主类"),
            ([first, (*last[:2], "L1", *last[3:6], "NA", last[-1])], "责任事实冲突"),
            ([first, (*first[:3], "另一工具", *first[4:]), last], "责任事实冲突"),
            ([(*first[:2], "L3", *first[3:]), last], "只能上行"),
            ([(*first[:5], "open", "NA", ""), last], "移交链"),
            ([first, last, (*last[:6], "NA", last[-1])], "责任事实冲突"),
        ):
            with self.subTest(rows=rows):
                self.write(rows)
                with self.assertRaisesRegex(ValueError, reason):
                    read_facts(self.path)

    def test_l1_only_accepts_na_without_counting_score_coverage(self):
        for score in ("", "0", "85"):
            with self.subTest(score=score):
                self.write([("01", "库存", "L1", "工具", 1, "open", score, "")])
                with self.assertRaisesRegex(ValueError, "L1 困惑度须记为 NA"):
                    read_facts(self.path)
        self.write([("01", "库存", "L1", "工具", 1, "direct", "NA", "check/01")])
        self.assertIn("| L1 | 1 | 1 | 0 | 1 | 1/1 (100.00%) | 0 | 0/1 (0.00%) | 无样本 | 无样本 | 0 | 0 | 不适用 | 0/0 |",
                      report(*read_facts(self.path)))

    def test_invalid_scores_and_missing_success_evidence(self):
        for score in ("-1", "101", "NaN", "Infinity", "1_0", "N/A"):
            with self.subTest(score=score):
                self.write([("01", "库存", "L2", "规划", 1, "open", score, "")])
                with self.assertRaisesRegex(ValueError, "困惑度"):
                    read_facts(self.path)
        for outcome in ("direct", "assisted"):
            with self.subTest(outcome=outcome):
                self.write([("01", "库存", "L1", "工具", 1, outcome, "100", "  ")])
                with self.assertRaisesRegex(ValueError, "证据引用"):
                    read_facts(self.path)

    def test_cli_rejects_invalid_batch_before_printing_tables(self):
        self.write([("01", "库存", "L1", "工具", 1, "transfer", "NA", "")])
        result = self.cli()
        self.assertEqual(result.returncode, 1)
        self.assertEqual(result.stdout, "")
        self.assertIn("未接手", result.stderr)


if __name__ == "__main__":
    unittest.main()
