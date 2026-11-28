#!/usr/bin/env python3
"""Root-side, fixed-target release runner. Never emits resolved credentials or logs."""
import base64
import copy
import datetime
import fcntl
import gzip
import hashlib
import http.client
import json
import os
from pathlib import Path, PurePosixPath
import re
import select
import shutil
import signal
import socket
import stat
import subprocess
import sys
import tarfile
import time
import urllib.parse

ROOT = Path('/opt/iot/parkingfinder-deploy')
LEGACY = Path('/opt/iot/iot-parking')
PROJECT = 'parkingfinder-prod'
SERVICES = {'postgres', 'redis', 'api', 'worker', 'gateway', 'webhook'}
VOLUMES = {'pgdata': 'iot-parking_pgdata', 'redisdata': 'iot-parking_redisdata'}
ARTIFACTS = {'settings.json', 'remote.py', 'images.tar', 'source.tar.gz'}
RELEASE_RE = re.compile(r'pf-[0-9]{8}t[0-9]{6}z-[0-9a-f]{12}')
DOCKER = ['docker', '--host', 'unix:///var/run/docker.sock']
HERE = Path(__file__).resolve().parent
DEADLINE = None


class Failure(Exception):
    pass


def emit(**values):
    try:
        print(json.dumps(values, ensure_ascii=False), flush=True)
    except BrokenPipeError:
        pass  # Finish the bounded operation and persist its state after client disconnect.


def run(args, *, data=None, timeout=60, check=True):
    if DEADLINE is not None:
        remaining = DEADLINE - time.monotonic()
        if remaining <= 0:
            raise Failure('operation_deadline_expired')
        timeout = min(timeout, remaining)
    try:
        p = subprocess.run(args, input=data, capture_output=True, timeout=timeout,
                           env={k: v for k, v in os.environ.items() if not k.startswith(('DOCKER_', 'COMPOSE_'))})
    except subprocess.TimeoutExpired:
        raise Failure('operation_timeout:' + Path(args[0]).name) from None
    if check and p.returncode:
        raise Failure('command_failed:' + Path(args[0]).name + ':exit' + str(p.returncode))
    return p


def digest(path):
    h = hashlib.sha256()
    with open(path, 'rb') as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b''):
            h.update(chunk)
    return h.hexdigest()


def write_json(path, value):
    temp = path.with_name(path.name + '.new')
    fd = os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC | os.O_NOFOLLOW, 0o600)
    with os.fdopen(fd, 'w') as f:
        os.fchmod(f.fileno(), 0o600)
        json.dump(value, f, ensure_ascii=False, indent=2)
        f.write('\n')
        f.flush()
        os.fsync(f.fileno())
    os.replace(temp, path)


def transform_dollars(value, *, encode):
    if isinstance(value, str):
        return value.replace('$', '$$') if encode else value.replace('$$', '$')
    if isinstance(value, list):
        return [transform_dollars(x, encode=encode) for x in value]
    if isinstance(value, dict):
        return {k: transform_dollars(v, encode=encode) for k, v in value.items()}
    return value


def archive_members(path, expected=None, image=False):
    seen = set()
    with tarfile.open(path, 'r:*') as archive:
        for member in archive:
            name = member.name.rstrip('/')
            parts = PurePosixPath(name).parts
            if name.startswith('/') or '..' in parts or member.issym() or member.islnk() or not (member.isfile() or member.isdir()):
                raise Failure('unsafe_archive_member')
            if name in seen:
                raise Failure('duplicate_archive_member')
            seen.add(name)
            if expected is not None:
                if not member.isfile() or name not in expected:
                    raise Failure('unexpected_source_archive_member')
                h = hashlib.sha256()
                with archive.extractfile(member) as f:
                    for chunk in iter(lambda: f.read(1024 * 1024), b''):
                        h.update(chunk)
                if h.hexdigest() != expected[name]:
                    raise Failure('source_archive_hash_mismatch')
            elif image:
                allowed = name in {'manifest.json', 'repositories', 'index.json', 'oci-layout', 'blobs', 'blobs/sha256'}
                allowed = allowed or bool(re.fullmatch(r'blobs/sha256/[0-9a-f]{64}', name))
                allowed = allowed or bool(re.fullmatch(r'[0-9a-f]{64}(?:\.json|/(?:VERSION|json|layer.tar))?', name))
                if not allowed:
                    raise Failure('unexpected_image_archive_member')
    if expected is not None and seen != set(expected):
        raise Failure('missing_source_archive_member')


