"""Mirror the private Tokyo archive into the existing, network-isolated Mac database."""
import argparse
import contextlib
import datetime
import fcntl
import hashlib
import http.server
import json
import os
from pathlib import Path
import plistlib
import shutil
import signal
import socket
import socketserver
import subprocess
import sys
import tempfile
import threading
import time
from urllib.parse import parse_qsl, urlencode, urlsplit, urlunsplit

ROOT = Path(__file__).resolve().parents[1]
RUNTIME = ROOT / 'dev/.runtime'
TARGET = RUNTIME / 'shared-target.json'
BINARY = RUNTIME / 'tdx-shared-mac'
LOCAL = ROOT / 'dev/local.sh'
DOCKER = ['docker', '--context', 'desktop-linux']
REMOTE_PORT = 18769
LABEL = 'com.realtime.spot.finder.tdx-mirror'
PLIST = Path.home() / 'Library/LaunchAgents' / (LABEL + '.plist')
DOMAIN = f'gui/{os.getuid()}'
sys.path.insert(0, str(ROOT / 'deploy'))
import deploy


def log(message):
    print(datetime.datetime.now().astimezone().isoformat(timespec='milliseconds'), message, flush=True)


def prepare(artifact, expected):
    """Pin the native consumer and recheck the configured EC2 once at enrollment."""
    subprocess.run([str(LOCAL), 'check'], check=True)
    client = deploy.Client(deploy.settings())
    client.connect()
    with tempfile.TemporaryDirectory(dir=RUNTIME) as d:
        binary = Path(d) / 'mirror'
        shutil.copyfile(artifact, binary)
        binary.chmod(0o700)
        state = {'instance': client.c['instance_id'], 'ip': client.ip, 'ssh_options': client.options,
                 'sha256': hashlib.sha256(binary.read_bytes()).hexdigest()}
        if state['sha256'] != expected:
            raise RuntimeError('provided release SHA-256 differs from file')
        dest = Path(d) / 'target.json'
        dest.write_text(json.dumps(state))
        dest.chmod(0o600)
        os.replace(binary, BINARY)
        os.replace(dest, TARGET)
    log(f"pinned {state['instance']} mirror {state['sha256']}")


def local_database(directory):
    # local.sh check has verified this is the local-only Compose project.
    args = [*DOCKER, 'compose', '--env-file', '/dev/null', '-p', 'parkingfinder-local',
            '-f', str(ROOT / 'compose.local.yaml'), 'config', '--format', 'json']
    cfg = json.loads(subprocess.check_output(args))
    source = urlsplit(cfg['services']['api']['environment']['PG_URL'])
    if cfg['name'] != 'parkingfinder-local' or source.hostname != 'postgres' or source.path != '/parking_local':
        raise RuntimeError('unexpected internal database')
    auth = source.netloc.rsplit('@', 1)[0]
    query = dict(parse_qsl(source.query))
    query.update(host=str(directory), port='5432', connect_timeout='6')
    return urlunsplit((source.scheme, auth + '@', source.path, urlencode(query), ''))


class PostgresPipe(socketserver.BaseRequestHandler):
    def handle(self):
        # No host TCP database port. Use the existing local ingress container,
        # on the same private Docker network as the intended database.
        subprocess.run([*DOCKER, 'exec', '-i', 'parkingfinder-local-ingress-1',
                        'nc', '-w', '8', 'postgres', '5432'],
                       stdin=self.request, stdout=self.request, stderr=subprocess.DEVNULL)


