import contextlib
import gzip
import io
import json
from pathlib import Path
import runpy
import tempfile
import unittest
import urllib.error
import urllib.request
from unittest.mock import patch


sync = runpy.run_path(str(Path(__file__).parent / "tdx-tainan" / "sync.py"))
shared = sync["shared"]


class SharedSyncTest(unittest.TestCase):
    def test_feed_and_recovery_match_import_ack(self):
        with tempfile.TemporaryDirectory() as tmp:
            archive = shared.Archive(Path(tmp), "unused")
            first = b'{"layer":"spot","snapshot":{"revision":1}}\n'
            second = first.replace(b'"revision":1', b'"revision":2')
            road = b'{"layer":"segment","snapshot":{}}\n'
            archive.stage("spot", first)  # Interrupted before receiving commit result.
            importer = type("Import", (), {})()
            importer.stdin = io.BytesIO()
            importer.stderr = io.BytesIO(b"[layer=spot] [INFO] Tainan imported 3 map records\n"
                                         b"[layer=spot] [WARN] TDX snapshot rejected: old\n"
                                         b"[layer=segment] [INFO] Tainan imported 1 map records\n")
            published = []

            def publish(path):
                published.append(path.read_bytes())
                path.unlink()

            with patch.object(archive, "publish", publish), contextlib.redirect_stderr(io.StringIO()) as log:
                sync["forward"]([second, road], importer, archive)
            self.assertEqual(importer.stdin.getvalue(), first + second + road)
            self.assertEqual(published, [first, road])
            commits = [json.loads(x) for x in log.getvalue().splitlines() if '"tdx.import_result"' in x]
            self.assertEqual([(x["stream_seq"], x["outcome"]) for x in commits], [(1, "rejected"), (2, "committed")])
            self.assertIsNone(archive.pending("spot"))

    def test_stage_failure_keeps_map_live_and_blocks_later_history(self):
        with tempfile.TemporaryDirectory() as tmp:
            archive = shared.Archive(tmp, "unused")
            spot = b'{"layer":"spot","snapshot":{}}\n'
            importer = type("Import", (), {})()
            importer.stdin = io.BytesIO()
            importer.stderr = io.BytesIO(b"[layer=spot] [INFO] Tainan imported 3 map records\n" * 2)
            with patch.object(archive, "stage", side_effect=OSError("space")) as stage:
                with contextlib.redirect_stderr(io.StringIO()) as log:
                    sync["forward"]([spot, spot], importer, archive)
            self.assertEqual(importer.stdin.getvalue(), spot + spot)
            self.assertEqual(stage.call_count, 1)
            self.assertEqual(log.getvalue().count("tdx.shared_unarchived_commit"), 2)
            self.assertFalse(shared.Archive(tmp, "unused").continuous("spot"))
            self.assertTrue(archive.continuous("segment"))

    def test_loopback_closed_range_and_disk_bound(self):
        with tempfile.TemporaryDirectory() as tmp:
            archive = shared.Archive(Path(tmp), "unused")
            directory = archive.root / "spot"
            for n in range(1, 4):
                (directory / f"{n}.json.gz").write_bytes(gzip.compress(f"payload {n}".encode()))
            with patch.dict(shared.COMPRESSED_LIMIT, {"spot": 1}):
                archive.trim("spot")
            server = archive.http(0)
            try:
                self.assertEqual(server.server_address[0], "127.0.0.1")
                base = "http://127.0.0.1:" + str(server.server_port)
                with urllib.request.urlopen(base + "/spot/3.json") as response:
                    self.assertEqual(response.headers["Content-Encoding"], "gzip")
                    self.assertEqual(gzip.decompress(response.read()), b"payload 3")
                for path, expected in [("/spot/1.json", 410), ("/spot/4.json", 404), ("/spot/3.ready", 404)]:
                    with self.assertRaises(urllib.error.HTTPError) as exc:
                        urllib.request.urlopen(base + path)
                    self.assertEqual(exc.exception.code, expected)
                    exc.exception.close()
                archive.continuity("spot", False)
                with self.assertRaises(urllib.error.HTTPError) as exc:
                    urllib.request.urlopen(base + "/spot/4.json")
                self.assertEqual(exc.exception.code, 503)
                exc.exception.close()
            finally:
                server.shutdown()
                server.server_close()
