"""统计同一观察窗口和口径批次的反馈责任事实。"""

import argparse
import csv
import re
from collections import Counter, defaultdict
from dataclasses import dataclass, replace
from datetime import date
from decimal import Decimal, InvalidOperation
from pathlib import Path


HEADER = ("batch", "issue_id", "category", "layer", "owner", "order", "outcome", "score", "evidence")
BSP_DATED_HEADER = ("batch", "day", "bsp_id", "bsp_revision", "industry", "profession", *HEADER[1:])
DECISION_DATED_HEADER = (*BSP_DATED_HEADER, "decision_type")
ASK_DATED_HEADER = (*DECISION_DATED_HEADER, "ask_started")
POINT_DATED_HEADER = (*ASK_DATED_HEADER, "decision_point", "score_order")
SCORE_DATED_HEADER = (*POINT_DATED_HEADER, "known_on")
DATED_HEADER = ("batch", "day", "industry", "profession", *HEADER[1:])
LEGACY_DATED_HEADER = ("batch", "day", *HEADER[1:])
UNSPECIFIED = "未指定"
LAYERS = ("L1", "L2", "L3", "L4", "L5")
SCORED_LAYERS = ("L2", "L3", "L4")
OUTCOMES = {"direct", "assisted", "transfer", "open", "failed"}
RESOLVED = {"direct", "assisted"}
USER_DECISION = "user_decision"
MAX_SAFE_COUNT = 2**53 - 1
NUMBER = re.compile(r"[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?")


@dataclass(frozen=True)
class DecisionScore:
    score: Decimal | None
    applicable: bool


def peak(scores):
    return DecisionScore(
        max((rating.score for rating in scores if rating.score is not None), default=None),
        any(rating.applicable for rating in scores),
    )


@dataclass(frozen=True)
class Rating:
    known_on: date | None
    result: DecisionScore


@dataclass(frozen=True)
class DecisionPoint:
    decision_type: str | None
    ratings: tuple[Rating, ...]


@dataclass(frozen=True)
class Fact:
    category: str
    layer: str
    owner: str
    order: int
    outcome: str
    applicable: bool
    score: Decimal | None
    day: date | None
    industry: str | None
    profession: str | None
    bsp_id: str | None
    bsp_revision: str | None
    ask_started: int | None = None
    decision_scores: tuple[tuple[str, DecisionScore], ...] = ()
    decision_points: tuple[DecisionPoint, ...] = ()

    @property
    def binding(self):
        return self.bsp_id, self.bsp_revision


def observed_scores(fact, cutoff=None):
    if not fact.decision_points:
        return fact
    scores = []
    typed_scores = defaultdict(list)
    for point in fact.decision_points:
        visible = [
            rating.result for rating in point.ratings
            if cutoff is None or rating.known_on <= cutoff
        ]
        if not visible:
            continue
        first = DecisionScore(
            next((rating.score for rating in visible if rating.score is not None), None),
            any(rating.applicable for rating in visible),
        )
        scores.append(first)
        if point.decision_type is not None:
            typed_scores[point.decision_type].append(first)
    best = peak(scores)
    return replace(
        fact, score=best.score, applicable=best.applicable,
        decision_scores=tuple((kind, peak(ratings)) for kind, ratings in typed_scores.items()),
    )


def parse_day(value, field):
    try:
        day = date.fromisoformat(value)
        if day.isoformat() == value:
            return day
    except ValueError:
        pass
    raise ValueError(f"{field}须使用有效的 YYYY-MM-DD 日期")


