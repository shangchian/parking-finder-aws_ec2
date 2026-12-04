"""Check the cost assumptions and regenerate the management PDF locally."""
import argparse
import fcntl
import hashlib
import json
import os
import sys
from datetime import date, datetime, timedelta, timezone
from pathlib import Path
from tempfile import NamedTemporaryFile

sys.dont_write_bytecode = True
from model import load
from impact import changed_parameters, parameter_values, pdf_summary, report, scenario_totals
from source_parameters import parameter_warnings


HERE = Path(__file__).resolve().parent
REPO = HERE.parents[1]
WORKSPACE = REPO.parent
OUTPUT = (WORKSPACE if (WORKSPACE / "App").is_dir() else REPO) / "output" / "pdf"
PREFIX = "ParkingFinder_全臺停車服務營運成本估算_"
MARKER = b"parkingfinder-cost-inputs-"
MANIFEST = HERE / "implementation.json"
ACCEPTED = HERE / "accepted.json"
IMPACT = HERE / "impact.md"


def hash_fields(fields):
    digest = hashlib.sha256()
    for field in fields:
        digest.update(len(field).to_bytes(8, "big"))
        digest.update(field)
    return digest.hexdigest()


def code_signature(patterns):
    files, missing = {}, []
    for pattern in patterns:
        repo, relative = pattern.split("/", 1)
        base = {"AWS-EC2": REPO, "App": WORKSPACE / "App"}[repo]
        matches = [p for p in base.glob(relative) if p.is_file()]
        if not matches:
            missing.append(pattern)
        for file in matches:
            files[f"{repo}/{file.relative_to(base).as_posix()}"] = file
    fields = []
    for name, file in sorted(files.items()):
        fields.extend((name.encode(), file.read_bytes()))
    return hash_fields(fields), missing


def review(budget, as_of, baseline):
    warnings, due_dates, observed, changed = [], [], {}, {}
    for entry in budget.config["reviews"].values():
        verified = date.fromisoformat(entry["verified_on"])
        due = verified + timedelta(days=int(entry["review_days"]))
        due_dates.append(due)
        if verified > as_of:
            warnings.append(f'{entry["name"]}：查核日期 {verified} 晚於估算日期。')
        elif as_of >= due:
            warnings.append(f'{entry["name"]}：{due} 已到複核日，上次核對 {verified}。')
    for name, group in baseline.items():
        observed[name], missing = code_signature(group["paths"])
        if missing:
            warnings.append(f'{name}：無法核對 {", ".join(missing)}。')
        elif observed[name] != group["sha256"]:
            fields = "、".join(group.get("parameters", ()))
            warnings.append(f'{name}：程式已變更，請核對 {group["affects"]}。 {fields}')
            changed[name] = observed[name]
        warnings.extend(parameter_warnings(group, budget.config, WORKSPACE))
    return warnings, min(due_dates), observed, changed


def fingerprint(inputs, observed, warnings, manifest_bytes=None):
    fields = [inputs.read_bytes()]
    for name in ("model.py", "render.py", "budget.py", "impact.py", "source_parameters.py"):
        fields.append((HERE / name).read_bytes())
    fields.append(MANIFEST.read_bytes() if manifest_bytes is None else manifest_bytes)
    fields.append(json.dumps([observed, warnings], sort_keys=True, ensure_ascii=False).encode())
    return hash_fields(fields)


def latest(as_of):
    candidates = []
    for path in OUTPUT.glob(f"{PREFIX}????-??-??.pdf"):
        try:
            issue = date.fromisoformat(path.stem[len(PREFIX):])
        except ValueError:
            continue
        if issue <= as_of:
            candidates.append((issue, path))
    return max(candidates)[1] if candidates else OUTPUT / f"{PREFIX}{as_of}.pdf"


def pdf_renderer():
    try:
        from render import render
    except ModuleNotFoundError as error:
        if error.name != "reportlab" and not (error.name or "").startswith("reportlab."):
            raise
        bundled = Path.home() / ".cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3"
        if bundled.is_file() and bundled.resolve() != Path(sys.executable).resolve():
            os.execv(str(bundled), [str(bundled), str(HERE / "budget.py"), *sys.argv[1:]])
        raise ValueError("產生 PDF 需要 ReportLab，請參考本目錄 README 的安裝方式。") from error
    return render


