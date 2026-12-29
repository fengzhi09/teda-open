"""导出 L2 至 L4 每日反馈统计和交互报告。"""

import argparse
import csv
import json
import re
from collections import Counter, defaultdict
from dataclasses import replace
from datetime import date
from decimal import Decimal
from itertools import product
from pathlib import Path

from feedback_snapshot import RETENTION_DAYS, Snapshot, observed_handling, parse_day, read_asks, read_updates
from feedback_stats import MAX_SAFE_COUNT, RESOLVED, SCORED_LAYERS, USER_DECISION, handling_counts, read_facts


TEMPLATE = Path(__file__).with_suffix(".html")
MARKER = "__TEDA_DAILY_JSON__"
DIMENSIONS = ("day", "industry", "profession", "layer", "owner", "category")
PRIORITY_DIMENSIONS = (*DIMENSIONS, "receiverLayer", "receiverProfession", "receiverOwner")
LINK_DIMENSIONS = ("day", "industry", "profession", "owner")
LINK_HEADER = ("batch", *LINK_DIMENSIONS, "count")
BSP_LINK_HEADER = ("batch", "day", "bsp_id", "bsp_revision", *LINK_DIMENSIONS[1:], "count")
DIRECTED_LINK_HEADER = (*LINK_HEADER, "direction")
BSP_DIRECTED_LINK_HEADER = (*BSP_LINK_HEADER, "direction")
LINK_DIRECTIONS = {"incoming", "outgoing"}
METRICS = (
    "n", "scored", "applicable", "mean", "resolved", "sent", "immediate",
    "final", "open", "failed",
)
BEHAVIOR_COUNTS = ("direct", "assisted", USER_DECISION)
ASK_COUNTS = ("ask_started", "asked")
ROW_DIMENSIONS = (*DIMENSIONS, "decisionType")


def bsp_catalog(issues):
    bindings = defaultdict(set)
    for facts in issues.values():
        fact = facts[0]
        if fact.bsp_id is not None:
            bindings[fact.industry].add(fact.binding)
    return bindings


def binding_tags(binding, candidates):
    if len(candidates) > 1:
        return {"bspId": binding[0], "bspRevision": binding[1]}
    return {}


def build_payload(batch, issues):
    payload, _ = build_report(batch, issues)
    return payload


