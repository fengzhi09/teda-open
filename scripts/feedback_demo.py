"""生成离线反馈指标和委托分布的可复现模拟数据。"""

import argparse
import csv
from dataclasses import dataclass, replace
from datetime import date, timedelta
from itertools import count
from pathlib import Path

from feedback_stats import ASK_DATED_HEADER, RESOLVED, USER_DECISION
from feedback_trends import DIRECTED_LINK_HEADER, check_paths


BATCH = "demo-feedback-2026-12"
START_DAY = date(2026, 9, 18)
END_DAY = date(2026, 12, 16)
OBSERVED_ON = date(2026, 12, 17)
DAYS = tuple((START_DAY + timedelta(days=index)).isoformat()
             for index in range((END_DAY - START_DAY).days + 1))
UPDATE_HEADER = ("batch", "issue_id", "layer", "known_on", "outcome", "evidence")
UPDATE_EXAMPLES = {
    ("2026-12-01", "服装零售", "L2", "搭配建议"): (8, "assisted"),
    ("2026-12-07", "服装零售", "L2", "搭配建议"): (7, "direct"),
    ("2026-12-13", "服装零售", "L2", "搭配建议"): (2, "failed"),
}


@dataclass(frozen=True)
class Profession:
    name: str
    category: str
    score: int
    handlers: tuple[str, str]
    reviewers: tuple[str, ...]


@dataclass(frozen=True)
class Industry:
    code: str
    name: str
    professions: tuple[Profession, ...]
    coordination: str
    ten_day_scores: tuple[int, ...]

    def coordination_score(self, index):
        period, offset = divmod(index, 10)
        start, end = self.ten_day_scores[period:period + 2]
        baseline = (start * (10 - offset) + end * offset + 5) // 10
        return baseline + ((index * 5) % 9) - 4


@dataclass(frozen=True)
class Handling:
    layer: str
    profession: str
    owner: str
    outcome: str
    score: int
    decision_type: str = ""
    ask_started: int = 0


SALES = Profession("售前客服", "商品适配", 32, ("尺码答疑", "搭配建议"), ("售前复核", "适配验收"))
INVENTORY = Profession("库存管理", "库存差异", 53, ("库存查询", "批次核对"), ("库存复核",))
MERCHANDISING = Profession("商品运营", "商品资料冲突", 66, ("商品建档", "规格核验"), ("商品审核",))
GAMEPLAY = Profession("玩法开发", "玩法规则", 51, ("交互配置", "关卡逻辑"), ("玩法验收",))
BUILD = Profession("构建验证", "构建产物", 67, ("构建检查", "产物核验"), ("发布验收",))
TESTING = Profession("质量测试", "回归失败", 42, ("用例回放", "缺陷复现"), ("质量复核",))

# 同名职业及其复核角色跨行业共享身份，执行主体按行业配置。
INDUSTRIES = (
    Industry("apparel", "服装零售", (SALES, INVENTORY, MERCHANDISING), "履约协同",
             (78, 70, 75, 67, 65, 69, 58, 66, 53, 42)),
    Industry("games", "游戏研发", (GAMEPLAY, BUILD, TESTING), "上线协同",
             (52, 55, 48, 61, 53, 48, 47, 61, 73, 49)),
    Industry("electronics", "数码家电",
             (replace(SALES, handlers=("规格核查", "安装咨询")), MERCHANDISING, TESTING), "跨渠道售后协同",
             (64, 65, 58, 56, 63, 50, 57, 45, 60, 51)),
    Industry("home", "家居生活",
             (replace(SALES, handlers=("材质答疑", "空间适配")), INVENTORY, MERCHANDISING), "配送协同",
             (79, 75, 82, 71, 77, 73, 66, 80, 70, 59)),
)


def coordinate(industry, outcome, score, decision_type, ask_started=0):
    return Handling("L4", "行业统筹", f"{industry.name}统筹", outcome, score, decision_type, ask_started)


def review(profession, phase, outcome, score, ask_started=0):
    owner = profession.reviewers[phase % len(profession.reviewers)]
    return Handling("L3", profession.name, owner, outcome, score, ask_started=ask_started)


def profession_cases(industry, position, index, offset):
    profession = industry.professions[position]
    phase = index + position + offset
    score = profession.score + ((phase * 7) % 15) - 7
    apparel_sales = industry.code == "apparel" and profession == SALES
    if not (apparel_sales and DAYS[index] == "2026-12-09"):
        zero_day = apparel_sales and DAYS[index] == "2026-12-12"
        first_outcome, first_asks = ("assisted", 1) if phase % 4 == 0 else ("direct", 0)
        second_scenarios = (("direct", 0), ("transfer", 1), ("open", 2), ("direct", 0), ("failed", 0), ("transfer", 2))
        second_outcome, second_asks = ("direct", 0) if zero_day else second_scenarios[phase % 6]
        first = Handling("L2", profession.name, profession.handlers[0], first_outcome,
                         0 if zero_day else score, ask_started=first_asks)
        second = Handling("L2", profession.name, profession.handlers[1], second_outcome,
                          0 if zero_day else score + 5, ask_started=second_asks)
        yield profession.category, (first,)
        if second.outcome == "transfer":
            receiver = industry.professions[-1] if position == 0 and phase % 4 == 1 else profession
            result = "open" if phase % 4 == 3 else "direct"
            yield profession.category, (second, review(receiver, phase, result, receiver.score + 10))
        else:
            yield profession.category, (second,)

    scenarios = (("direct", 0), ("open", 1), ("transfer", 1), ("assisted", 1), ("failed", 1), ("transfer", 2))
    outcome, ask_started = scenarios[phase % 6]
    assessment = review(profession, phase, outcome, score + 12, ask_started)
    if outcome == "transfer":
        result = "direct" if phase % 4 < 2 else "open"
        yield profession.category, (
            assessment, coordinate(industry, result, industry.coordination_score(index) + 3, "跨域协调"),
        )
    else:
        yield profession.category, (assessment,)


