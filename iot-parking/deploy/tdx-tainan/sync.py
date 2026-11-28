#!/usr/bin/python3 -I
"""Run the pinned Tainan collector and map-only importer on the production host."""
import fcntl
import hashlib
import json
import importlib.util
import pwd
import re
import signal
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path

RELEASE = "pf-20261126t033701z-167120f8584d"
SOURCE = "167120f8584d098d8c4f6121fffbee1cd2bc198565145e46e0710c14c48b15bf"
API_TAG = "parkingfinder-api:" + RELEASE
API_IDS = {
    "sha256:c6546da9f1d2cfdf8ab727873c1d01826441c3a29b1e6bf3f68dd337cf9ed4c8",
    "sha256:9d57cff77c10e673331289d3c51b4da536f6a5a6d46daa651f09f0be82547e6e",
}
COLLECTOR_SHA = "a8535fd63a2f7023c183d193654036f81f0b6e3db2ce45d854a17f5c0bee9380"
COLLECTOR = Path("/usr/local/lib/parkingfinder-tdx/tdx-tainan")
CURRENT = Path("/opt/iot/parkingfinder-deploy/current.json")
ACCOUNT = "parkingfinder-tdx"
DOCKER = ["/usr/bin/docker", "--host", "unix:///var/run/docker.sock"]
PROJECT = "parkingfinder-prod"
CACHE = "/var/cache/parkingfinder-tdx/static.json"


# Python -I intentionally omits the script directory from sys.path.
_spec = importlib.util.spec_from_file_location("shared_archive", Path(__file__).with_name("shared_archive.py"))
shared = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(shared)
ARCHIVE_ROOT = Path("/var/lib/parkingfinder-shared")
PUBLISHER = COLLECTOR.with_name("shared-publisher")


def docker_output(*args):
    return subprocess.check_output(DOCKER + list(args), text=True, timeout=10).strip()


def healthy_api():
    if json.loads(CURRENT.read_text()).get("release") != RELEASE:
        raise RuntimeError("current.json does not select the pinned release")
    ids = docker_output("ps", "--no-trunc", "--quiet",
                        "--filter", "label=com.docker.compose.project=" + PROJECT,
                        "--filter", "label=com.docker.compose.service=api").splitlines()
    if len(ids) != 1:
        raise RuntimeError(f"expected one running production API, found {len(ids)}")
    # Inspect only non-secret fields. Execute by the same immutable container ID.
    template = ('{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}} '
                '{{.Image}} {{.Config.Image}} {{index .Config.Labels "parkingfinder.release"}} '
                '{{index .Config.Labels "parkingfinder.source"}}')
    status, health, image, tag, release, source = docker_output(
        "container", "inspect", "--format", template, ids[0]).split()
    if (image not in API_IDS or tag != API_TAG or release != RELEASE or source != SOURCE):
        raise RuntimeError("API image or release label does not match the pinned version")
    if (status, health) != ("running", "healthy"):
        raise RuntimeError("pinned API is not healthy")
    return ids[0]


def ensure_layer_importer(cid):
    """Install the same pinned ARM64 tool in the verified distroless API."""
    target = "/app/tdx-tainan-" + COLLECTOR_SHA
    remote = cid + ":" + target
    subprocess.run(DOCKER + ["cp", str(COLLECTOR), remote], check=True, timeout=45)
    # The runtime image has no shell or sha256sum. Read back the installed bytes.
    with tempfile.TemporaryDirectory(prefix="pf-tdx-importer-") as work:
        copy = Path(work) / "tdx-tainan"
        subprocess.run(DOCKER + ["cp", remote, str(copy)], check=True, timeout=45)
        if (copy.is_symlink() or not copy.is_file() or not copy.stat().st_mode & 0o111 or
                hashlib.sha256(copy.read_bytes()).hexdigest() != COLLECTOR_SHA):
            raise RuntimeError("installed layer importer does not match the pinned executable")
    return target


def log_import_results(lines, sequence=0):
    """The importer reports one commit or rejection per decoded message in pipe order."""
    event = None
    for line in lines:
        finished_us = time.time_ns() // 1000
        print(line.rstrip("\n"), file=sys.stderr, flush=True)
        committed = re.search(r"\[INFO\] Tainan imported (\d+) map records\s*$", line)
        if not committed and "[WARN] TDX snapshot rejected:" not in line:
            continue
        sequence += 1
        event = {"msg": "tdx.import_result", "stream_seq": sequence,
                 "finished_unix_us": finished_us, "outcome": "committed" if committed else "rejected"}
        layer = re.search(r"\[layer=(spot|segment|unknown)\]", line)
        if layer:
            event["layer"] = layer.group(1)
        if committed:
            event["map_rows"] = int(committed.group(1))
        print(json.dumps(event), file=sys.stderr, flush=True)
    return event


