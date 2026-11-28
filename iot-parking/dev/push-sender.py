"""Send internal reroute outbox deliveries over FCM HTTP v1 from the development host."""
import json
import math
import ssl
from pathlib import Path
import subprocess
import sys
import time
from datetime import datetime
from email.utils import parsedate_to_datetime
from urllib import error, request

PROJECT = "parkingfinder-5e33e"
ACCOUNT = "shangchiann@gmail.com"
BUNDLE = "com.realtime.spot.finder.internal"
URL = f"https://fcm.googleapis.com/v1/projects/{PROJECT}/messages:send"

def message(job, now):
    until = int(datetime.fromisoformat(job["until"].replace("Z", "+00:00")).timestamp())
    ttl = int(until - now)
    if ttl < 1 or datetime.fromisoformat(job["leaseUntil"].replace("Z", "+00:00")).timestamp() <= now:
        return None
    event = job["eventId"]
    result = {"token": job["token"], "data": {"v": "1", "type": "REROUTE", "eventId": event},
              "notification": {"title": "導航目的地車格狀態已更新", "body": "點開查看附近是否有可用車格。"}}
    if job.get("nearbyAvailable"):
        result["notification"] = {"title": "原目的地附近有車格空出", "body": "點開查看目前最近可停的車格，決定是否改道。"}
    if job["platform"] == "android":
        result["android"] = {"ttl": f"{ttl}s", "priority": "HIGH", "restricted_package_name": BUNDLE,
                             "notification": {"tag": event}}
    elif job["platform"] == "ios":
        result["apns"] = {"headers": {"apns-topic": BUNDLE, "apns-push-type": "alert", "apns-priority": "10",
                                       "apns-expiration": str(until), "apns-collapse-id": event},
                          "payload": {"aps": {"sound": "default"}}}
    else:
        raise ValueError("unsupported platform")
    return {"message": result}

def tls_context():
    context = ssl.create_default_context()
    if ssl.get_default_verify_paths().cafile is None and Path("/etc/ssl/cert.pem").is_file():
        context.load_verify_locations("/etc/ssl/cert.pem")
    return context

def send(job, credential):
    payload = message(job, time.time())
    if payload is None:
        return ("expired", 0) if datetime.fromisoformat(job["until"].replace("Z", "+00:00")).timestamp() <= time.time()+1 else ("retry", 15)
    req = request.Request(URL, data=json.dumps(payload).encode(),
                          headers={"Authorization": "Bearer " + credential, "Content-Type": "application/json"})
    try:
        with request.urlopen(req, timeout=8, context=tls_context()) as res:
            if json.load(res).get("name", "").startswith(f"projects/{PROJECT}/messages/"):
                return "sent", 0
    except error.HTTPError as exc:
        try:
            details = json.load(exc).get("error", {}).get("details", [])
            codes = {d.get("errorCode") for d in details if d.get("@type", "").endswith(".FcmError")}
        except (ValueError, AttributeError):
            codes = set()
        if "UNREGISTERED" in codes:
            return "invalid", 0
        print(f"FCM HTTP {exc.code}", file=sys.stderr, flush=True)
        backoff = exc.headers.get("Retry-After", "").strip()
        minimum = 60 if exc.code == 429 else 15
        try:
            delay = int(backoff) if backoff.isdecimal() else math.ceil(parsedate_to_datetime(backoff).timestamp() - time.time())
        except (ValueError, TypeError, OverflowError):
            delay = minimum
        status = "refresh_credential" if exc.code == 401 else "retry"
        return status, max(minimum, delay)
    except (OSError, ValueError) as exc:
        print(f"FCM transport: {type(exc).__name__}", file=sys.stderr, flush=True)
    return "retry", 15

def run():
    command = ["bash", "dev/local.sh", "push-channel"]
    if sys.argv[1:] == ["--device-test"]:
        command = ["go", "run", "./cmd/tools/tdx-push-fixture", "channel"]
    elif sys.argv[1:]:
        raise ValueError("expected --device-test or no arguments")
    with subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          text=True, bufsize=1) as channel:
        def exchange(command):
            channel.stdin.write(json.dumps(command) + "\n")
            channel.stdin.flush()
            line = channel.stdout.readline()
            if not line:
                raise RuntimeError("internal push channel closed")
            return json.loads(line)
        credential = ""
        refresh = 0
        try:
            while True:
                if time.monotonic() >= refresh:
                    # Only the named test operator. Never print an OAuth or device token.
                    credential = subprocess.check_output(["gcloud", "auth", "print-access-token", ACCOUNT,
                                                           "--project", PROJECT, "--quiet"], text=True).strip()
                    refresh = time.monotonic() + 2400
                event = exchange("claim")
                if event is None:
                    time.sleep(2)
                    continue
                job = exchange("confirm")
                if job is None:
                    continue
                status, delay = send(job, credential)
                if status == "refresh_credential":
                    refresh = 0
                    status = "retry"
                if exchange({"status":status, "retrySeconds":delay}) != "ok":
                    raise RuntimeError("delivery acknowledgement failed")
                print(f"{job['platform']} {job['eventId']} {status}", flush=True)
                if delay:
                    time.sleep(delay)
        finally:
            channel.stdin.close()

if __name__ == "__main__":
    try:
        run()
    except KeyboardInterrupt:
        pass