def read_facts(path, *, dated=False):
    dated_headers = (
        ASK_DATED_HEADER, POINT_DATED_HEADER, SCORE_DATED_HEADER, DECISION_DATED_HEADER,
        BSP_DATED_HEADER, DATED_HEADER, LEGACY_DATED_HEADER,
    )
    expected = dated_headers if dated else (HEADER,)
    issues = defaultdict(list)
    receipts = {}
    batch = None
    industry_by_bsp = {}
    with path.open(encoding="utf-8-sig", newline="") as source:
        rows = csv.reader(source, strict=True)
        header = tuple(next(rows, []))
        if header not in expected:
            raise ValueError("CSV 表头应为 " + ",".join(expected[0]))
        has_decision_type = "decision_type" in header
        has_ask_count = "ask_started" in header
        has_points = "decision_point" in header
        has_score_date = header == SCORE_DATED_HEADER
        for row in rows:
            line = rows.line_num
            if len(row) != len(header):
                raise ValueError(f"第 {line} 行字段数与表头不符")
            row = tuple(value.strip() for value in row)
            day = industry = profession = bsp_id = bsp_revision = decision_type = None
            ask_started = None
            point = ""
            score_order = (0, "")
            known_on = None
            fields = row
            if dated:
                day = parse_day(row[1], f"第 {line} 行承接日")
                start = 2
                if "bsp_id" in header:
                    bsp_id, bsp_revision = row[start:start + 2]
                    if not bsp_id or not bsp_revision:
                        raise ValueError(f"第 {line} 行 BSP 标识和修订不能为空")
                    start += 2
                if header == LEGACY_DATED_HEADER:
                    industry = profession = UNSPECIFIED
                else:
                    industry, profession = row[start:start + 2]
                    if not industry or not profession:
                        raise ValueError(f"第 {line} 行行业和职业不能为空")
                    start += 2
                fields = (row[0], *row[start:])
                if has_score_date:
                    *fields, raw_known_on = fields
                    if raw_known_on:
                        known_on = parse_day(raw_known_on, f"第 {line} 行 known_on")
                    if known_on is not None and known_on < day:
                        raise ValueError(f"第 {line} 行 known_on 不能早于承接日")
                if has_points:
                    *fields, point, raw_order = fields
                    if point or raw_order:
                        digits = raw_order.lstrip("0")
                        if not point or not digits or not re.fullmatch(r"[0-9]+", raw_order):
                            raise ValueError(f"第 {line} 行须同时填写 decision_point 和正整数 score_order")
                        score_order = len(digits), digits
                if has_ask_count:
                    *fields, raw_count = fields
                    if not re.fullmatch(r"[0-9]+", raw_count):
                        raise ValueError(f"第 {line} 行 ask_started 须为非负整数")
                    digits = raw_count.lstrip("0") or "0"
                    if len(digits) > len(str(MAX_SAFE_COUNT)) or int(digits) > MAX_SAFE_COUNT:
                        raise ValueError(f"第 {line} 行 ask_started 超出浏览器安全整数范围")
                    ask_started = int(digits)
                if has_decision_type:
                    *fields, decision_type = fields
                    decision_type = decision_type or None
            row_batch, issue_id, category, layer, owner, order, outcome, score, evidence = fields
            if not row_batch:
                raise ValueError(f"第 {line} 行批次标识不能为空")
            if batch is None:
                batch = row_batch
            elif row_batch != batch:
                raise ValueError(f"第 {line} 行批次与首条记录不一致")
            if bsp_id is not None:
                binding = bsp_id, bsp_revision
                if industry_by_bsp.setdefault(binding, industry) != industry:
                    raise ValueError(f"第 {line} 行同一 BSP 修订不能绑定多个主行业")
            if not issue_id or not category or not owner:
                raise ValueError(f"第 {line} 行问题编号、主类和责任主体不能为空")
            if layer not in LAYERS or order not in ("1", "2", "3", "4"):
                raise ValueError(f"第 {line} 行责任层或承接次序无效")
            if decision_type is not None and layer != "L4":
                raise ValueError(f"第 {line} 行仅 L4 可填写 decision_type")
            if point and (layer not in SCORED_LAYERS or outcome == USER_DECISION):
                raise ValueError(f"第 {line} 行仅 L2 至 L4 的承接可填写 decision_point")
            if outcome == USER_DECISION and dated:
                if layer not in SCORED_LAYERS or order != "1" or score != "NA" or not evidence:
                    raise ValueError(f"第 {line} 行用户决定须为 L2 至 L4 的独立记录、次序为 1、困惑度为 NA，且有证据")
                if ask_started:
                    raise ValueError(f"第 {line} 行用户决定不计入 ask_started")
            elif outcome not in OUTCOMES:
                raise ValueError(f"第 {line} 行结局无效")
            if has_decision_type and outcome == "transfer" and not evidence:
                raise ValueError(f"第 {line} 行正式移交缺少接手证据引用")
            if outcome in RESOLVED and not evidence:
                raise ValueError(f"第 {line} 行结案缺少证据引用")
            if layer not in SCORED_LAYERS and score != "NA":
                raise ValueError(f"第 {line} 行 {layer} 困惑度须记为 NA")
            try:
                value = None if score in ("", "NA") else Decimal(score)
            except InvalidOperation:
                raise ValueError(f"第 {line} 行困惑度必须为 0 至 100、NA 或空白") from None
            if value is not None and (
                not NUMBER.fullmatch(score) or not value.is_finite() or not 0 <= value <= 100
            ):
                raise ValueError(f"第 {line} 行困惑度必须为 0 至 100、NA 或空白")

            if has_score_date and value is not None and known_on is None:
                raise ValueError(f"第 {line} 行有效困惑度须填写 known_on")

            key = issue_id, layer
            fact = Fact(
                category, layer, owner, int(order), outcome, False, None, day,
                industry, profession, bsp_id, bsp_revision, ask_started,
            )
            attributes = fact, evidence
            original, points = receipts.setdefault(key, (attributes, {}))
            conflict = f"第 {line} 行问题 {issue_id!r} 在 {layer} 的责任事实冲突"
            if original != attributes:
                raise ValueError(conflict)
            point_kind = "point" if point else "type"
            point_key = point_kind, point or decision_type
            if points and next(iter(points))[0] != point_kind:
                raise ValueError(conflict)
            if point_kind == "type" and point_key not in points and points and (
                layer != "L4" or decision_type is None or outcome == USER_DECISION or ("type", None) in points
            ):
                raise ValueError(conflict)
            original_type, ratings = points.setdefault(point_key, (decision_type, {}))
            if original_type != decision_type:
                raise ValueError(conflict)
            rating = Rating(known_on or day, DecisionScore(value, score != "NA"))
            receipt = rating if point else row
            previous, _ = ratings.setdefault(score_order, (receipt, rating))
            if previous != receipt:
                raise ValueError(conflict)

    for (issue_id, _), ((fact, _), points) in receipts.items():
        decision_points = tuple(
            DecisionPoint(kind, tuple(rating for _, (_, rating) in sorted(ratings.items())))
            for kind, ratings in points.values()
        )
        fact = replace(fact, decision_points=decision_points)
        scored = observed_scores(fact)
        if not has_score_date or scored.outcome == USER_DECISION:
            scored = replace(scored, decision_points=())
        issues[issue_id].append(scored)

    for issue_id, facts in issues.items():
        facts.sort(key=lambda fact: fact.order)
        if any(fact.layer == "L5" for fact in facts) and (
            len(facts) != 1 or facts[0].order != 1 or facts[0].outcome == "transfer"
        ):
            raise ValueError(f"问题 {issue_id!r} 的 L5 治理记录须独立、承接次序为 1 且无移交")
        if any(fact.industry != facts[0].industry for fact in facts):
            raise ValueError(f"问题 {issue_id!r} 的行业不一致")
        if any(fact.binding != facts[0].binding for fact in facts):
            raise ValueError(f"问题 {issue_id!r} 的主 BSP 或修订与原责任链不一致")
        if len(facts) != 1 and any(fact.outcome == USER_DECISION for fact in facts):
            raise ValueError(f"问题 {issue_id!r} 的用户决定须独立记录")
        if any(fact.category != facts[0].category for fact in facts):
            raise ValueError(f"问题 {issue_id!r} 的主类不一致")
        if [fact.order for fact in facts] != list(range(1, len(facts) + 1)):
            raise ValueError(f"问题 {issue_id!r} 的承接次序断链")
        if any(left.layer >= right.layer for left, right in zip(facts, facts[1:])):
            raise ValueError(f"问题 {issue_id!r} 的责任链只能上行")
        if dated and any(left.day > right.day for left, right in zip(facts, facts[1:])):
            raise ValueError(f"问题 {issue_id!r} 的承接日期不能倒退")
        if any(fact.outcome != "transfer" for fact in facts[:-1]) or facts[-1].outcome == "transfer":
            raise ValueError(f"问题 {issue_id!r} 的移交链异常，未接手应由原层记为未结")
    return batch, issues