def export(budget, output, as_of, tag, warnings, state=None):
    render = pdf_renderer()
    if output.suffix.lower() != ".pdf":
        raise ValueError("輸出路徑必須是 PDF 檔。")
    output.parent.mkdir(parents=True, exist_ok=True)
    with NamedTemporaryFile(dir=output.parent, suffix=".pdf", delete=False) as tmp:
        stage = Path(tmp.name)
    try:
        render(budget, stage, as_of, fingerprint=tag, review_messages=warnings,
               change_summary=pdf_summary(state) if state else None)
        data = stage.read_bytes()
        if not data.startswith(b"%PDF-") or MARKER + tag.encode() not in data:
            raise ValueError("新 PDF 的版本標記驗證失敗。")
        stage.chmod((output.stat().st_mode & 0o777) if output.exists() else 0o644)
        os.replace(stage, output)
    finally:
        stage.unlink(missing_ok=True)


def json_bytes(data):
    return (json.dumps(data, indent=2, ensure_ascii=False) + "\n").encode()


def write_if_changed(path, data):
    if path.is_file() and path.read_bytes() == data:
        return
    with NamedTemporaryFile(dir=path.parent, delete=False) as tmp:
        stage = Path(tmp.name)
        try:
            tmp.write(data)
            tmp.flush()
            stage.chmod((path.stat().st_mode & 0o777) if path.exists() else 0o644)
            os.replace(stage, path)
        finally:
            stage.unlink(missing_ok=True)


def valid_artifacts(state, path):
    if not path.is_file():
        return False
    data = path.read_bytes()
    return (data.startswith(b"%PDF-") and data.rstrip().endswith(b"%%EOF")
            and MARKER + state["fingerprint"].encode() in data
            and hashlib.sha256(data).hexdigest() == state["pdf_sha256"])


def notes_by_group(raw, required, allowed):
    notes = {}
    for item in raw:
        name, sep, note = item.partition("=")
        name, note = name.strip(), note.strip()
        if not sep or not note or name not in allowed or name in notes:
            raise ValueError("--review 需要已列出的群組名稱與非空依據，且每組只列一次")
        notes[name] = note
    missing = sorted(required - notes.keys())
    if missing:
        for group in missing:
            print(f"待核對｜{group}。核對參數後傳入 --review '{group}=參數與依據'。")
        return None
    return notes


