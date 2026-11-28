"""A long-running internal sender must renew rejected OAuth credentials."""
import importlib.util
import io
import json
from pathlib import Path
import unittest
from unittest.mock import MagicMock, patch
from urllib.error import HTTPError

spec = importlib.util.spec_from_file_location("push_sender", Path(__file__).with_name("push-sender.py"))
sender = importlib.util.module_from_spec(spec)
spec.loader.exec_module(sender)


class SenderTests(unittest.TestCase):
    def test_401_reclaims_and_confirms_with_a_new_credential(self):
        job = {"platform": "android", "eventId": "test-event"}
        channel = MagicMock()
        channel.stdout.readline.side_effect = [
            json.dumps(value) for value in ("test-event", job, "ok", "test-event", job, "ok")
        ] + [KeyboardInterrupt()]
        popen = MagicMock()
        popen.__enter__.return_value = channel
        unauthorized = HTTPError(sender.URL, 401, "Unauthorized", {}, io.BytesIO(b"{}"))
        success = io.BytesIO(json.dumps({"name": f"projects/{sender.PROJECT}/messages/test"}).encode())
        with (
            patch.object(sender.sys, "argv", ["push-sender.py", "--device-test"]),
            patch.object(sender.subprocess, "Popen", return_value=popen),
            patch.object(sender.subprocess, "check_output", side_effect=["old", "fresh"]) as credentials,
            patch.object(sender, "message", return_value={"message": {}}),
            patch.object(sender.request, "urlopen", side_effect=[unauthorized, success]) as transport,
            patch.object(sender.time, "sleep"),
            self.assertRaises(KeyboardInterrupt),
        ):
            sender.run()
        self.assertEqual(credentials.call_count, 2)
        requests = [call.args[0] for call in transport.call_args_list]
        self.assertEqual([r.get_header("Authorization") for r in requests], ["Bearer old", "Bearer fresh"])
        messages = [json.loads(call.args[0]) for call in channel.stdin.write.call_args_list]
        self.assertEqual(messages[:6], ["claim", "confirm", {"status": "retry", "retrySeconds": 15},
                                       "claim", "confirm", {"status": "sent", "retrySeconds": 0}])


if __name__ == "__main__":
    unittest.main()