def ratio(count, total):
    if not total:
        return "无样本"
    return f"{count}/{total} ({Decimal(count) * 100 / total:.2f}%)"


@dataclass(frozen=True)
class Handoff:
    receiver: Fact
    final_resolved: bool


def handling_counts(facts, handoffs):
    outcomes = Counter(fact.outcome for fact in facts)
    scores = [fact.score for fact in facts if fact.score is not None]
    asks = [fact.ask_started for fact in facts if fact.ask_started is not None]
    return {
        "n": len(facts) - outcomes[USER_DECISION],
        "direct": outcomes["direct"], "assisted": outcomes["assisted"],
        "user_decision": outcomes[USER_DECISION],
        "ask_started": sum(asks) if asks else None,
        "asked": sum(count > 0 for count in asks) if asks else None,
        "resolved": outcomes["direct"] + outcomes["assisted"],
        "sent": len(handoffs),
        "immediate": sum(handoff.receiver.outcome in RESOLVED for handoff in handoffs),
        "final": sum(handoff.final_resolved for handoff in handoffs),
        "open": outcomes["open"], "failed": outcomes["failed"],
        "scored": len(scores), "applicable": sum(fact.applicable for fact in facts),
        "mean": sum(scores) / len(scores) if scores else None,
    }


def handling_cells(facts, handoffs):
    counts = handling_counts(facts, handoffs)
    total = counts["n"]
    sent = counts["sent"]
    mean = counts["mean"]
    if mean is not None:
        mean_label = f"{mean:.2f}"
    elif not total:
        mean_label = "无样本"
    else:
        mean_label = "缺证" if counts["applicable"] else "不适用"
    return [
        total, counts["direct"], counts["assisted"], counts["resolved"],
        ratio(counts["resolved"], total), sent, ratio(sent, total),
        ratio(counts["immediate"], sent), ratio(counts["final"], sent),
        counts["open"], counts["failed"], mean_label, f"{counts['scored']}/{counts['applicable']}",
    ]