class PrivateSocket(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    daemon_threads = True


def flags(directory):
    empty = directory / 'empty'
    empty.mkdir(exist_ok=True)
    return {'HOME': str(empty), 'PG_URL': local_database(directory), 'TDX_INTERNAL_REROUTE': '1',
            'HTTP_PROXY': 'http://127.0.0.1:1', 'HTTPS_PROXY': 'http://127.0.0.1:1', 'NO_PROXY': '127.0.0.1'}


def check_binary():
    state = json.loads(TARGET.read_text())
    if hashlib.sha256(BINARY.read_bytes()).hexdigest() != state['sha256']:
        raise RuntimeError('mirror binary differs from enrolled build')
    return state


@contextlib.contextmanager
def tunnel(state):
    with socket.socket() as s:
        s.bind(('127.0.0.1', 0))
        port = s.getsockname()[1]
    route = f'127.0.0.1:{port}:127.0.0.1:{REMOTE_PORT}'
    proc = subprocess.Popen(['ssh', *state['ssh_options'], '-o', 'ExitOnForwardFailure=yes',
                             '-N', '-T', '-L', route, 'ubuntu@' + state['ip']], stdin=subprocess.DEVNULL)
    try:
        for _ in range(120):
            if proc.poll() is not None:
                raise RuntimeError('verified SSH tunnel exited')
            try:
                with socket.create_connection(('127.0.0.1', port), timeout=0.1):
                    break
            except OSError:
                time.sleep(0.1)
        else:
            raise RuntimeError('SSH tunnel timed out')
        yield proc, f'http://127.0.0.1:{port}'
    finally:
        proc.terminate()
        proc.wait(timeout=10)


class MissingSnapshot(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_error(404)

    def log_message(self, *args):
        pass


def service(action):
    script = str(Path(__file__).resolve())
    data = dict(Label=LABEL, ProgramArguments=[sys.executable, '-u', script, 'watch'],
                RunAtLoad=True, KeepAlive=True, ThrottleInterval=15, ProcessType='Background',
                EnvironmentVariables={'PATH': '/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin'},
                StandardOutPath=str(RUNTIME / 'tdx-mirror.log'), StandardErrorPath=str(RUNTIME / 'tdx-mirror.err'))
    if PLIST.exists():
        with PLIST.open('rb') as f:
            old = plistlib.load(f)
        if old.get('Label') != LABEL or old.get('ProgramArguments') != data['ProgramArguments']:
            raise RuntimeError('unrecognized LaunchAgent, keeping existing file')
    if action == 'enable':
        check_binary()
        if not PLIST.exists():
            with PLIST.open('xb') as f:
                plistlib.dump(data, f)
        # Select the shared source for subsequent local.sh invocations.
        (RUNTIME / 'shared-active').touch(mode=0o600)
        loaded = subprocess.run(['launchctl', 'print', DOMAIN+'/'+LABEL], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if loaded.returncode:
            subprocess.run(['launchctl', 'bootstrap', DOMAIN, str(PLIST)], check=True)
    else:
        loaded = subprocess.run(['launchctl', 'print', DOMAIN+'/'+LABEL], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if not loaded.returncode:
            subprocess.run(['launchctl', 'bootout', DOMAIN+'/'+LABEL], check=True)
        PLIST.unlink(missing_ok=True)
        (RUNTIME / 'shared-active').unlink(missing_ok=True)


def run(mode):
    os.chdir(ROOT)
    subprocess.run([str(LOCAL), 'check'], check=True)
    state = check_binary()
    # Short socket path for macOS's sockaddr_un; the directory is mode 0700.
    with tempfile.TemporaryDirectory(prefix='pf-tdx-db-', dir='/tmp') as tmp:
        directory = Path(tmp)
        with PrivateSocket(str(directory / '.s.PGSQL.5432'), PostgresPipe) as db:
            threading.Thread(target=db.serve_forever, daemon=True).start()
            env = flags(directory)
            if mode == 'probe':
                with http.server.ThreadingHTTPServer(('127.0.0.1', 0), MissingSnapshot) as server:
                    threading.Thread(target=server.serve_forever, daemon=True).start()
                    subprocess.run([BINARY, 'mirror-shared', f'http://127.0.0.1:{server.server_port}'], env=env, check=True)
                    server.shutdown()
                log('private database socket and empty snapshots verified')
                return
            with open(RUNTIME / 'shared-watch.lock', 'a') as guard:
                if mode == 'watch':
                    try:
                        fcntl.flock(guard, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    except BlockingIOError:
                        log('shared mirror already running')
                        return
                while True:
                    try:
                        with tunnel(state) as (ssh, url):
                            while ssh.poll() is None:
                                start = time.monotonic()
                                result = subprocess.run([BINARY, 'mirror-shared', url], env=env,
                                    stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True)
                                if result.returncode:
                                    # Connection errors may include driver fields; log only known public diagnostics.
                                    detail = ' '.join(result.stderr.splitlines())
                                    hint = next((x for x in ('HTTP 410', 'HTTP 503', 'older Tainan snapshot',
                                                 'connect: connection refused', 'timeout', 'checksum') if x in detail),
                                                'snapshot or database unavailable')
                                    log(f'catch-up failed: {hint}')
                                    if mode == 'once':
                                        raise SystemExit(1)
                                else:
                                    messages = [line for line in result.stderr.splitlines()
                                                if line.startswith(('[spot] applied ', '[segment] applied '))]
                                    if any('applied 0 ' not in line for line in messages) or mode == 'once':
                                        log(' '.join(messages))
                                    if mode == 'once':
                                        return
                                time.sleep(max(1, 6 - (time.monotonic() - start)))
                    except (RuntimeError, OSError, subprocess.SubprocessError) as exc:
                        log(f'tunnel retry ({type(exc).__name__})')
                        if mode == 'once':
                            raise
                    time.sleep(8)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('mode', choices=['prepare', 'probe', 'once', 'watch', 'enable', 'disable'])
    parser.add_argument('--binary', type=Path)
    parser.add_argument('--sha256')
    args = parser.parse_args()
    action = args.mode
    if action == 'prepare':
        if not args.binary or not args.sha256:
            parser.error('prepare requires --binary ARTIFACT --sha256 DIGEST')
        prepare(args.binary, args.sha256)
    elif action in ('enable', 'disable'):
        service(action)
    else:
        # SIGTERM unwinds the tunnel context when the service is stopped.
        signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
        run(action)