def build_report(batch, issues, *, snapshot=None, updates=None, asks=None):
    groups = defaultdict(list)
    handoffs = defaultdict(list)
    priority_counts = defaultdict(Counter)
    dates = []
    bsp_by_industry = bsp_catalog(issues)
    visible_bindings = set()
    first_day = snapshot.first_day if snapshot is not None else None
    for issue_id, facts in issues.items():
        update = updates.get(issue_id) if updates else None
        for index, fact in enumerate(facts):
            dates.append(fact.day)
            if snapshot is not None and not first_day <= fact.day < snapshot.as_of:
                continue
            if fact.bsp_id is not None:
                visible_bindings.add((fact.industry, *fact.binding))
            if fact.layer not in SCORED_LAYERS:
                continue
            day = fact.day.isoformat()
            ask_days = asks.get((issue_id, fact.layer)) if asks is not None else None
            fact, handoff = observed_handling(facts, index, snapshot, update, ask_days)
            projections = [(None, fact)]
            projections.extend(
                (kind, replace(fact, score=rating.score, applicable=rating.applicable))
                for kind, rating in fact.decision_scores
            )
            subjects = ((None, None), (fact.profession, None), (fact.profession, fact.owner))
            for (profession, owner), category, (decision_type, projection) in product(
                subjects, (None, fact.category), projections,
            ):
                key = day, fact.industry, profession, fact.layer, owner, category, decision_type, *fact.binding
                groups[key].append(projection)
                if handoff is not None:
                    handoffs[key].append(handoff)

            if fact.outcome not in RESOLVED and fact.outcome != USER_DECISION:
                receiver = handoff.receiver if handoff else None
                key = (
                    day, fact.industry, fact.profession, fact.layer, fact.owner, fact.category,
                    receiver.layer if receiver else None,
                    receiver.profession if receiver else None,
                    receiver.owner if receiver else None,
                    *fact.binding,
                )
                outcome = "escalatedResolved" if handoff and handoff.final_resolved else "unresolved"
                priority_counts[key][outcome] += 1

    days = []
    if dates:
        start, end = min(dates).toordinal(), max(dates).toordinal()
        if snapshot is not None:
            start = max(start, first_day.toordinal())
            end = min(end, snapshot.as_of.toordinal() - 1)
        days = [date.fromordinal(day).isoformat() for day in range(start, end + 1)]

    def sort_key(group):
        return tuple(value or "" for value in group)

    rows = []
    snapshot_columns = []
    for key in sorted(groups, key=sort_key):
        facts = groups[key]
        counts = handling_counts(facts, handoffs[key])
        if counts["ask_started"] is not None and counts["ask_started"] > MAX_SAFE_COUNT:
            raise ValueError(f"{key[0]} {key[1]} 的求助发起总数超出浏览器安全整数范围")
        if counts["mean"] is not None:
            counts["mean"] = float(counts["mean"])
        rows.append({
            **dict(zip(ROW_DIMENSIONS, key)),
            **binding_tags(key[-2:], bsp_by_industry.get(key[1], ())),
            **{metric: counts[metric] for metric in (*METRICS, *BEHAVIOR_COUNTS, *ASK_COUNTS)},
        })
        if snapshot is not None:
            snapshot_columns.append({
                "status": "final" if snapshot.is_final(facts[0].day) else "preview",
                "score_sum": sum((fact.score for fact in facts if fact.score is not None), Decimal(0)),
            })
    priorities = [
        {**dict(zip(PRIORITY_DIMENSIONS, key)),
         **binding_tags(key[-2:], bsp_by_industry.get(key[1], ())),
         "unresolved": priority_counts[key]["unresolved"],
         "escalatedResolved": priority_counts[key]["escalatedResolved"]}
        for key in sorted(priority_counts, key=sort_key)
    ]
    payload = {
        "batch": batch or "", "days": days, "rows": rows, "priorities": priorities,
        "bsp": [{"industry": industry, "id": bsp_id, "revision": revision}
                for industry, bsp_id, revision in sorted(visible_bindings)],
        "links": [],
    }
    if snapshot is not None:
        payload["snapshot"] = snapshot.metadata()
    return payload, snapshot_columns


