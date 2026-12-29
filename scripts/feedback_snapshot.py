"""按承接日重放下一日预览和第七日定稿。"""

import csv
from bisect import bisect_right
from collections import defaultdict
from dataclasses import dataclass, replace
from datetime import date, timedelta

from feedback_stats import Handoff, RESOLVED, USER_DECISION, observed_scores, parse_day


PREVIEW_DAYS = 1
FINAL_DAYS = 7
RETENTION_DAYS = (90, 180, 360)
ASK_HEADER = ("batch", "issue_id", "layer", "day", "tool", "target_ref", "command_id")
ASK_TOOLS = {"ask_l2", "ask_l3", "ask_l4"}
OTHER_TOOLS = {"side-talk", "intervention", "teda_ask_user"}
UPDATE_HEADER = ("batch", "issue_id", "layer", "known_on", "outcome", "evidence")


@dataclass(frozen=True)
class Snapshot:
    as_of: date
    retention_days: int

    @property
    def first_day(self):
        return date.fromordinal(max(1, self.as_of.toordinal() - self.retention_days))

    @property
    def final_through(self):
        if self.as_of.toordinal() > FINAL_DAYS:
            return self.as_of - timedelta(days=FINAL_DAYS)
        return None

    def is_final(self, day):
        return (self.as_of - day).days >= FINAL_DAYS

    def metadata(self):
        final_through = self.final_through
        return {
            "asOf": self.as_of.isoformat(),
            "finalThrough": final_through.isoformat() if final_through else None,
            "retentionDays": self.retention_days,
        }


@dataclass(frozen=True)
class Update:
    known_on: date
    outcome: str


def read_updates(path, batch, issues):
    updates = {}
    with path.open(encoding="utf-8-sig", newline="") as source:
        rows = csv.reader(source, strict=True)
        if tuple(next(rows, [])) != UPDATE_HEADER:
            raise ValueError("结论更新 CSV 表头应为 " + ",".join(UPDATE_HEADER))
        for row in rows:
            location = f"结论更新 CSV 第 {rows.line_num} 行"
            if len(row) != len(UPDATE_HEADER):
                raise ValueError(f"{location}字段数与表头不符")
            row_batch, issue_id, layer, known_on, outcome, evidence = (value.strip() for value in row)
            if not row_batch or row_batch != batch:
                raise ValueError(f"{location}批次与反馈事实不一致")
            facts = issues.get(issue_id)
            if not facts or facts[-1].layer != layer or facts[-1].outcome != "open":
                raise ValueError(f"{location}须对应原责任链末端的未结承接")
            if issue_id in updates:
                raise ValueError(f"{location}重复更新同一条责任链的结论")
            day = parse_day(known_on, f"{location}的 known_on")
            if day <= facts[-1].day:
                raise ValueError(f"{location}的 known_on 须晚于末端承接日")
            if outcome not in RESOLVED and outcome != "failed":
                raise ValueError(f"{location}结论须为 direct、assisted 或 failed")
            if outcome in RESOLVED and not evidence:
                raise ValueError(f"{location}结案缺少证据引用")
            updates[issue_id] = Update(day, outcome)
    return updates


def read_asks(path, batch, issues):
    receipts = {(issue_id, fact.layer): fact for issue_id, facts in issues.items() for fact in facts}
    starts = defaultdict(dict)
    with path.open(encoding="utf-8-sig", newline="") as source:
        rows = csv.reader(source, strict=True)
        if tuple(next(rows, [])) != ASK_HEADER:
            raise ValueError("求助流水 CSV 表头应为 " + ",".join(ASK_HEADER))
        for row in rows:
            location = f"求助流水 CSV 第 {rows.line_num} 行"
            if len(row) != len(ASK_HEADER):
                raise ValueError(f"{location}字段数与表头不符")
            row_batch, issue_id, layer, raw_day, tool, target_ref, command_id = (
                value.strip() for value in row
            )
            if not row_batch or row_batch != batch:
                raise ValueError(f"{location}批次与反馈事实不一致")
            receipt = issue_id, layer
            fact = receipts.get(receipt)
            if fact is None or fact.outcome == USER_DECISION:
                raise ValueError(f"{location}须对应原问题和来源层的承接")
            day = parse_day(raw_day, f"{location}的 day")
            if day < fact.day:
                raise ValueError(f"{location}日期不能早于承接日")
            if tool not in ASK_TOOLS and tool not in OTHER_TOOLS:
                raise ValueError(f"{location}工具无效")
            if not target_ref or not command_id:
                raise ValueError(f"{location}缺少目标引用或逻辑提问号")
            if tool in ASK_TOOLS:
                key = tool, target_ref, command_id
                entries = starts[receipt]
                entries[key] = min(day, entries.get(key, day))

    days_by_receipt = {}
    for receipt, fact in receipts.items():
        days = tuple(sorted(starts.get(receipt, {}).values()))
        if fact.ask_started is not None and len(days) != fact.ask_started:
            raise ValueError("承接的 ask_started 与完整求助流水去重后的次数不一致")
        if fact.outcome != USER_DECISION:
            days_by_receipt[receipt] = days
    return days_by_receipt


def observed_handling(facts, index, snapshot, update, ask_days=None):
    fact = facts[index]
    receiver = facts[index + 1] if fact.outcome == "transfer" else None
    if snapshot is None:
        if ask_days is not None:
            fact = replace(fact, ask_started=len(ask_days))
        return fact, Handoff(receiver, facts[-1].outcome in RESOLVED) if receiver else None

    days = FINAL_DAYS if snapshot.is_final(fact.day) else PREVIEW_DAYS
    cutoff = min(date.max - timedelta(days=days), fact.day) + timedelta(days=days)
    fact = observed_scores(fact, cutoff)
    if ask_days is not None:
        fact = replace(fact, ask_started=bisect_right(ask_days, cutoff))
    terminal = fact if receiver is None else facts[-1]
    if update and update.known_on <= cutoff:
        terminal = replace(terminal, outcome=update.outcome)
    if receiver is None:
        return terminal, None
    if receiver.day > cutoff:
        return replace(fact, outcome="open"), None
    if index + 2 == len(facts):
        receiver = terminal
    return fact, Handoff(receiver, terminal.day <= cutoff and terminal.outcome in RESOLVED)