def validate_release(directory):
    if directory.is_symlink() or not RELEASE_RE.fullmatch(directory.name):
        raise Failure('unsafe_release_directory')
    m = json.loads((directory / 'manifest.json').read_text())
    if m.get('release') != directory.name or m.get('schema') != 1 or set(m['artifacts']) != ARTIFACTS:
        raise Failure('invalid_manifest')
    source_hash = hashlib.sha256(json.dumps(m['source_files'], sort_keys=True).encode()).hexdigest()
    if source_hash != m['source_sha256'] or not m['release'].endswith(source_hash[:12]):
        raise Failure('source_manifest_identity_mismatch')
    for name, info in m['artifacts'].items():
        p = directory / name
        if not p.is_file() or p.is_symlink() or p.stat().st_size != info['size'] or digest(p) != info['sha256']:
            raise Failure('artifact_integrity_failed:' + name)
    c = json.loads((directory / 'settings.json').read_text())
    if (c['account'], c['region'], c['instance_id'], c['remote_root'], c['legacy_root'], c['compose_project']) != (
            '427979937245', 'ap-northeast-1', 'i-0b211cf1be961f2dc', str(ROOT), str(LEGACY), PROJECT):
        raise Failure('settings_target_mismatch')
    return m, c


def install(expected_hash):
    if HERE.parent != ROOT / 'staging' or digest(HERE / 'manifest.json') != expected_hash:
        raise Failure('upload_manifest_mismatch')
    m, _ = validate_release(HERE)
    archive_members(HERE / 'source.tar.gz', expected=m['source_files'])
    archive_members(HERE / 'images.tar', image=True)
    destination = ROOT / 'releases' / m['release']
    if destination.is_symlink():
        raise Failure('unsafe_release_destination')
    destination.mkdir(exist_ok=True, mode=0o700)
    for name in sorted(ARTIFACTS | {'manifest.json'}):
        out = destination / name
        if out.exists():
            if out.is_symlink() or digest(out) != digest(HERE / name):
                raise Failure('immutable_release_conflict')
        else:
            with open(HERE / name, 'rb') as source:
                fd = os.open(out, os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW, 0o600)
                with os.fdopen(fd, 'wb') as target:
                    shutil.copyfileobj(source, target, 1024 * 1024)
    validate_release(destination)
    emit(ok=True, phase='installed', release=m['release'])


def containers():
    ids = run(DOCKER + ['ps', '-aq']).stdout.decode().split()
    result = []
    template = '{"id":{{json .Id}},"name":{{json .Name}},"image_id":{{json .Image}},"state":{{json .State}},"restarts":{{.RestartCount}},"labels":{{json .Config.Labels}},"mounts":{{json .Mounts}},"ports":{{json .NetworkSettings.Ports}}}'
    for cid in ids:
        row = json.loads(run(DOCKER + ['inspect', '--format', template, cid]).stdout)
        state, labels = row.pop('state'), row.pop('labels') or {}
        # .State.Health is absent for services without a Docker healthcheck.
        # Never return Health.Log; it may contain application output.
        row.update(running=state['Running'], pid=state['Pid'], status=state['Status'],
                   oom=state['OOMKilled'], health=(state.get('Health') or {}).get('Status'),
                   project=labels.get('com.docker.compose.project'), service=labels.get('com.docker.compose.service'),
                   release=labels.get('parkingfinder.release'))
        result.append(row)
    return result


def known_stopped_attempt(container):
    release = container.get('release') or ''
    if container['running'] or not RELEASE_RE.fullmatch(release):
        return False
    p = ROOT / 'releases' / release / 'state.json'
    if not p.is_file() or p.is_symlink():
        return False
    state = json.loads(p.read_text())
    return state.get('release') == release and state.get('rollback_completed') is True


def assert_managed(items, previous):
    for c in items:
        if (c['project'] != PROJECT or c['service'] not in SERVICES
                or (c['release'] != previous and not known_stopped_attempt(c))):
            raise Failure('unowned_or_changed_container')


def current():
    p = ROOT / 'current.json'
    if not p.exists():
        return None
    if p.is_symlink():
        raise Failure('unsafe_current_pointer')
    release = json.loads(p.read_text()).get('release')
    if not release or not RELEASE_RE.fullmatch(release):
        raise Failure('invalid_current_pointer')
    return release


