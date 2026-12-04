"""Build a management cost comparison from two complete sets of estimates."""
from collections import defaultdict
from decimal import Decimal

from model import fmt


def scenario_totals(budget):
    rows = []
    for scenario in budget.scenarios:
        for mode, reminders in (("map", False), ("reroute", True)):
            result = budget.calc(scenario, reminders)
            rows.append({
                "scope": scenario["scope"], "mau": int(scenario["mau"]), "host": scenario["host"],
                "name": budget.scopes[scenario["scope"]].name, "mode": mode,
                "monthly": str(result["total"]), "annual": str(result["annual"]),
            })
    return rows


def parameter_values(config):
    """Store assumption values in the reviewed baseline so edits remain auditable."""
    fields = {}

    def visit(path, value):
        if isinstance(value, dict):
            for key, child in value.items():
                visit(f"{path}.{key}" if path else key, child)
        elif isinstance(value, list):
            for index, child in enumerate(value):
                visit(f"{path}[{index}]", child)
        else:
            fields[path] = str(value)

    visit("", {k: v for k, v in config.items() if k != "reviews"})
    return fields


def changed_parameters(before, after):
    return {key: [before.get(key), after.get(key)]
            for key in sorted(before.keys() | after.keys()) if before.get(key) != after.get(key)}


def compare(before, after):
    # Match exact hosts first. A single remaining pair is a replacement host.
    # This also handles multiple alternatives for the same scope and MAU.
    groups = defaultdict(lambda: ({}, {}))
    for side, rows in enumerate((before, after)):
        for row in rows:
            hosts = groups[(row["scope"], row["mau"], row["mode"])][side]
            if row["host"] in hosts:
                raise ValueError("情境、MAU、機型和模式的組合重複")
            hosts[row["host"]] = row
    pairs = []
    for old, new in groups.values():
        for host in list(old):
            if host in new:
                pairs.append((old.pop(host), new.pop(host)))
        if len(old) == len(new) == 1:
            pairs.append((next(iter(old.values())), next(iter(new.values()))))
        else:
            pairs.extend((row, None) for row in old.values())
            pairs.extend((None, row) for row in new.values())
    return pairs


def signed(value):
    if value == 0:
        return "0.00"
    sign = "+" if value > 0 else "−"
    if abs(value) < Decimal("0.005"):
        return f"{sign}<0.01"
    return sign + fmt(abs(value), 2)


def cell(value):
    if value is None:
        return "—"
    return str(value).replace("|", r"\|").replace("\r", " ").replace("\n", " ")


def difference_rows(state):
    initial = state["previous"] is None
    rows, unchanged = [], 0
    for old, new in compare(state["previous"] or [], state["current"]):
        row = new or old
        mode = {"map": "只看地圖", "reroute": "開啟改道"}[row["mode"]]
        label = f"{row['name']}（{row['host']}）"
        if old and new and old["host"] != new["host"]:
            label = f"{row['name']}（{old['host']} → {new['host']}）"
        if not initial and not (old and new):
            mode += "（新增）" if new else "（移除）"
        costs, changed = [], False
        for period in ("monthly", "annual"):
            a = Decimal(old[period]) if old else None
            b = Decimal(new[period]) if new else None
            delta = b - a if old and new else None
            changed |= a != b
            costs.extend((fmt(a, 2) if old else "—", fmt(b, 2) if new else "—",
                          signed(delta) if delta is not None else "—"))
        if not initial and not changed and old["host"] == new["host"]:
            unchanged += 1
            continue
        rows.append([label, f"{row['mau']:,}", mode, *costs])
    return rows, unchanged


def pdf_summary(state):
    if state["previous"] is None:
        return None
    rows, unchanged = difference_rows(state)
    return {"rows": [[*row[:3], row[5], row[8]] for row in rows], "unchanged": unchanged}


def report(state):
    lines = [
        "# ParkingFinder 營運成本差額", "",
        f"估算日 {state['as_of']}。金額單位為新臺幣，月費和年費以未捨入總額各自計算差額。",
        "Apple 會員年費已包含在總額內。", "",
    ]
    if state["previous"] is None:
        lines.extend(["這是首次建立的比較基準。下次核對將與下表的金額比較。", ""])
    if state["notes"]:
        lines.extend(["## 實作核對依據", ""])
        lines.extend(f"- **{cell(name)}**　{cell(note)}" for name, note in state["notes"].items())
        lines.append("")
    if state["input_changes"]:
        lines.extend(["## 調整的估算參數", "", "| 參數 | 原值 | 新值 |", "|---|---|---|"])
        for name, (old, new) in state["input_changes"].items():
            lines.append(f"| `{cell(name)}` | {cell(old)} | {cell(new)} |")
        lines.append("")

    rows, unchanged = difference_rows(state)
    if rows:
        table = ["| " + " | ".join(cell(value) for value in row) + " |" for row in rows]
        lines.extend(["## 情境月費與年費", "",
                      "| 情境（機型） | MAU | 使用模式 | 原月費 | 新月費 | 月費差額 | 原年費 | 新年費 | 年費差額 |",
                      "|---|---:|---|---:|---:|---:|---:|---:|---:|", *table, ""])
    if unchanged:
        lines.extend([f"共 {unchanged} 組情境與使用模式的月費差額為 NT$0.00，年費差額為 NT$0.00。", ""])
    return "\n".join(lines)
