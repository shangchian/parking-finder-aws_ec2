"""成本工作流程黑箱回歸。所有輸入、程式變更與 PDF 都只寫入暫存工作區。"""
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import unittest


SOURCE = Path(__file__).resolve().parent
WORKSPACE = SOURCE.parents[2]
TOOL_DIR = SOURCE.relative_to(WORKSPACE)
DAY = "2026-12-03"
MAP_SOURCE = Path("App/lib/provider/tdx_map_provider.dart")
TDX_SOURCE = Path("AWS-EC2/iot-parking/cmd/tools/tdx-tainan/main.go")


def write_json(path, contents):
    path.write_text(json.dumps(contents, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")


def set_fixture_poll_minutes(workspace, minutes):
    source = workspace / TDX_SOURCE
    text, count = re.subn(
        r"(&cache,\s*\*cacheFile,\s*os\.Stdout,\s*)(?:\d+\s*\*\s*)?"
        r"time\.(?:Second|Minute|Hour)(\s*\))",
        rf"\g<1>{minutes}*time.Minute\g<2>", source.read_text(encoding="utf-8"),
    )
    if count != 1:
        raise AssertionError("測試複本須能唯一定位採集排程的週期參數")
    source.write_text(text, encoding="utf-8")


def run_budget(workspace, action, *args, as_of=DAY):
    return subprocess.run(
        [sys.executable, str(workspace / TOOL_DIR / "budget.py"), action, "--as-of", as_of, *args],
        cwd=workspace, env={**os.environ, "PYTHONDONTWRITEBYTECODE": "1"},
        stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, timeout=60,
    )


class WorkflowTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        scratch = tempfile.TemporaryDirectory(prefix="parkingfinder-cost-fixture-")
        cls.addClassCleanup(scratch.cleanup)
        cls.fixture = Path(scratch.name)
        tool = cls.fixture / TOOL_DIR
        tool.mkdir(parents=True)
        for path in SOURCE.glob("*.py"):
            shutil.copy2(path, tool)
        manifest = json.loads((SOURCE / "implementation.json").read_text(encoding="utf-8"))
        for group in manifest.values():
            for pattern in group["paths"]:
                paths = [path for path in WORKSPACE.glob(pattern) if path.is_file()]
                if not paths:
                    raise AssertionError(f"受監測檔案遺失 {pattern}")
                for source in paths:
                    destination = cls.fixture / source.relative_to(WORKSPACE)
                    destination.parent.mkdir(parents=True, exist_ok=True)
                    shutil.copyfile(source, destination)
        write_json(tool / "implementation.json", manifest)
        inputs = json.loads((SOURCE / "inputs.json").read_text(encoding="utf-8"))
        # Set the fixture's own cadence, independently of future production settings.
        set_fixture_poll_minutes(cls.fixture, 1)
        inputs["tdx"]["poll_minutes"] = 1
        inputs["scenarios"] = [{"scope": "tainan", "mau": 1000, "host": "small"}]
        inputs["platform"].update(apple_annual_twd=3390, push_twd_per_send="0")
        inputs["usage"].update(trips_per_mau=4, occupied_fraction="0.20",
                               second_notice_fraction_of_occupied="0.25", push_retry_fraction="0.10")
        inputs["scopes"]["tainan"]["eligible_trip_fraction"] = 1
        for review in inputs["reviews"].values():
            review.update(verified_on=DAY, review_days=30)
        write_json(tool / "inputs.json", inputs)
        # Initialize against the copied sources, including any unreviewed local edits.
        # The production manifest and its approved signatures remain untouched.
        reviews = []
        for name in manifest:
            reviews.extend(("--review", f"{name}=隔離測試使用此複本作為比較起點"))
        result = run_budget(cls.fixture, "sync", "--initialize", *reviews)
        if result.returncode:
            raise AssertionError(result.stdout)

    def setUp(self):
        scratch = tempfile.TemporaryDirectory(prefix="parkingfinder-cost-case-")
        self.addCleanup(scratch.cleanup)
        self.workspace = Path(scratch.name)
        shutil.copytree(self.fixture, self.workspace, dirs_exist_ok=True)
        self.tool = self.workspace / TOOL_DIR
        self.report = self.tool / "impact.md"
        self.state = self.tool / "accepted.json"
        self.pdf, = (self.workspace / "output/pdf").glob("*.pdf")
        self.inputs = self.tool / "inputs.json"
        self.manifest = self.tool / "implementation.json"

    def run_cli(self, action, *args, success=True, as_of=DAY):
        result = run_budget(self.workspace, action, *args, as_of=as_of)
        self.assertEqual(result.returncode == 0, success, result.stdout)
        return result.stdout

    def published_files(self):
        return [p.read_bytes() for p in (self.state, self.report, self.pdf, self.manifest)]

    def review_args(self, source, note):
        manifest = json.loads(self.manifest.read_text(encoding="utf-8"))
        args = []
        for name, group in manifest.items():
            if any(source.match(pattern) for pattern in group["paths"]):
                args.extend(("--review", f"{name}={note}"))
        self.assertTrue(args, f"{source} 未列入變更監測")
        return args

    def test_unreviewed_source_blocks_publication_then_zero_cost_review_is_stable(self):
        self.run_cli("release-check")
        initial = self.published_files()
        with (self.workspace / MAP_SOURCE).open("a", encoding="utf-8") as stream:
            stream.write("\n// regression fixture\n")
        self.run_cli("sync", success=False)
        self.run_cli("release-check", success=False)
        self.assertEqual(initial, self.published_files())
        note = "地圖來源僅增註解，核對刷新頻率、讀取量、回應大小均相同"
        self.run_cli("sync", *self.review_args(MAP_SOURCE, note))
        self.run_cli("release-check")
        report = self.report.read_text(encoding="utf-8")
        self.assertIn(note, report)
        self.assertIn("月費差額為 NT$0.00，年費差額為 NT$0.00", report)
        self.assertNotEqual(initial[2], self.pdf.read_bytes())
        published = self.published_files()
        self.run_cli("sync")
        self.assertEqual(published, self.published_files())

    def test_monthly_and_annual_deltas_use_unrounded_amounts_for_both_modes(self):
        original = self.inputs.read_bytes()
        values = json.loads(original)
        values["platform"].update(apple_annual_twd=3391, push_twd_per_send="0.01")
        write_json(self.inputs, values)
        self.run_cli("release-check", success=False)
        self.run_cli("sync")
        self.run_cli("release-check")
        changed = self.report.read_text(encoding="utf-8")
        # Only trip reminders send 1,100 pushes. Apple adds NT$1 per year to both modes.
        self.assertRegex(changed, r"(?m)^\|[^\n]*只看地圖[^\n]*\+0\.08[^\n]*\+1\.00[^\n]*\|$")
        self.assertRegex(changed, r"(?m)^\|[^\n]*開啟改道[^\n]*\+11\.08[^\n]*\+133\.00[^\n]*\|$")
        self.run_cli("sync")
        self.assertEqual(changed, self.report.read_text(encoding="utf-8"))
        self.inputs.write_bytes(original)
        self.run_cli("sync")
        self.run_cli("release-check")
        reverted = self.report.read_text(encoding="utf-8")
        self.assertRegex(reverted, r"(?m)^\|[^\n]*只看地圖[^\n]*[−-]0\.08[^\n]*[−-]1\.00[^\n]*\|$")
        self.assertRegex(reverted, r"(?m)^\|[^\n]*開啟改道[^\n]*[−-]11\.08[^\n]*[−-]133\.00[^\n]*\|$")

    def test_added_and_removed_scenarios_have_no_fabricated_difference(self):
        values = json.loads(self.inputs.read_text(encoding="utf-8"))
        values["scenarios"][0]["mau"] = 2000
        write_json(self.inputs, values)
        self.run_cli("sync")
        self.run_cli("release-check")
        lines = self.report.read_text(encoding="utf-8").splitlines()
        for mau, label in (("1,000", "移除"), ("2,000", "新增")):
            for mode in ("只看地圖", "開啟改道"):
                row, = [line for line in lines if f"| {mau} | {mode}（{label}）" in line]
                cells = [cell.strip() for cell in row.strip("|").split("|")]
                self.assertEqual((cells[5], cells[8]), ("—", "—"))

    def test_shared_navigation_and_storage_sql_needs_both_reviews(self):
        initial = self.published_files()
        sql = Path("AWS-EC2/iot-parking/internal/tdx/watch_update.sql")
        with (self.workspace / sql).open("a", encoding="utf-8") as stream:
            stream.write("\n-- regression fixture\n")
        review = self.review_args(sql, "SQL 僅增註解，通知及資料表寫入量均維持原假設")
        self.assertEqual(len(review), 4, "此 SQL 應同時觸發導航／推播與資料保存核對")
        self.run_cli("sync", *review[:2], success=False)
        self.assertEqual(initial, self.published_files())
        self.run_cli("sync", *review)
        self.run_cli("release-check")
        report = self.report.read_text(encoding="utf-8")
        self.assertIn("導航與推播", report)
        self.assertIn("資料保存", report)

    def test_release_rejects_edited_artifacts_and_expired_reviews(self):
        initial = self.published_files()
        for path in (self.report, self.pdf):
            with self.subTest(artifact=path.name):
                original = path.read_bytes()
                path.write_bytes(original + b"\nchanged\n")
                edited = self.published_files()
                self.run_cli("release-check", success=False)
                self.assertEqual(edited, self.published_files())
                path.write_bytes(original)
        for action in ("sync", "release-check"):
            self.run_cli(action, as_of="2027-01-02", success=False)
        self.assertEqual(initial, self.published_files())
        self.run_cli("release-check")

    def test_review_cannot_override_tdx_interval_disagreement(self):
        initial = self.published_files()
        set_fixture_poll_minutes(self.workspace, 2)
        review = self.review_args(TDX_SOURCE, "固定週期由每分鐘改為每兩分鐘，核對 TDX 點數與級距")
        errors = self.run_cli("sync", *review, success=False)
        self.assertIn("poll_minutes", errors)
        self.assertEqual(initial, self.published_files())
        values = json.loads(self.inputs.read_text(encoding="utf-8"))
        values["tdx"]["poll_minutes"] = 2
        write_json(self.inputs, values)
        self.run_cli("sync", *review)
        self.run_cli("release-check")


if __name__ == "__main__":
    unittest.main()