def volume_info():
    result = {}
    for kind, name in VOLUMES.items():
        v = json.loads(run(DOCKER + ['volume', 'inspect', '--format', '{"name":{{json .Name}},"driver":{{json .Driver}},"path":{{json .Mountpoint}}}', name]).stdout)
        p = Path(v['path'])
        if v['name'] != name or v['driver'] != 'local' or str(p) != f'/var/lib/docker/volumes/{name}/_data' or p.is_symlink():
            raise Failure('volume_identity_mismatch')
        v['size_kib'] = int(run(['du', '-sk', str(p)]).stdout.split()[0])
        result[kind] = v
    version = Path(result['pgdata']['path']) / 'PG_VERSION'
    if version.is_symlink() or not version.is_file() or version.stat().st_size > 32 or version.read_text().strip() != '16':
        raise Failure('existing_postgres16_volume_required')
    return result


def resolved_config():
    files = [LEGACY / x for x in ['docker-compose.yml', '.env', 'gateway.env', 'worker.env', 'webhook.env']]
    if any(p.is_symlink() or not p.is_file() for p in files):
        raise Failure('original_configuration_file_missing_or_symlink')
    raw = run(DOCKER + ['compose', '--env-file', '/dev/null', '--project-directory', str(LEGACY),
                       '-p', 'iot-parking', '-f', str(files[0]), 'config', '--format', 'json']).stdout
    # Compose config serializes literal dollars escaped for a future Compose read.
    config = transform_dollars(json.loads(raw), encode=False)
    if set(config.get('services', {})) != SERVICES:
        raise Failure('unexpected_legacy_services')
    return config, {p.name: digest(p) for p in files}


def redis_password(service):
    command = service.get('command') or []
    if not isinstance(command, list) or any(str(v).endswith('.conf') for v in command):
        raise Failure('unsupported_redis_configuration')
    password = ''
    for index, arg in enumerate(command):
        if arg == '--requirepass':
            if index + 1 >= len(command):
                raise Failure('invalid_redis_auth_command')
            password = command[index + 1]
        elif str(arg).startswith('--requirepass='):
            password = str(arg).split('=', 1)[1]
    return password


