"""Keep committed city snapshots in a bounded, SSH-only loopback archive."""
import gzip
import json
import os
import re
import shutil
import subprocess
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path


LAYERS = ("spot", "segment")
COMPRESSED_LIMIT = {"spot": 448 << 20, "segment": 64 << 20}
MIN_FREE = 1536 << 20
PORT = 18769


def sync_dir(path):
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def numbers(directory, suffix):
    return sorted(int(p.name[:-len(suffix)]) for p in directory.glob("*" + suffix)
                  if p.name[:-len(suffix)].isascii() and p.name[:-len(suffix)].isdigit())


def announce(name, **fields):
    print(json.dumps({"msg": "tdx.shared_" + name, **fields}), file=sys.stderr, flush=True)


class Archive:
    def __init__(self, root, binary):
        self.root, self.binary = Path(root), Path(binary)
        self.root.mkdir(mode=0o700, parents=True, exist_ok=True)
        for layer in LAYERS:
            directory = self.root / layer
            directory.mkdir(mode=0o700, exist_ok=True)
            marker = directory / ".continuous"
            if not marker.is_file():
                with marker.open("xb") as f:
                    f.write(b"1")
                    f.flush()
                    os.fsync(f.fileno())
                sync_dir(directory)
        sync_dir(self.root)

    def continuous(self, layer):
        return (self.root / layer / ".continuous").read_bytes() == b"1"

    def continuity(self, layer, intact):
        # Reserve the marker during startup. Updating its one existing byte
        # still works if later staging hits the archive's disk reserve.
        with (self.root / layer / ".continuous").open("r+b", buffering=0) as f:
            f.write(b"1" if intact else b"0")
            os.fsync(f.fileno())

    def trim(self, layer, reserve=0):
        directory = self.root / layer
        nums = numbers(directory, ".json.gz")
        files = [directory / f"{n}.json.gz" for n in nums]
        total = sum(p.stat().st_size for p in files)
        free = shutil.disk_usage(directory).free
        for path in files[:-1]:
            if total <= COMPRESSED_LIMIT[layer] and free >= MIN_FREE + reserve:
                break
            size = path.stat().st_size
            path.unlink()
            total -= size
            free += size
        if free < MIN_FREE + reserve:
            raise OSError("snapshot disk reserve reached")

    def stage(self, layer, data):
        directory = self.root / layer
        if self.pending(layer):
            raise RuntimeError("previous shared snapshot awaits recovery")
        self.trim(layer, len(data) * 3)
        latest = max(numbers(directory, ".json"), default=0)
        seq = latest + 1
        path = directory / f"{seq}.pending"
        tmp = directory / ".staging"
        with tmp.open("wb") as f:
            f.write(data)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, path)
        sync_dir(directory)
        return path

    def pending(self, layer):
        directory = self.root / layer
        paths = list(directory.glob("*.pending")) + list(directory.glob("*.ready"))
        if len(paths) > 1:
            raise RuntimeError("multiple staged snapshots for one layer")
        return paths[0] if paths else None

    def accepted(self, path):
        ready = path.with_suffix(".ready")
        os.replace(path, ready)
        sync_dir(path.parent)
        return ready

    def rejected(self, path):
        path.unlink()
        sync_dir(path.parent)

    def publish(self, ready):
        seq = int(ready.stem)
        directory = ready.parent
        layer = directory.name
        raw = directory / f"{seq}.json"
        with ready.open("rb") as f:
            subprocess.run([self.binary, "publish-shared-object", self.root, str(seq)],
                           stdin=f, stdout=subprocess.DEVNULL, check=True, timeout=45)
        final = directory / f"{seq}.json.gz"
        tmp = directory / ".compressing"
        with raw.open("rb") as source, tmp.open("wb") as dest:
            with gzip.GzipFile(filename="", fileobj=dest, mode="wb", compresslevel=3, mtime=0) as compressed:
                shutil.copyfileobj(source, compressed)
            dest.flush()
            os.fsync(dest.fileno())
        os.replace(tmp, final)
        sync_dir(directory)
        # Commit the ready-marker removal before deleting the preceding raw
        # object. A crash before this point can repeat the publisher's check.
        self.rejected(ready)
        # The verified publisher uses the preceding raw object as a continuity check.
        for old in numbers(directory, ".json"):
            if old < seq:
                (directory / f"{old}.json").unlink()
        self.trim(layer)
        announce("published", layer=layer, sequence=seq, gzip_bytes=final.stat().st_size)

    def http(self, port=PORT):
        root = self.root

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                match = re.fullmatch(r"/(spot|segment)/([1-9][0-9]{0,17})\.json", self.path)
                if not match:
                    self.send_error(404)
                    return
                directory = root / match[1]
                seq = int(match[2])
                try:
                    stream = (directory / f"{seq}.json.gz").open("rb")
                except FileNotFoundError:
                    retained = numbers(directory, ".json.gz")
                    if retained and seq < retained[0]:
                        self.send_error(410)
                    elif (directory / ".continuous").read_bytes() != b"1":
                        self.send_error(503)
                    else:
                        self.send_error(404)
                    return
                with stream:
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Encoding", "gzip")
                    self.send_header("Content-Length", str(os.fstat(stream.fileno()).st_size))
                    self.end_headers()
                    try:
                        shutil.copyfileobj(stream, self.wfile)
                    except (ConnectionResetError, BrokenPipeError):
                        pass

            def log_message(self, *args):
                pass

        server = ThreadingHTTPServer(("127.0.0.1", port), Handler)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        return server