def daily_cases(industry, index, offset):
    score = industry.coordination_score(index)
    yield industry.coordination, (coordinate(industry, "direct", score - 5, "职业分派"),)
    scenarios = (("direct", 0), ("open", 1), ("assisted", 2), ("failed", 0), ("direct", 0))
    outcome, ask_started = scenarios[(index + offset) % 5]
    decision_type = ("工程路由", "资源分配", "整体交付")[(index + offset) % 3]
    yield industry.coordination, (coordinate(industry, outcome, score + 5, decision_type, ask_started),)
    for position in range(len(industry.professions)):
        yield from profession_cases(industry, position, index, offset)


def feedback_cases():
    issue_numbers = count(1)
    for index, day in enumerate(DAYS):
        for offset, industry in enumerate(INDUSTRIES):
            for category, handlings in daily_cases(industry, index, offset):
                issue = f"F{next(issue_numbers):04d}"
                yield day, industry, category, issue, handlings


def feedback_rows():
    for day, industry, category, issue, handlings in feedback_cases():
        prefix = BATCH, day, f"demo/{industry.code}", "1", industry.name
        for order, handling in enumerate(handlings, start=1):
            evidence = f"demo/{issue}/{order}" if handling.outcome in RESOLVED else ""
            if handling.outcome == "transfer":
                evidence = f"demo/{issue}/{order + 1}/accepted"
            points = [(handling.score, handling.decision_type)]
            if issue == "F3839":
                points.extend(((20, "工程路由"), (40, "职业分派")))
            for score, decision_type in points:
                yield (*prefix, handling.profession, issue, category, handling.layer, handling.owner,
                       order, handling.outcome, score, evidence, decision_type, handling.ask_started)
    for index, (day, industry) in enumerate(zip(DAYS[-2:], INDUSTRIES), start=1):
        issue = f"U{index:04d}"
        yield (
            BATCH, day, f"demo/{industry.code}", "1", industry.name, "行业统筹", issue, industry.coordination,
            "L4", f"{industry.name}统筹", 1, USER_DECISION, "NA", f"demo/{issue}/user", "资源分配", 0,
        )
    yield (
        BATCH, "2026-12-15", "demo/apparel", "1", "服装零售", SALES.name, "U0003", "换色条件",
        "L2", SALES.handlers[1], 1, USER_DECISION, "NA", "demo/U0003/user", "", 0,
    )


def delegation_rows():
    for index, day in enumerate(DAYS):
        for offset, industry in enumerate(INDUSTRIES):
            for position, profession in enumerate(industry.professions):
                incoming = 2 + ((index * 3 + offset * 2 + position * 5) % 9)
                yield BATCH, day, industry.name, profession.name, "", incoming, "incoming"
                for handler, owner in enumerate(profession.handlers):
                    baseline = (4 + offset * 2) * (3 - position) + (1 - handler) * 5
                    volume = baseline + ((index * (2 + handler) + position + offset) % 11)
                    yield BATCH, day, industry.name, profession.name, owner, volume, "outgoing"


def update_rows():
    open_cases = (
        (day, industry, issue, handlings[-1])
        for day, industry, _, issue, handlings in feedback_cases()
        if handlings[-1].outcome == "open"
    )
    for index, (day, industry, issue, terminal) in enumerate(open_cases):
        example = UPDATE_EXAMPLES.get((day, industry.name, terminal.layer, terminal.owner))
        if example is None:
            if index % 5:
                continue
            sample = index // 5
            delay = 2 + sample % 6
            outcome = ("direct", "assisted", "failed")[(sample // 2) % 3]
        else:
            delay, outcome = example
        known_on = date.fromisoformat(day) + timedelta(days=delay)
        if known_on <= OBSERVED_ON:
            evidence = f"demo/{issue}/delayed" if outcome in RESOLVED else ""
            yield BATCH, issue, terminal.layer, known_on.isoformat(), outcome, evidence


def write_csv(path, header, rows):
    with path.open("w", encoding="utf-8", newline="") as target:
        writer = csv.writer(target)
        writer.writerow(header)
        writer.writerows(rows)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--days", type=Path, required=True, help="输出每日反馈责任事实")
    parser.add_argument("--links", type=Path, required=True, help="输出独立的逐日委托次数")
    parser.add_argument("--updates", type=Path, help="输出截至 2026-12-17 已知的延迟结案变更")
    args = parser.parse_args()
    try:
        outputs = (args.days, args.links) if args.updates is None else (args.days, args.links, args.updates)
        check_paths(outputs=outputs)
        write_csv(args.days, ASK_DATED_HEADER, feedback_rows())
        write_csv(args.links, DIRECTED_LINK_HEADER, delegation_rows())
        if args.updates is not None:
            write_csv(args.updates, UPDATE_HEADER, update_rows())
    except (OSError, ValueError, csv.Error) as error:
        parser.exit(1, f"生成失败：{error}\n")


if __name__ == "__main__":
    main()