def check_configuration(config, manifest):
    services = config['services']
    pg = services['postgres'].get('environment', {})
    if not all(pg.get(k) for k in ['POSTGRES_USER', 'POSTGRES_PASSWORD', 'POSTGRES_DB']):
        raise Failure('postgres_configuration_incomplete')
    if pg.get('PGDATA', '/var/lib/postgresql/data') != '/var/lib/postgresql/data' or services['postgres'].get('command'):
        raise Failure('unsupported_postgres_data_configuration')
    redis_command = services['redis'].get('command') or ['redis-server']
    if not isinstance(redis_command, list) or redis_command[0] != 'redis-server':
        raise Failure('unsupported_redis_configuration')
    redis_options = {}
    index = 1
    while index < len(redis_command):
        option = redis_command[index]
        if '=' in option:
            option, value = option.split('=', 1)
            index += 1
        else:
            if index + 1 >= len(redis_command):
                raise Failure('unsupported_redis_configuration')
            value = redis_command[index + 1]
            index += 2
        if option not in {'--appendonly', '--appendfsync', '--requirepass', '--dir', '--dbfilename', '--appendfilename', '--appenddirname'} or option in redis_options:
            raise Failure('unsupported_redis_configuration')
        redis_options[option] = value
    if (redis_options.get('--dir', '/data') != '/data'
            or redis_options.get('--dbfilename', 'dump.rdb') != 'dump.rdb'
            or redis_options.get('--appendfilename', 'appendonly.aof') != 'appendonly.aof'
            or redis_options.get('--appenddirname', 'appendonlydir') != 'appendonlydir'
            or redis_options.get('--appendfsync', 'everysec') != 'everysec'
            or redis_options.get('--appendonly') != 'yes'):
        raise Failure('unsupported_redis_data_configuration')
    redis_pass = redis_password(services['redis'])
    ids = []
    for name in ['api', 'worker', 'gateway', 'webhook']:
        e = services[name].get('environment', {})
        url = urllib.parse.urlsplit(e.get('PG_URL', ''))
        query = urllib.parse.parse_qsl(url.query, keep_blank_values=True)
        if any(k != 'sslmode' or v != 'disable' for k, v in query) or len(query) > 1 or url.fragment:
            raise Failure('unsupported_postgres_url_options:' + name)
        valid = (url.scheme in ('postgres', 'postgresql') and url.hostname == 'postgres' and url.port in (None, 5432)
                 and urllib.parse.unquote(url.username or '') == pg['POSTGRES_USER']
                 and urllib.parse.unquote(url.password or '') == pg['POSTGRES_PASSWORD']
                 and urllib.parse.unquote(url.path.lstrip('/')) == pg['POSTGRES_DB'])
        if not valid:
            raise Failure('postgres_environment_mismatch:' + name)
        if e.get('REDIS_ADDR', 'redis:6379') != 'redis:6379' or e.get('REDIS_PASS', '') != redis_pass:
            raise Failure('redis_environment_mismatch:' + name)
        if name == 'webhook' and str(e.get('WEBHOOK_PORT', '9090')) != '9090':
            raise Failure('webhook_port_mismatch')
        if name == 'api':
            continue
        endpoint = e.get('IOT_ENDPOINT', '')
        if not endpoint or hashlib.sha256(endpoint.encode()).hexdigest() != manifest.get('iot_endpoint_sha256'):
            raise Failure('iot_account_endpoint_mismatch:' + name)
        if not e.get('IOT_CLIENT_ID'):
            raise Failure('iot_client_id_missing:' + name)
        ids.append(e['IOT_CLIENT_ID'])
        for key, default in [('IOT_CERT_PATH', '/secrets/certificate.pem.crt'),
                             ('IOT_KEY_PATH', '/secrets/private.pem.key'), ('IOT_CA_PATH', '/secrets/AmazonRootCA1.pem')]:
            value = e.get(key) or default
            if not value.startswith('/secrets/') or '..' in PurePosixPath(value).parts:
                raise Failure('unexpected_iot_file_path:' + name)
            path = Path('/opt/iot/secrets') / value[len('/secrets/'):]
            if path.is_symlink() or not path.is_file():
                raise Failure('iot_file_missing:' + key)
            if key != 'IOT_KEY_PATH':
                dates = run(['openssl', 'x509', '-in', str(path), '-noout', '-dates']).stdout.decode().splitlines()
                parsed = {line.split('=', 1)[0]: datetime.datetime.strptime(line.split('=', 1)[1], '%b %d %H:%M:%S %Y %Z').replace(tzinfo=datetime.timezone.utc) for line in dates}
                if not parsed['notBefore'] <= datetime.datetime.now(datetime.timezone.utc) <= parsed['notAfter']:
                    raise Failure('certificate_date_invalid')
    if len(set(ids)) != len(ids):
        raise Failure('duplicate_iot_client_ids')
    return {'environment_consistent': True, 'iot_endpoint_matches_account': True, 'certificates_current': True}


def runtime_config(config, manifest, settings):
    old = config['services']
    out = {'services': {}, 'volumes': {k: {'external': True, 'name': v} for k, v in VOLUMES.items()}}
    dependencies = {'postgres': {'condition': 'service_healthy'}, 'redis': {'condition': 'service_healthy'}}
    for name in sorted(SERVICES):
        s = {'restart': 'always', 'pull_policy': 'never', 'environment': copy.deepcopy(old[name].get('environment', {})),
             'labels': {'parkingfinder.release': manifest['release'], 'parkingfinder.source': manifest['source_sha256']},
             'logging': {'driver': 'json-file', 'options': {'max-size': '10m', 'max-file': '3'}}}
        if name in ('postgres', 'redis'):
            s['image'] = settings[name + '_image']
            if old[name].get('command'):
                s['command'] = old[name]['command']
            volume = 'pgdata' if name == 'postgres' else 'redisdata'
            target = '/var/lib/postgresql/data' if name == 'postgres' else '/data'
            s['volumes'] = [{'type': 'volume', 'source': volume, 'target': target}]
            if name == 'postgres':
                test = ['CMD-SHELL', 'pg_isready -h 127.0.0.1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"']
            else:
                s['environment']['REDISCLI_AUTH'] = redis_password(old[name])
                test = ['CMD', 'redis-cli', 'ping']
            s['healthcheck'] = {'test': test, 'interval': '5s', 'timeout': '3s', 'retries': 12, 'start_period': '15s'}
        else:
            kind = 'api' if name == 'api' else 'services'
            s['image'] = manifest['images'][kind]['tag']
            s['depends_on'] = copy.deepcopy(dependencies)
            if name != 'api':
                s['command'] = ['/app/' + name]
                s['volumes'] = [{'type': 'bind', 'source': '/opt/iot/secrets', 'target': '/secrets',
                                 'read_only': True, 'bind': {'create_host_path': False}}]
            if name == 'api':
                s['ports'] = ['127.0.0.1:8080:8080']
                s['healthcheck'] = {'test': ['CMD', '/app/healthcheck'], 'interval': '5s', 'timeout': '4s', 'retries': 12, 'start_period': '10s'}
            elif name == 'webhook':
                s['ports'] = ['9090:9090']
            elif name == 'gateway':
                s['ports'] = ['5684:5684/udp']
        out['services'][name] = s
    return transform_dollars(out, encode=True)


