"""汇总本地 CSV 文件中已验证的治理决策。"""

import argparse
import csv
import json
from collections import Counter
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from pathlib import Path

ACTORS = ("human", "ai")
KEY_FIELDS = ("batch", "proposal", "revision", "scope")
FIELDS = KEY_FIELDS + ("decider", "decision", "decided_at", "withdrawn_by", "withdrawn_at")


@dataclass(frozen=True)
class Decision:
    decider: str
    decision: str
    decided_at: datetime
    withdrawn_by: str
    withdrawn_at: datetime | None


def timestamp(value):
    try:
        parsed = datetime.fromisoformat(value)
        if parsed.utcoffset() is not None:
            return parsed.astimezone(timezone.utc)
    except (ValueError, OverflowError):
        pass
    raise ValueError("时间必须是带时区的 ISO 时间戳")


def read_decisions(source):
    reader = csv.DictReader(source, strict=True)
    if reader.fieldnames is None or sorted(reader.fieldnames) != sorted(FIELDS):
        raise ValueError("CSV 表头无效")
    decisions = {}
    for row in reader:
        try:
            if None in row or any(value is None for value in row.values()):
                raise ValueError("字段数量无效")
            row = {field: value.strip() for field, value in row.items()}
            key = tuple(row[field] for field in KEY_FIELDS)
            if not all(value.strip() for value in key):
                raise ValueError("决策键不能为空")
            decider, decision = row["decider"], row["decision"]
            if decider not in ACTORS or decision not in ("accepted", "rejected", "partial"):
                raise ValueError("决策者或决策无效")
            decided_at = timestamp(row["decided_at"])
            withdrawn_by = row["withdrawn_by"]
            withdrawn_at = timestamp(row["withdrawn_at"]) if row["withdrawn_at"] else None
            if withdrawn_at is None:
                if withdrawn_by:
                    raise ValueError("缺少撤回时间戳")
            elif withdrawn_by not in ACTORS or decision == "rejected" or withdrawn_at < decided_at:
                raise ValueError("撤回记录无效")
            record = Decision(decider, decision, decided_at, withdrawn_by, withdrawn_at)
            if decisions.setdefault(key, record) != record:
                raise ValueError("同一键存在冲突决策")
        except ValueError as exc:
            raise ValueError(f"CSV 第 {reader.line_num} 行。{exc}") from exc
    return decisions


def metric(numerator, denominator):
    return {
        "numerator": numerator,
        "denominator": denominator,
        "rate": numerator / denominator if denominator else None,
    }


def summarize(decisions, as_of, window):
    batches = {}
    for key, record in decisions.items():
        if record.decided_at < as_of:
            batches.setdefault(key[0], []).append(record)

    result = {}
    for batch, records in sorted(batches.items()):
        decisions_by_actor = Counter((record.decider, record.decision) for record in records)
        mature = Counter()
        withdrawals = Counter()
        for record in records:
            if record.decision != "accepted":
                continue
            if as_of - record.decided_at < window:
                continue
            mature[record.decider] += 1
            if record.withdrawn_at is not None and record.withdrawn_at - record.decided_at <= window:
                withdrawals[record.decider, record.withdrawn_by] += 1

        result[batch] = {
            "adoption": {
                actor: metric(
                    decisions_by_actor[actor, "accepted"],
                    decisions_by_actor[actor, "accepted"] + decisions_by_actor[actor, "rejected"],
                )
                for actor in ACTORS
            },
            "withdrawal": {
                initiator: metric(sum(withdrawals[actor, initiator] for actor in ACTORS), mature.total())
                for initiator in ACTORS
            },
            "withdrawal_by_decider": {
                actor: {
                    initiator: metric(withdrawals[actor, initiator], mature[actor])
                    for initiator in ACTORS
                }
                for actor in ACTORS
            },
        }
    return {"withdrawal_window_days": window.days, "batches": result}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("csv_file", type=Path)
    parser.add_argument("--as-of", required=True, help="带时区的 ISO 时间戳")
    parser.add_argument("--withdrawal-window-days", type=int, default=7, help="撤回统计窗口天数，默认 7 天")
    args = parser.parse_args()
    if args.withdrawal_window_days <= 0:
        parser.error("撤回窗口必须为正整数天数")
    try:
        as_of = timestamp(args.as_of)
        window = timedelta(days=args.withdrawal_window_days)
        with args.csv_file.open(encoding="utf-8-sig", newline="") as source:
            decisions = read_decisions(source)
        print(json.dumps(summarize(decisions, as_of, window)))
    except (OSError, ValueError, OverflowError, csv.Error) as exc:
        parser.error(str(exc))


if __name__ == "__main__":
    main()