def read_links(path, batch, issues):
    """读取与反馈责任事实独立计量的逐日委托次数。"""
    start = min((facts[0].day for facts in issues.values()), default=None)
    end = max((facts[-1].day for facts in issues.values()), default=None)
    bsp_by_industry = bsp_catalog(issues)
    catalog = defaultdict(set)
    for facts in issues.values():
        for fact in facts:
            if fact.layer == "L2":
                catalog["outgoing", fact.industry, fact.profession, fact.owner].add(fact.binding)
            elif fact.layer == "L3":
                catalog["incoming", fact.industry, fact.profession, ""].add(fact.binding)
    counts = {}
    totals_by_profession = Counter()
    with path.open(encoding="utf-8-sig", newline="") as source:
        rows = csv.reader(source, strict=True)
        header = tuple(next(rows, []))
        if header not in (LINK_HEADER, BSP_LINK_HEADER, DIRECTED_LINK_HEADER, BSP_DIRECTED_LINK_HEADER):
            raise ValueError("委托 CSV 表头应为 " + ",".join(LINK_HEADER))
        directed = "direction" in header
        has_binding = "bsp_id" in header
        for row in rows:
            location = f"委托 CSV 第 {rows.line_num} 行"
            if len(row) != len(header):
                raise ValueError(f"{location}字段数与表头不符")
            record = dict(zip(header, (value.strip() for value in row)))
            row_batch, day, industry, profession, owner, count = (record[field] for field in LINK_HEADER)
            direction = record.get("direction", "outgoing")
            if not row_batch or row_batch != batch:
                raise ValueError(f"{location}批次与反馈事实不一致")
            link_day = parse_day(day, location)
            if start is None or not start <= link_day <= end:
                raise ValueError(f"{location}日期超出反馈批次范围")
            if direction not in LINK_DIRECTIONS:
                raise ValueError(f"{location}direction 须为 incoming 或 outgoing")
            if not industry or not profession or (direction == "outgoing" and not owner):
                raise ValueError(f"{location}行业和职业不能为空，下游委托主体不能为空")
            if direction == "incoming" and owner:
                raise ValueError(f"{location}上游委托的 owner 须为空")
            candidates = catalog.get((direction, industry, profession, owner), set())
            if has_binding:
                binding = record["bsp_id"], record["bsp_revision"]
                if not all(binding):
                    raise ValueError(f"{location}BSP 标识和修订不能为空")
            else:
                if len(candidates) > 1:
                    raise ValueError(f"{location}无法唯一确定 BSP 修订，请填写 bsp_id 和 bsp_revision")
                binding = next(iter(candidates), None)
            if binding not in candidates:
                layer = "L3" if direction == "incoming" else "L2"
                raise ValueError(f"{location}委托归属不在本批 {layer} 目录")
            count = count.lstrip("0")
            if not re.fullmatch(r"[1-9][0-9]*", count):
                raise ValueError(f"{location}委托次数须为正整数")
            key = day, industry, profession, owner, direction, *binding
            if key in counts:
                raise ValueError(f"{location}重复记录同日同一行业、职业和主体的委托次数")
            if len(count) > len(str(MAX_SAFE_COUNT)):
                raise ValueError(f"{location}单职业的全批委托总数超出浏览器安全整数范围")
            count = int(count)
            totals_by_profession[direction, profession] += count
            if totals_by_profession[direction, profession] > MAX_SAFE_COUNT:
                raise ValueError(f"{location}单职业的全批委托总数超出浏览器安全整数范围")
            counts[key] = count
    return [
        {**dict(zip((*LINK_DIMENSIONS, "direction") if directed else LINK_DIMENSIONS, key)),
         **binding_tags(key[-2:], bsp_by_industry.get(key[1], ())), "count": counts[key]}
        for key in sorted(counts)
    ]


def render_html(template, payload):
    if template.count(MARKER) != 1:
        raise ValueError("HTML 模板须恰有一个每日数据标记")
    # Even JSON in a script element must not contain a literal closing tag.
    separators = (",", ":") if "snapshot" in payload else None
    data = json.dumps(payload, ensure_ascii=False, allow_nan=False, separators=separators)
    for char in "<>&\u2028\u2029":
        data = data.replace(char, f"\\u{ord(char):04x}")
    return template.replace(MARKER, data)


def check_paths(*, inputs=(), outputs):
    paths = [path.resolve() for path in (*inputs, *outputs)]
    for index, path in enumerate(paths):
        if path in paths[:index] or (path.exists() and any(
            previous.exists() and path.samefile(previous) for previous in paths[:index]
        )):
            raise ValueError("输入、输出和模板须使用不同文件")
    for path in paths[:len(inputs)]:
        if not path.is_file():
            raise ValueError(f"输入或模板须为已存在的普通文件：{path}")
    for path in paths[len(inputs):]:
        if not path.parent.is_dir() or (path.exists() and not path.is_file()):
            raise ValueError(f"输出须为存在目录中的普通文件：{path}")