def compose(directory, *args, timeout=180):
    return run(DOCKER + ['compose', '--env-file', '/dev/null', '--project-directory', str(directory),
                        '-p', PROJECT, '-f', str(directory / 'runtime.compose.json'), *args], timeout=timeout)


def preflight(manifest, settings):
    previous = current()
    items = containers()
    assert_managed(items, previous)
    volumes = volume_info()
    config, hashes = resolved_config()
    checks = check_configuration(config, manifest)
    for kind in ['postgres', 'redis']:
        image = json.loads(run(DOCKER + ['image', 'inspect', settings[kind + '_image']]).stdout)[0]
        if image['Id'] != settings[kind + '_image'] or image['Architecture'] != 'arm64' or image['Os'] != 'linux':
            raise Failure('database_image_mismatch')
    free = shutil.disk_usage(ROOT).free
    required = (2 * manifest['artifacts']['images.tar']['size'] + 2 * sum(v['size'] for v in manifest['images'].values())
                + sum(v['size_kib'] for v in volumes.values()) * 1024 + 512 * 1024 * 1024)
    if free < required:
        raise Failure('insufficient_disk_for_release_and_backup')
    return config, hashes, volumes, {'ok': True, 'phase': 'preflight', 'previous': previous,
                                   'containers': len(items), 'free_bytes': free, 'required_free_bytes': required, **checks}


def assert_no_writers(volumes):
    for c in containers():
        if not c['running']:
            continue
        for mount in c['mounts']:
            source = str(mount.get('Source', ''))
            if mount.get('Name') in VOLUMES.values() or any(source and (source.startswith(v['path']) or v['path'].startswith(source.rstrip('/') + '/')) for v in volumes.values()):
                raise Failure('volume_has_running_container_writer')
    for name in ['postgres', 'redis-server']:
        if run(['pgrep', '-x', name], check=False).returncode == 0:
            raise Failure('native_or_remaining_database_writer')
    if (Path(volumes['pgdata']['path']) / 'postmaster.pid').exists():
        raise Failure('postgres_pid_file_present')


def backup(volumes, release):
    assert_no_writers(volumes)
    directory = ROOT / 'backups' / (release + '-' + datetime.datetime.now(datetime.timezone.utc).strftime('%Y%m%dT%H%M%S%fZ'))
    directory.mkdir(mode=0o700)
    records = []
    for kind, v in volumes.items():
        root = Path(v['path'])
        paths = list(root.rglob('*'))
        if any(p.is_symlink() for p in paths):
            raise Failure('external_data_symlink_requires_review')
        expected = {'.': ('directory', 0)}
        for p in paths:
            if not (p.is_file() or p.is_dir()):
                raise Failure('unsupported_data_file_type')
            expected[str(p.relative_to(root))] = ('directory', 0) if p.is_dir() else ('file', p.stat().st_size)
        target = directory / (kind + '.tar.gz')
        run(['tar', '--numeric-owner', '-czpf', str(target), '-C', str(root), '.'], timeout=120)
        target.chmod(0o600)
        # Read the complete gzip stream to verify integrity without exposing any rows.
        with gzip.open(target, 'rb') as f:
            for _ in iter(lambda: f.read(1024 * 1024), b''):
                pass
        with tarfile.open(target, 'r:gz') as archive:
            actual = {}
            for member in archive:
                name = member.name[2:] if member.name.startswith('./') else member.name
                name = name.rstrip('/') or '.'
                if name in actual or not (member.isdir() or member.isfile()):
                    raise Failure('unexpected_backup_member')
                actual[name] = ('directory', 0) if member.isdir() else ('file', member.size)
            if actual != expected:
                raise Failure('backup_member_mismatch')
        run(['tar', '--compare', '--gzip', '--file', str(target), '-C', str(root)], timeout=120)
        records.append({'volume': v['name'], 'path': str(target), 'size': target.stat().st_size, 'sha256': digest(target)})
    write_json(directory / 'manifest.json', {'release': release, 'archives': records})
    return records