def handoff_cells(handoffs):
    outcomes = Counter(handoff.receiver.outcome for handoff in handoffs)
    direct = outcomes["direct"] + outcomes["assisted"]
    final = sum(handoff.final_resolved for handoff in handoffs)
    return [
        len(handoffs), direct, outcomes["transfer"], outcomes["open"], outcomes["failed"],
        ratio(direct, len(handoffs)), ratio(final, len(handoffs)),
    ]


def table(title, headers, rows):
    def markdown_row(values):
        return "| " + " | ".join(str(value) for value in values) + " |"

    return "\n".join([
        "## " + title, "", markdown_row(headers), markdown_row(["---"] * len(headers)),
        *(markdown_row(row) for row in rows),
    ])


def label(text):
    # A CSV label is text, so do not allow it to add columns or Markdown links.
    return "".join(f"&#{ord(char)};" if char in "\\|&<>`[]*_~!" else char
                   for char in " ".join(text.splitlines()))


def report(batch, issues):
    groups = defaultdict(list)
    sent_by_group = defaultdict(list)
    routes = defaultdict(list)
    categories = set()
    owners = set()
    for facts in issues.values():
        final_resolved = facts[-1].outcome in RESOLVED
        for index, fact in enumerate(facts):
            categories.add(fact.category)
            owners.add((fact.layer, fact.owner))
            keys = (
                ("layer", fact.layer), ("category", fact.category),
                ("pair", fact.layer, fact.category), ("owner", fact.layer, fact.owner),
            )
            for key in keys:
                groups[key].append(fact)
            if fact.outcome == "transfer":
                receiver = facts[index + 1]
                handoff = Handoff(receiver, final_resolved)
                for key in keys:
                    sent_by_group[key].append(handoff)
                routes[fact.layer, fact.owner, receiver.layer, receiver.owner, fact.category].append(handoff)

    def cells(*key):
        return handling_cells(groups[key], sent_by_group[key])

    handling_headers = [
        "承接", "直解", "咨询后解决", "本层自解", "本层自解率（拦截率）",
        "上送", "上送率", "上层直接解决率", "上送后最终解决率", "未结", "失败",
        "有效困惑度均值", "有效数/适用数",
    ]
    empty = handling_cells([], [])
    category_rows = [
        [label(category), *cells("category", category)] for category in sorted(categories)
    ] or [["无样本", *empty]]
    cross_rows = [
        [layer, label(category), *cells("pair", layer, category)]
        for layer in LAYERS for category in sorted(categories)
    ] or [[layer, "无样本", *empty] for layer in LAYERS]
    owner_rows = [
        [layer, label(owner), *cells("owner", layer, owner)]
        for layer, owner in sorted(owners)
    ] or [["无样本", "无样本", *empty]]
    route_rows = [
        [departure, label(sender), arrival, label(receiver), label(category),
         *handoff_cells(handoffs)]
        for (departure, sender, arrival, receiver, category), handoffs in sorted(routes.items())
    ] or [["无样本", "—", "—", "—", "—", *handoff_cells([])]]

    batch_label = label(batch) if batch is not None else "无样本"
    return "\n\n".join([
        f"批次：{batch_label}。上送后最终解决率按上送次数计，不代表原始问题解决数。",
        table("按责任层", ["责任层", *handling_headers],
              [[layer, *cells("layer", layer)] for layer in LAYERS]),
        table("按主类（以正式承接次数计）", ["主类", *handling_headers], category_rows),
        table("按责任层 × 主类", ["责任层", "主类", *handling_headers], cross_rows),
        table("按责任层 × 责任主体", ["责任层", "责任主体", *handling_headers], owner_rows),
        table("按上送路径 × 主类",
              ["来源层", "来源主体", "接手层", "接手主体", "主类", "上送数",
               "直接解决", "再上送", "直接未结", "直接失败",
               "上层直接解决率", "上送后最终解决率"], route_rows),
    ])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("csv", type=Path, help="反馈责任事实 CSV 文件")
    args = parser.parse_args()
    try:
        print(report(*read_facts(args.csv)))
    except (OSError, ValueError, csv.Error) as error:
        parser.exit(1, f"统计失败：{error}\n")


if __name__ == "__main__":
    main()