def export(input_path, html_path, csv_path, *, template_path=TEMPLATE, links_path=None,
           as_of=None, retention_days=90, updates_path=None, asks_path=None):
    if updates_path is not None and as_of is None:
        raise ValueError("结论更新须与 --as-of 一起使用")
    if retention_days not in RETENTION_DAYS:
        raise ValueError("保留天数须为 90、180 或 360")
    snapshot = Snapshot(parse_day(as_of, "报告日"), retention_days) if as_of is not None else None
    inputs = tuple(
        path for path in (input_path, template_path, links_path, updates_path, asks_path) if path is not None
    )
    check_paths(inputs=inputs, outputs=(html_path, csv_path))
    batch, issues = read_facts(input_path, dated=True)
    updates = read_updates(updates_path, batch, issues) if updates_path is not None else None
    asks = read_asks(asks_path, batch, issues) if asks_path is not None else None
    payload, snapshot_columns = build_report(batch, issues, snapshot=snapshot, updates=updates, asks=asks)
    if links_path is not None:
        links = read_links(links_path, batch, issues)
        if snapshot is not None:
            retained_days = set(payload["days"])
            links = [link for link in links if link["day"] in retained_days]
            retained_bindings = {(entry["industry"], entry["id"], entry["revision"]) for entry in payload["bsp"]}
            retained_bindings.update(
                (link["industry"], link["bspId"], link["bspRevision"]) for link in links if "bspId" in link
            )
            payload["bsp"] = [{"industry": industry, "id": bsp_id, "revision": revision}
                              for industry, bsp_id, revision in sorted(retained_bindings)]
        payload["links"] = links
    document = render_html(template_path.read_text(encoding="utf-8"), payload)
    bindings = {entry["industry"]: entry for entry in payload["bsp"]}
    extra_fields = ()
    if snapshot is not None or len(bindings) < len(payload["bsp"]) or any(
        row["decisionType"] or row[USER_DECISION] or "bspId" in row for row in payload["rows"]
    ):
        extra_fields = ("decision_type", *BEHAVIOR_COUNTS)
    if asks is not None or any(row["ask_started"] is not None for row in payload["rows"]):
        extra_fields += ASK_COUNTS
    if snapshot is not None:
        extra_fields += ("status", "score_sum")
    with csv_path.open("w", encoding="utf-8", newline="") as target:
        writer = csv.DictWriter(target, fieldnames=("batch", "day", "bsp_id", "bsp_revision",
                                                     *DIMENSIONS[1:], *METRICS, *extra_fields))
        writer.writeheader()
        for index, row in enumerate(payload["rows"]):
            binding = bindings.get(row["industry"], {})
            fields = {
                **row, "batch": payload["batch"], "decision_type": row["decisionType"],
                "bsp_id": row.get("bspId", binding.get("id")),
                "bsp_revision": row.get("bspRevision", binding.get("revision")),
            }
            if snapshot is not None:
                fields.update(snapshot_columns[index])
            writer.writerow({field: fields[field] for field in writer.fieldnames})
    html_path.write_text(document, encoding="utf-8")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("input", type=Path, help="带承接日期的反馈责任事实 CSV")
    parser.add_argument("--links", type=Path, help="与反馈批次对应的逐日委托次数 CSV")
    parser.add_argument("--as-of", metavar="YYYY-MM-DD", help="生成指定报告日的预览与定稿快照")
    parser.add_argument("--retention-days", type=int, choices=RETENTION_DAYS, default=90,
                        help="快照保留天数，默认 90")
    parser.add_argument("--updates", type=Path, help="与反馈批次对应的结论更新 CSV，须同时指定 --as-of")
    parser.add_argument("--asks", type=Path, help="与反馈批次对应的完整脱敏求助流水 CSV")
    parser.add_argument("--html", type=Path, required=True)
    parser.add_argument("--csv", type=Path, required=True)
    args = parser.parse_args()
    try:
        export(args.input, args.html, args.csv, links_path=args.links, as_of=args.as_of,
               retention_days=args.retention_days, updates_path=args.updates, asks_path=args.asks)
    except (OSError, ValueError, csv.Error) as error:
        parser.exit(1, f"导出失败：{error}\n")


if __name__ == "__main__":
    main()