def database_checks():
    items = {c['service']: c for c in containers() if c['project'] == PROJECT}
    pg = items['postgres']['id']
    query = "SELECT (current_setting('server_version_num')::int / 10000 = 16 AND to_regclass('public.spot_status_history') IS NOT NULL AND to_regclass('public.parking_spots') IS NOT NULL AND to_regclass('public.ux_spot_ts') IS NOT NULL AND EXISTS(SELECT 1 FROM pg_extension WHERE extname='postgis'))::int;"
    shell = 'PGPASSWORD="$POSTGRES_PASSWORD" psql -h 127.0.0.1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -v ON_ERROR_STOP=1 -tA'
    result = run(DOCKER + ['exec', '-i', pg, 'sh', '-c', shell], data=('SELECT 1;\n' + query + '\n').encode()).stdout.decode().split()
    if result != ['1', '1']:
        raise Failure('postgres_auth_or_schema_check_failed')
    result = run(DOCKER + ['exec', items['redis']['id'], 'redis-cli', 'ping']).stdout.decode().strip()
    if result != 'PONG':
        raise Failure('redis_auth_check_failed')
    return {'postgres_auth_schema': True, 'redis_auth': True}


def http_check(port, path, expected):
    connection = http.client.HTTPConnection('127.0.0.1', port, timeout=5)
    try:
        connection.request('GET', path)
        response = connection.getresponse()
        if response.status != expected:
            raise Failure('http_readiness_failed:' + str(port))
    finally:
        connection.close()


def websocket_check():
    with socket.create_connection(('127.0.0.1', 8080), timeout=5) as sock:
        key = base64.b64encode(os.urandom(16)).decode()
        request = f'GET /ws/spots HTTP/1.1\r\nHost: 127.0.0.1:8080\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\n\r\n'
        sock.sendall(request.encode())
        data = b''
        while b'\r\n\r\n' not in data and len(data) < 8192:
            chunk = sock.recv(1024)
            if not chunk:
                break
            data += chunk
        if not data.startswith(b'HTTP/1.1 101 '):
            raise Failure('websocket_upgrade_failed')


def mqtt_socket(pid):
    total = 0
    for name in ['tcp', 'tcp6']:
        p = Path('/proc') / str(pid) / 'net' / name
        for line in p.read_text().splitlines()[1:]:
            fields = line.split()
            if len(fields) >= 4 and fields[2].split(':')[-1].upper() == '22B3' and fields[3] == '01':
                total += 1
    return total > 0


def verify(release, observe=True):
    manifest, settings = validate_release(ROOT / 'releases' / release)
    checks = database_checks()
    http_check(8080, '/api/spots', 200)
    websocket_check()
    http_check(9090, '/', 404)
    before = {c['service']: c for c in containers() if c['project'] == PROJECT}
    if set(before) != SERVICES or any(not c['running'] or c['oom'] or c['release'] != release for c in before.values()):
        raise Failure('service_state_mismatch')
    for name, c in before.items():
        expected = {settings[name + '_image']} if name in ('postgres', 'redis') else image_ids(manifest['images']['api' if name == 'api' else 'services'])
        if c['image_id'] not in expected:
            raise Failure('running_image_identity_mismatch')
    if observe:
        time.sleep(30)
    after = {c['service']: c for c in containers() if c['project'] == PROJECT}
    if set(after) != SERVICES or any(not c['running'] or c['oom'] or c['restarts'] != before[n]['restarts']
                                   or c['id'] != before[n]['id'] or c['release'] != release
                                   or c['image_id'] != before[n]['image_id'] for n, c in after.items()):
        raise Failure('unstable_service_state')
    if any(after[name]['health'] != 'healthy' for name in ['postgres', 'redis', 'api']):
        raise Failure('service_health_failed')
    mqtt = {}
    for name in ['worker', 'gateway']:
        c = after[name]
        logs = run(DOCKER + ['logs', '--tail', '300', c['id']], check=False)
        content = (logs.stdout + logs.stderr).decode(errors='replace')
        connected = 'connected to AWS IoT Core as ' in content if name == 'worker' else '[MQTT] Connected OK' in content
        subscribed = ('subscribed to: ' in content) if name == 'worker' else True
        failed = any(x in content.lower() for x in ['connection lost:', 'subscribe error:', 'connect error:', 'connection failed:', 'load latest spots from postgres failed:', 'redis preload failed'])
        mqtt[name] = bool(connected and subscribed and not failed and mqtt_socket(c['pid']))
    if not all(mqtt.values()):
        raise Failure('mqtt_readiness_not_verified')
    checks.update(http_api=True, websocket_upgrade=True, webhook_http_liveness=True,
                  mqtt_connection=mqtt, stable_observation_seconds=30 if observe else 0,
                  real_device_ingestion='not_run', webhook_mqtt_publish='not_run')
    return checks


