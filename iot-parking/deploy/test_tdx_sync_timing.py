import contextlib
import io
import json
from pathlib import Path
import runpy
import unittest


class ImportTimingTest(unittest.TestCase):
    def test_commits_and_rejections_follow_snapshot_order(self):
        report = runpy.run_path(str(Path(__file__).parent / "tdx-tainan" / "sync.py"))["log_import_results"]
        messages = [
            "unrelated importer output\n",
            "[INFO] Tainan imported 11 map records\n",
            "[WARN] TDX snapshot rejected: older Tainan snapshot\n",
            "[layer=spot] [INFO] Tainan imported 9 map records\n",
            "[layer=segment] [WARN] TDX snapshot rejected: incomplete Tainan feed\n",
        ]
        output = io.StringIO()
        with contextlib.redirect_stderr(output):
            report(messages)
        lines = output.getvalue().splitlines()
        self.assertEqual([line for line in lines if not line.startswith("{")],
                         [line.rstrip() for line in messages])
        events = [json.loads(line) for line in lines if line.startswith("{")]
        self.assertEqual([(event["stream_seq"], event["outcome"], event.get("map_rows")) for event in events],
                         [(1, "committed", 11), (2, "rejected", None), (3, "committed", 9),
                          (4, "rejected", None)])
        self.assertEqual([event.get("layer") for event in events], [None, None, "spot", "segment"])
        self.assertTrue(all(event["finished_unix_us"] > 0 for event in events))