def supervise(stop):
    account = pwd.getpwnam(ACCOUNT)
    if account.pw_uid == 0 or account.pw_gid == 0:
        raise RuntimeError("collector requires a dedicated unprivileged user and group")
    if hashlib.sha256(COLLECTOR.read_bytes()).hexdigest() != COLLECTOR_SHA:
        raise RuntimeError("collector SHA-256 mismatch")
    if hashlib.sha256(PUBLISHER.read_bytes()).hexdigest() != "000b00184840dad1b2bcfb709bd55c7ea3c95e46e41b4ec0c5aae022af9d4a94":
        raise RuntimeError("shared publisher SHA-256 mismatch")
    cid = healthy_api()
    importer_path = ensure_layer_importer(cid)
    print(f"starting Tainan map sync release={RELEASE} container={cid}", flush=True)
    collector = subprocess.Popen(
        [COLLECTOR, "-watch", "-map-layers", "-timings", "-static-cache", CACHE], stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE, user=account.pw_uid, group=account.pw_gid,
        extra_groups=[], umask=0o077, env={"HOME": account.pw_dir, "LANG": "C.UTF-8"})
    importer = None
    worker = None
    server = None
    try:
        archive = shared.Archive(ARCHIVE_ROOT, PUBLISHER)
        server = archive.http()
        args = DOCKER + ["exec", "-i", "-e", "TDX_INTERNAL_REROUTE=0", cid, importer_path, "import-map-layers"]
        importer = subprocess.Popen(args, stdin=subprocess.PIPE, stderr=subprocess.PIPE)
        worker = threading.Thread(target=forward, args=(collector.stdout, importer, archive), daemon=True)
        worker.start()
        next_check = time.monotonic() + 15
        while not stop.wait(0.5):
            if collector.poll() is not None or importer.poll() is not None or not worker.is_alive():
                raise RuntimeError("sync stream ended; reconnecting to the verified API")
            if time.monotonic() >= next_check:
                if healthy_api() != cid:
                    raise RuntimeError("production API container changed")
                next_check = time.monotonic() + 15
    finally:
        if collector.poll() is None:
            collector.terminate()
        try:
            collector.wait(timeout=5)
        except subprocess.TimeoutExpired:
            collector.kill()
            collector.wait()
        if worker is not None:
            worker.join(timeout=130)
        collector.stdout.close()
        if importer is not None:
            importer.stdin.close()
            try:
                importer.wait(timeout=5)
            except subprocess.TimeoutExpired:
                importer.kill()
                importer.wait()
        if server is not None:
            server.shutdown()
            server.server_close()


def forward(lines, importer, archive):
    """Acknowledge one exact layer at a time before exposing its immutable copy."""
    def submit(row, layer, seq, recovery=False):
        importer.stdin.write(row)
        importer.stdin.flush()
        line = importer.stderr.readline().decode(errors="replace")
        if not line:
            raise RuntimeError("importer closed before result")
        if recovery:
            # Preserve the live collector's sequence used to join the timing journal.
            if not line.startswith("[layer=" + layer + "]"):
                raise RuntimeError("unexpected replay acknowledgement")
            accepted = "[INFO] Tainan imported " in line
            if not accepted and "[WARN] TDX snapshot rejected:" not in line:
                raise RuntimeError("unknown replay outcome")
            shared.announce("import_recovery", layer=layer, committed=accepted)
            return accepted
        event = log_import_results([line], seq - 1)
        if not event or event.get("layer") != layer:
            raise RuntimeError("unexpected import acknowledgement")
        return event["outcome"] == "committed"

    def recover(layer):
        path = archive.pending(layer)
        if path is None:
            return
        if path.suffix == ".pending":
            if not submit(path.read_bytes(), layer, 0, recovery=True):
                archive.rejected(path)
                return
            path = archive.accepted(path)
        archive.publish(path)

    for layer in shared.LAYERS:
        try:
            recover(layer)
        except (OSError, subprocess.SubprocessError) as exc:
            shared.announce("recovery_failed", layer=layer, error=type(exc).__name__)
    for seq, data in enumerate(lines, 1):
        # The pinned Go encoder emits the small layer field before the payload.
        header = re.match(rb'\s*\{\s*"layer"\s*:\s*"(spot|segment)"', data[:64])
        if not header:
            raise RuntimeError("collector emitted an invalid layer prefix")
        layer = header[1].decode("ascii")
        stage = None
        intact = archive.continuous(layer)
        try:
            if not intact:
                raise RuntimeError("shared history requires recovery after an unarchived commit")
            recover(layer)
            stage = archive.stage(layer, data)
        except (OSError, RuntimeError, subprocess.SubprocessError) as exc:
            # Mark the ambiguous gap before the DB operation. If the process
            # dies after commit, a mirror still cannot mistake later snapshots
            # for a complete history. Recovery is intentionally explicit.
            if intact:
                archive.continuity(layer, False)
            shared.announce("stage_failed", layer=layer, stream_seq=seq, error=type(exc).__name__)
        accepted = submit(data, layer, seq)
        if stage is None:
            if accepted:
                shared.announce("unarchived_commit", layer=layer, stream_seq=seq)
            elif intact:
                archive.continuity(layer, True)
            continue
        try:
            if accepted:
                archive.publish(archive.accepted(stage))
            else:
                archive.rejected(stage)
        except (OSError, RuntimeError, subprocess.SubprocessError) as exc:
            shared.announce("publication_failed", layer=layer, stream_seq=seq, error=type(exc).__name__)


def main():
    stop = threading.Event()
    for sig in (signal.SIGTERM, signal.SIGINT):
        signal.signal(sig, lambda *_: stop.set())
    with open("/run/parkingfinder-tdx/sync.lock", "a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        supervise(stop)


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, KeyError, RuntimeError, subprocess.SubprocessError) as exc:
        print(f"Tainan map sync stopped: {exc}", file=sys.stderr, flush=True)
        sys.exit(1)