def lock(nonblocking=True):
    fd = os.open(ROOT / 'deploy.lock', os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | (fcntl.LOCK_NB if nonblocking else 0))
    except BlockingIOError:
        os.close(fd)
        raise Failure('another_deployment_active') from None
    return fd


def status():
    active = False
    try:
        fd = lock()
    except Failure:
        active = True
    else:
        os.close(fd)
    items = containers()
    state_file = HERE / 'state.json'
    state = json.loads(state_file.read_text()) if state_file.exists() else {}
    return {'ok': True, 'phase': 'status', 'operation_active': active, 'current': current(),
            'running_container_count': sum(c['running'] for c in items),
            'services': [{k: c[k] for k in ['name', 'service', 'release', 'status', 'health', 'restarts', 'oom', 'image_id']} for c in items],
            'last_operation': {k: state.get(k) for k in ['phase', 'ok', 'error', 'rollback_completed']}}


def hold_stop_guard():
    # Keep the same deployment lock until the client has submitted normal Stop.
    fd = lock()
    try:
        if current() or any(c['running'] for c in containers()):
            raise Failure('instance_stop_not_safe')
        emit(ok=True, phase='stop_guard_held')
        select.select([sys.stdin], [], [], 180)
    finally:
        os.close(fd)


def image_ids(image):
    return {image['id'], image['config_id']}


def load_images(directory, manifest):
    run(DOCKER + ['image', 'load', '-i', str(directory / 'images.tar')], timeout=180)
    for image in manifest['images'].values():
        actual = json.loads(run(DOCKER + ['image', 'inspect', image['tag']]).stdout)[0]
        if (actual['Id'] not in image_ids(image) or actual['Architecture'] != 'arm64' or actual['Os'] != 'linux'
                or actual['Config'].get('Labels', {}).get('parkingfinder.source') != manifest['source_sha256']):
            raise Failure('loaded_image_identity_mismatch')


def restore(previous, release):
    items = containers()
    # Fail closed if any container belongs to another actor/release.
    if any(c['project'] != PROJECT or c['service'] not in SERVICES
           or (c['release'] not in {previous, release} and not known_stopped_attempt(c)) for c in items):
        raise Failure('rollback_ownership_mismatch')
    if (HERE / 'runtime.compose.json').exists():
        compose(HERE, 'stop', '--timeout', '30', timeout=90)
    if previous:
        directory = ROOT / 'releases' / previous
        previous_manifest, _ = validate_release(directory)
        if not (directory / 'runtime.compose.json').is_file():
            raise Failure('previous_runtime_config_missing')
        old_state = json.loads((directory / 'state.json').read_text())
        if digest(directory / 'runtime.compose.json') != old_state.get('runtime_config_sha256'):
            raise Failure('previous_runtime_config_changed')
        load_images(directory, previous_manifest)
        compose(directory, 'up', '-d', '--no-build', '--pull', 'never', '--wait', '--wait-timeout', '120')
        verify(previous)
        write_json(ROOT / 'current.json', {'release': previous})
    else:
        if any(c['running'] for c in containers()):
            raise Failure('first_recovery_rollback_incomplete')
        if current() == release:
            # This pointer is solely tool-owned; database contents are never restored automatically.
            (ROOT / 'current.json').unlink()
    return True