def workflow(args, budget, baseline):
    if args.inputs.resolve() != (HERE / "inputs.json").resolve() or args.output is not None:
        raise ValueError("sync 與 release-check 使用此工作區的 inputs.json 及預設 PDF。情境演練請複製到隔離工作區。")
    accepted = json.loads(ACCEPTED.read_bytes()) if ACCEPTED.is_file() else None
    if accepted is None and not args.initialize:
        print("缺少 accepted.json。請從版本控制還原既有基準；首次建立可執行 sync --initialize。")
        return 1
    if accepted is not None and (args.initialize or accepted["version"] != 1):
        raise ValueError("既有基準不允許重新初始化或使用未知格式")
    if accepted and date.fromisoformat(accepted["as_of"]) > args.as_of:
        raise ValueError("指定日期早於已確認基準。歷史試算請在隔離副本進行。")
    initial_warnings, _, observed, changed = review(budget, args.as_of, baseline)
    prior = accepted["groups"] if accepted else {name: group["sha256"] for name, group in baseline.items()}
    required = {name for name in prior.keys() | observed.keys() if prior.get(name) != observed.get(name)}
    required.update(changed)
    notes = notes_by_group(args.review, required, prior.keys() | observed.keys())
    for name in sorted(required):
        if name in baseline:
            print(f"核對參數｜{name}　{baseline[name]['affects']}　{'、'.join(baseline[name].get('parameters', ()))}")
    if notes is None:
        for message in initial_warnings:
            print(f"待核對｜{message}")
        return 1
    for name in changed:
        baseline[name]["sha256"] = observed[name]
    warnings, _, confirmed, _ = review(budget, args.as_of, baseline)
    if warnings or confirmed != observed:
        for message in warnings:
            print(f"待核對｜{message}")
        if confirmed != observed:
            print("實作在核對期間改變，請再次執行。")
        return 1
    manifest_data = json_bytes(baseline) if changed else MANIFEST.read_bytes()
    tag = fingerprint(args.inputs, observed, warnings, manifest_data)
    totals = scenario_totals(budget)
    parameters = parameter_values(budget.config)
    same = (accepted is not None and accepted["fingerprint"] == tag and accepted["groups"] == observed
            and accepted["current"] == totals and accepted["parameters"] == parameters)
    issue = date.fromisoformat(accepted["as_of"]) if same else args.as_of
    current_path = OUTPUT / f"{PREFIX}{issue}.pdf"
    pdf_ok = same and valid_artifacts(accepted, current_path)
    if args.action == "release-check":
        if not same:
            print("發版待核對｜估算參數、工具或實作與已確認基準不同。請執行 sync。")
            return 1
        if not pdf_ok:
            print(f"發版待核對｜PDF 遺失、版本不同或檔案不完整。請執行 sync。{current_path}")
            return 1
        if not IMPACT.is_file() or IMPACT.read_text(encoding="utf-8") != report(accepted):
            print("發版待核對｜impact.md 與已確認的差額不同。請執行 sync。")
            return 1
        print(f"發版成本檢查通過｜{current_path.resolve()}\n{IMPACT}\n\n{report(accepted)}")
        return 0

    state = accepted if same else {
        "version": 1, "as_of": args.as_of.isoformat(), "fingerprint": tag, "groups": observed,
        "parameters": parameters, "previous": accepted["current"] if accepted else None,
        "current": totals, "notes": notes,
        "input_changes": changed_parameters(accepted["parameters"], parameters) if accepted else {},
    }
    # Only advance the comparison baseline after both artifacts have been written.
    # Repeating sync on the same version keeps its original before/after comparison.
    if not pdf_ok:
        export(budget, current_path, issue, tag, [], state)
        state["pdf_sha256"] = hashlib.sha256(current_path.read_bytes()).hexdigest()
    impact = report(state)
    write_if_changed(MANIFEST, manifest_data)
    write_if_changed(IMPACT, impact.encode())
    write_if_changed(ACCEPTED, json_bytes(state))
    print(f"成本核對完成｜{current_path.resolve()}\n{IMPACT}\n\n{impact}")
    return 0


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["check", "pdf", "sync", "release-check"])
    parser.add_argument("--inputs", type=Path, default=HERE / "inputs.json")
    parser.add_argument("--as-of", type=date.fromisoformat,
                        default=datetime.now(timezone(timedelta(hours=8))).date(),
                        help="估算日期 YYYY-MM-DD，預設臺灣今天")
    parser.add_argument("--output", type=Path, help="指定要檢查或產生的 PDF")
    parser.add_argument("--review", action="append", default=[], metavar="群組=依據",
                        help="sync 時記錄已核對的實作、對應參數與依據，可重複")
    parser.add_argument("--initialize", action="store_true", help="sync 時首次建立已確認成本基準")
    args = parser.parse_args()
    if (args.review or args.initialize) and args.action != "sync":
        parser.error("--review 與 --initialize 僅供 sync 使用")
    try:
        # Serialize readers and writers on the directory inode without creating a lock file.
        fd = os.open(HERE, os.O_RDONLY)
        fcntl.flock(fd, fcntl.LOCK_EX if args.action in ("pdf", "sync") else fcntl.LOCK_SH)
        budget = load(args.inputs)
        for scenario in budget.scenarios:
            for reminders in (False, True):
                budget.calc(scenario, reminders)
        baseline = json.loads(MANIFEST.read_bytes())
        if args.action in ("sync", "release-check"):
            return workflow(args, budget, baseline)
        warnings, due, observed, changed = review(budget, args.as_of, baseline)
        tag = fingerprint(args.inputs, observed, warnings)
        print(f"估算日期 {args.as_of}，最近一個複核日 {due}。")
        for message in warnings:
            print(f"待核對｜{message}")
        for name, signature in changed.items():
            print(f"  {name} 現況 SHA-256  {signature}")
        if args.action == "pdf":
            path = args.output or OUTPUT / f"{PREFIX}{args.as_of}.pdf"
            accepted = json.loads(ACCEPTED.read_bytes()) if ACCEPTED.is_file() else None
            matching = accepted if accepted and accepted["fingerprint"] == tag else None
            export(budget, path, args.as_of, tag, warnings, matching)
            print(f"已產生{'（待核對）' if warnings else ''} {path.resolve()}")
        else:
            path = args.output or latest(args.as_of)
            if not path.exists() or MARKER + tag.encode() not in path.read_bytes():
                print(f"PDF 待重建｜{path}，請執行 pdf。")
                return 1
            print(f"PDF 與現行參數及模型一致｜{path.resolve()}")
        return 1 if args.action == "check" and warnings else 0
    except (ValueError, KeyError, TypeError, OSError, ArithmeticError) as error:
        print(f"無法完成｜{error}", file=sys.stderr)
        return 2
    finally:
        if "fd" in locals():
            os.close(fd)


if __name__ == "__main__":
    sys.exit(main())