def apply(manifest, settings):
    global DEADLINE
    fd = lock()
    DEADLINE = time.monotonic() + 900
    release = manifest['release']
    state = {'release': release, 'ok': False, 'phase': 'preflight', 'rollback_completed': False}
    previous = current()
    mutated = False
    try:
        if previous == release:
            return {'ok': True, 'phase': 'already_current', 'release': release, 'checks': verify(release)}
        config, hashes, volumes, report = preflight(manifest, settings)
        state['previous'] = previous
        state['original_config_hashes'] = hashes
        state['phase'] = 'prepared'
        write_json(HERE / 'state.json', state)
        write_json(HERE / 'runtime.compose.json', runtime_config(config, manifest, settings))
        state['runtime_config_sha256'] = digest(HERE / 'runtime.compose.json')
        compose(HERE, 'config', '--quiet')
        if previous:
            mutated = True
            compose(ROOT / 'releases' / previous, 'stop', '--timeout', '30', timeout=90)
        state['phase'] = 'backup'
        write_json(HERE / 'state.json', state)
        state['backups'] = backup(volumes, release)
        state['phase'] = 'loading_images'
        write_json(HERE / 'state.json', state)
        load_images(HERE, manifest)
        _, fresh_hashes = resolved_config()
        if hashes != fresh_hashes:
            raise Failure('original_configuration_changed_during_deploy')
        assert_no_writers(volumes)
        state['phase'] = 'starting_databases'
        write_json(HERE / 'state.json', state)
        mutated = True
        compose(HERE, 'up', '-d', '--no-build', '--pull', 'never', '--wait', '--wait-timeout', '120', 'postgres', 'redis')
        state['database_checks'] = database_checks()
        state['phase'] = 'starting_api'
        write_json(HERE / 'state.json', state)
        compose(HERE, 'up', '-d', '--no-build', '--pull', 'never', '--wait', '--wait-timeout', '120', 'api')
        http_check(8080, '/api/spots', 200)
        websocket_check()
        state['phase'] = 'starting_ingestion'
        write_json(HERE / 'state.json', state)
        compose(HERE, 'up', '-d', '--no-build', '--pull', 'never', '--wait', '--wait-timeout', '120', 'worker', 'gateway', 'webhook')
        state['phase'] = 'verifying'
        write_json(HERE / 'state.json', state)
        state['checks'] = verify(release)
        write_json(ROOT / 'current.json', {'release': release})
        state.update(ok=True, phase='complete')
        write_json(HERE / 'state.json', state)
        return {'ok': True, 'phase': 'complete', 'release': release, 'checks': state['checks'], 'backups': state['backups']}
    except Exception as error:
        state['error'] = str(error) if isinstance(error, Failure) else type(error).__name__
        state['phase'] = 'failed'
        DEADLINE = time.monotonic() + 240
        try:
            state['rollback_completed'] = restore(previous, release) if mutated else True
        except Exception:
            state['rollback_completed'] = False
        write_json(HERE / 'state.json', state)
        return {k: state[k] for k in ['ok', 'phase', 'error', 'rollback_completed']}
    finally:
        DEADLINE = None
        os.close(fd)


def main():
    global DEADLINE
    os.umask(0o077)
    action = sys.argv[1] if len(sys.argv) > 1 else 'status'
    if action == 'install':
        install(sys.argv[2])
        return
    if HERE.parent != ROOT / 'releases':
        raise Failure('runner_not_installed')
    manifest, settings = validate_release(HERE)
    if action == 'preflight':
        emit(**preflight(manifest, settings)[3])
    elif action == 'apply':
        emit(**apply(manifest, settings))
    elif action == 'status':
        emit(**status())
    elif action == 'guard-stop':
        hold_stop_guard()
    elif action == 'rollback':
        fd = lock()
        DEADLINE = time.monotonic() + 300
        try:
            state = json.loads((HERE / 'state.json').read_text())
            if current() not in {manifest['release'], state.get('previous')}:
                raise Failure('rollback_current_release_mismatch')
            restored = restore(state.get('previous'), manifest['release'])
            state.update(phase='rolled_back', rollback_completed=restored)
            write_json(HERE / 'state.json', state)
            emit(ok=restored, phase='rollback')
        finally:
            DEADLINE = None
            os.close(fd)
    else:
        raise Failure('unknown_operation')


if __name__ == '__main__':
    try:
        main()
    except Exception as error:
        emit(ok=False, error=str(error) if isinstance(error, Failure) else type(error).__name__)
