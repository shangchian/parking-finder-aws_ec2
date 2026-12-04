#!/usr/bin/env python3
"""ParkingFinder deployment client. Defaults to read-only plan; never logs secrets."""
import argparse
import base64
import datetime
import hashlib
import ipaddress
import json
import os
from pathlib import Path, PurePosixPath
import re
import select
import shutil
import stat
import subprocess
import sys
import tarfile
import time

HERE = Path(__file__).resolve().parent
SOURCE = HERE.parent
WORKSPACE = SOURCE.parents[1]
COST_MODEL = SOURCE.parent / 'docs' / 'operating-cost'
RUNTIME = HERE / '.runtime'
TARGET = ('427979937245', 'ap-northeast-1', 'i-0b211cf1be961f2dc')
RELEASE_RE = re.compile(r'pf-[0-9]{8}t[0-9]{6}z-[0-9a-f]{12}')


class Failure(Exception):
    pass


def digest(path):
    h = hashlib.sha256()
    with open(path, 'rb') as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b''):
            h.update(chunk)
    return h.hexdigest()


def emit(event, **fields):
    print(json.dumps({'event': event, **fields}, ensure_ascii=False), flush=True)


def run(args, *, data=None, timeout=60, env=None):
    try:
        p = subprocess.run(args, input=data, capture_output=True, timeout=timeout, env=env)
    except subprocess.TimeoutExpired:
        raise Failure('command_timeout') from None
    if p.returncode:
        hint = 'aws_session_expired' if b'session has expired' in p.stderr else 'command_failed'
        raise Failure(f'{hint}:{Path(args[0]).name}:exit{p.returncode}')
    return p.stdout


def write_json(path, value):
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC | os.O_NOFOLLOW, 0o600)
    with os.fdopen(fd, 'w') as f:
        os.fchmod(f.fileno(), 0o600)
        json.dump(value, f, ensure_ascii=False, indent=2)
        f.write('\n')


def source_files():
    names = ['go.mod', 'go.sum', '.dockerignore', 'build/Dockerfile', 'build/api.Dockerfile']
    for folder in ['cmd', 'internal', 'pkg', 'sql']:
        names += [str(p.relative_to(SOURCE)) for p in (SOURCE / folder).rglob('*')
                  if p.is_file() and p.suffix in ('.go', '.sql', '.bin')]
    for name in sorted(set(names)):
        p = SOURCE / name
        if p.is_symlink() or not p.resolve().is_relative_to(SOURCE) or not p.is_file():
            raise Failure('unsafe_source_path')
        yield name, p


def check_release_cost_sources(manifest):
    groups = json.loads((COST_MODEL / 'implementation.json').read_text(encoding='utf-8'))
    prefix = 'AWS-EC2/iot-parking/'
    patterns = {path.removeprefix(prefix) for group in groups.values() for path in group['paths']
                if path.startswith(prefix)}

    def monitored(name):
        return any(PurePosixPath('/' + name).match('/' + pattern) for pattern in patterns)

    archived = {name: value for name, value in manifest['source_files'].items() if monitored(name)}
    current = {name: digest(path) for name, path in source_files() if monitored(name)}
    differences = [name for name in sorted(archived.keys() | current.keys()) if archived.get(name) != current.get(name)]
    if differences:
        raise Failure('release_cost_source_mismatch:' + ','.join(differences))


def settings():
    c = json.loads((HERE / 'settings.json').read_text())
    if (c['account'], c['region'], c['instance_id']) != TARGET:
        raise Failure('target_settings_mismatch')
    if c['remote_root'] != '/opt/iot/parkingfinder-deploy' or c['ssh_user'] != 'ubuntu':
        raise Failure('remote_settings_mismatch')
    for name in os.environ:
        if name.startswith(('AWS_', 'COMPOSE_', 'DOCKER_')):
            raise Failure('environment_override_refused:' + name)
    RUNTIME.mkdir(exist_ok=True, mode=0o700)
    if RUNTIME.is_symlink():
        raise Failure('unsafe_runtime_directory')
    RUNTIME.chmod(0o700)
    return c


class Client:
    def __init__(self, config):
        self.c = config
        self.owned_start = False
        self.launch = None
        self.ip = None
        self.options = None

    def aws(self, service, action, *args):
        allowed = {('sts', 'get-caller-identity'), ('ec2', 'describe-instances'),
                   ('ec2', 'start-instances'), ('ec2', 'stop-instances'), ('iot', 'describe-endpoint')}
        if (service, action) not in allowed:
            raise Failure('aws_action_refused')
        env = {**os.environ, 'AWS_PAGER': '', 'AWS_EC2_METADATA_DISABLED': 'true',
               'AWS_IGNORE_CONFIGURED_ENDPOINT_URLS': 'true'}
        output = run([self.c['aws_cli'], '--profile', 'parkingfinder', '--region', self.c['region'],
                      '--no-cli-pager', '--no-cli-auto-prompt', '--cli-connect-timeout', '8',
                      '--cli-read-timeout', '20', service, action, *args, '--output', 'json'],
                     env=env, timeout=35)
        return json.loads(output)

    def identity(self):
        identity = self.aws('sts', 'get-caller-identity')
        if identity.get('Account') != self.c['account']:
            raise Failure('aws_account_mismatch')
        return {k: identity[k] for k in ('Account', 'Arn')}

    def instance(self):
        response = self.aws('ec2', 'describe-instances', '--instance-ids', self.c['instance_id'])
        values = [i for r in response['Reservations'] for i in r['Instances']]
        if len(values) != 1 or values[0]['InstanceId'] != self.c['instance_id']:
            raise Failure('instance_mismatch')
        return values[0]

    def start_if_needed(self):
        self.identity()
        i = self.instance()
        if i['State']['Name'] == 'stopped':
            r = self.aws('ec2', 'start-instances', '--instance-ids', self.c['instance_id'])
            transition = r['StartingInstances'][0]
            if transition['InstanceId'] != self.c['instance_id'] or transition['PreviousState']['Name'] != 'stopped':
                raise Failure('start_ownership_uncertain')
            self.owned_start = True
            emit('instance_start_requested', instance=self.c['instance_id'])
        elif i['State']['Name'] != 'running':
            raise Failure('instance_transition_in_progress')
        until = time.monotonic() + 180
        while time.monotonic() < until:
            i = self.instance()
            if i['State']['Name'] == 'running' and i.get('PublicIpAddress'):
                self.launch = i['LaunchTime']
                return i
            time.sleep(5)
        raise Failure('instance_start_timeout')

    def connect(self):
        self.identity()
        i = self.instance()
        if i['State']['Name'] != 'running' or not i.get('PublicIpAddress'):
            raise Failure('instance_not_running')
        self.ip = str(ipaddress.IPv4Address(i['PublicIpAddress']))
        key = WORKSPACE / 'RemoteCertFile/find-parking-area.pem'
        metadata = key.lstat()
        if not stat.S_ISREG(metadata.st_mode) or metadata.st_uid != os.getuid() or metadata.st_mode & 0o077:
            raise Failure('unsafe_login_key_metadata')
        matches = set()
        until = time.monotonic() + 60
        while time.monotonic() < until:
            p = subprocess.run(['ssh-keyscan', '-T', '5', '-t', 'ed25519', self.ip],
                               capture_output=True, timeout=15)
            for line in p.stdout.decode().splitlines():
                fields = line.split()
                if len(fields) == 3 and fields[:2] == [self.ip, 'ssh-ed25519']:
                    raw = base64.b64decode(fields[2], validate=True)
                    fp = 'SHA256:' + base64.b64encode(hashlib.sha256(raw).digest()).decode().rstrip('=')
                    if fp == self.c['host_fingerprint']:
                        matches.add(f"{self.c['instance_id']},{self.ip} ssh-ed25519 {fields[2]}")
            if matches:
                break
            time.sleep(3)
        if len(matches) != 1:
            raise Failure('trusted_host_fingerprint_not_matched')
        known = RUNTIME / 'known_hosts'
        fd = os.open(known, os.O_WRONLY | os.O_CREAT | os.O_TRUNC | os.O_NOFOLLOW, 0o600)
        with os.fdopen(fd, 'w') as f:
            os.fchmod(f.fileno(), 0o600)
            f.write(next(iter(matches)) + '\n')
        self.options = ['-F', '/dev/null', '-i', str(key), '-o', 'IdentitiesOnly=yes',
                        '-o', 'IdentityAgent=none', '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=10',
                        '-o', 'HostKeyAlgorithms=ssh-ed25519', '-o', 'StrictHostKeyChecking=yes',
                        '-o', 'UserKnownHostsFile=' + str(known), '-o', 'GlobalKnownHostsFile=/dev/null',
                        '-o', 'HostKeyAlias=' + self.c['instance_id'], '-o', 'ForwardAgent=no',
                        '-o', 'UpdateHostKeys=no', '-o', 'ServerAliveInterval=10', '-o', 'ServerAliveCountMax=3']
        emit('ssh_identity_verified', instance=self.c['instance_id'], public_ip=self.ip)

    def ssh(self, command, data=None, timeout=90):
        return run(['ssh', *self.options, '-T', 'ubuntu@' + self.ip, command],
                   data=data, timeout=timeout)

    def call_remote(self, release, operation, timeout=90):
        if not RELEASE_RE.fullmatch(release) or operation not in ('preflight', 'apply', 'status', 'rollback'):
            raise Failure('remote_action_refused')
        path = self.c['remote_root'] + '/releases/' + release + '/remote.py'
        raw = self.ssh(f'sudo -n python3 {path} {operation}', timeout=timeout)
        rows = []
        for line in raw.splitlines():
            try:
                rows.append(json.loads(line))
            except (ValueError, UnicodeError):
                raise Failure('unexpected_remote_output') from None
        if not rows:
            raise Failure('missing_remote_result')
        for row in rows:
            emit('remote', **{'result': row})
        return rows[-1]

    def stage(self, directory, manifest):
        release = manifest['release']
        if not RELEASE_RE.fullmatch(release):
            raise Failure('invalid_release')
        # Gate capacity before uploading or duplicating large files. The apply gate repeats it.
        required = (2 * sum(v['size'] for v in manifest['artifacts'].values())
                    + 2 * sum(v['size'] for v in manifest['images'].values()) + 512 * 1024 * 1024)
        capacity = """import json,shutil,subprocess\nfrom pathlib import Path\nsize=0\nfor name in ['iot-parking_pgdata','iot-parking_redisdata']:\n p=Path('/var/lib/docker/volumes')/name/'_data'\n if p.is_symlink() or not p.is_dir():raise SystemExit(2)\n size+=int(subprocess.check_output(['du','-sk',str(p)]).split()[0])*1024\nfree=shutil.disk_usage('/opt/iot').free\nprint(json.dumps({'ok':free>=REQUIRED+size,'free_bytes':free,'required_free_bytes':REQUIRED+size}))\n"""
        capacity_result = json.loads(self.ssh('sudo -n python3 -', data=('REQUIRED=' + str(required) + '\n' + capacity).encode()))
        if not capacity_result.get('ok'):
            raise Failure('insufficient_disk_before_upload')
        emit('upload_capacity_verified', **capacity_result)
        # The bootstrap creates only the fixed deployment tree and owner-only upload directory.
        code = """import os,pwd,stat\nfrom pathlib import Path\nroot=Path('/opt/iot/parkingfinder-deploy')\nfor p in [root,root/'staging',root/'releases',root/'backups']:\n if p.is_symlink():raise SystemExit(2)\n p.mkdir(exist_ok=True,mode=0o711)\n if p.stat().st_uid!=0:raise SystemExit(2)\nstage=root/'staging'/RELEASE\nif stage.is_symlink():raise SystemExit(2)\nstage.mkdir(exist_ok=True,mode=0o700)\nu=pwd.getpwnam('ubuntu');os.chown(stage,u.pw_uid,u.pw_gid);stage.chmod(0o700)\n"""
        self.ssh('sudo -n python3 -', data=('RELEASE=' + repr(release) + '\n' + code).encode())
        destination = self.c['remote_root'] + '/staging/' + release
        for name in ('manifest.json', 'settings.json', 'remote.py', 'images.tar', 'source.tar.gz'):
            p = directory / name
            if p.is_symlink() or not p.is_file():
                raise Failure('unsafe_release_file')
            run(['scp', *self.options, '-q', str(p), 'ubuntu@' + self.ip + ':' + destination + '/' + name], timeout=300)
        bootstrap = f"""import hashlib,subprocess\nfrom pathlib import Path\np=Path({destination!r})/'remote.py'\nif p.is_symlink() or hashlib.sha256(p.read_bytes()).hexdigest()!={manifest['artifacts']['remote.py']['sha256']!r}:raise SystemExit(2)\nr=subprocess.run(['python3',str(p),'install',{digest(directory/'manifest.json')!r}]);raise SystemExit(r.returncode)\n"""
        result = self.ssh('sudo -n python3 -', data=bootstrap.encode(), timeout=120)
        if not json.loads(result.splitlines()[-1]).get('ok'):
            raise Failure('release_install_failed')
        emit('release_staged', release=release)

    def stop_after_safe_failure(self, release):
        if not self.owned_start:
            return
        self.identity()
        i = self.instance()
        if i.get('LaunchTime') != self.launch or i['State']['Name'] != 'running':
            raise Failure('instance_lifecycle_changed')
        if not RELEASE_RE.fullmatch(release):
            raise Failure('invalid_release')
        path = self.c['remote_root'] + '/releases/' + release + '/remote.py'
        guard = subprocess.Popen(['ssh', *self.options, '-T', 'ubuntu@' + self.ip,
                                  f'sudo -n python3 {path} guard-stop'],
                                 stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
        try:
            if not select.select([guard.stdout], [], [], 30)[0]:
                raise Failure('stop_guard_timeout')
            report = json.loads(guard.stdout.readline())
            if report != {'ok': True, 'phase': 'stop_guard_held'} or guard.poll() is not None:
                raise Failure('stop_guard_not_acquired')
            self.aws('ec2', 'stop-instances', '--instance-ids', self.c['instance_id'])
        finally:
            if guard.stdin:
                guard.stdin.close()
            try:
                guard.wait(timeout=5)
            except subprocess.TimeoutExpired:
                guard.terminate()
                guard.wait(timeout=5)
        until = time.monotonic() + 180
        while time.monotonic() < until:
            if self.instance()['State']['Name'] == 'stopped':
                emit('instance_restored_stopped')
                return
            time.sleep(5)
        raise Failure('normal_stop_not_confirmed')


def docker(config, *args, timeout=600):
    endpoint = run(['docker', 'context', 'inspect', config['docker_context'], '--format', '{{.Endpoints.docker.Host}}']).decode().strip()
    if endpoint != config['docker_socket']:
        raise Failure('local_docker_endpoint_mismatch')
    return run(['docker', '--context', config['docker_context'], *args], timeout=timeout)


def build(config):
    files = {name: digest(p) for name, p in source_files()}
    source_hash = hashlib.sha256(json.dumps(files, sort_keys=True).encode()).hexdigest()
    release = 'pf-' + datetime.datetime.now(datetime.timezone.utc).strftime('%Y%m%dt%H%M%Sz') + '-' + source_hash[:12]
    directory = RUNTIME / 'releases' / release
    directory.mkdir(parents=True, mode=0o700)
    images = {}
    emit('build_validation_started')
    docker(config, 'build', '--platform', 'linux/arm64', '--target', 'verify', '-f', str(SOURCE / 'build/Dockerfile'), str(SOURCE))
    for kind, filename in [('services', 'Dockerfile'), ('api', 'api.Dockerfile')]:
        tag = 'parkingfinder-' + kind + ':' + release
        docker(config, 'build', '--platform', 'linux/arm64', '--label', 'parkingfinder.source=' + source_hash,
               '-f', str(SOURCE / 'build' / filename), '-t', tag, str(SOURCE))
        image = json.loads(docker(config, 'image', 'inspect', tag))[0]
        if image['Architecture'] != 'arm64' or image['Os'] != 'linux':
            raise Failure('image_platform_mismatch')
        images[kind] = {'tag': tag, 'id': image['Id'], 'size': image['Size']}
        emit('image_built', kind=kind, image_id=image['Id'])
    if files != {name: digest(p) for name, p in source_files()}:
        raise Failure('source_changed_during_build')
    docker(config, 'image', 'save', '-o', str(directory / 'images.tar'), *[i['tag'] for i in images.values()])
    # Desktop's containerd store uses a manifest ID; classic Docker uses the config ID.
    # Both are explicitly recorded from this archive, never inferred on the server.
    with tarfile.open(directory / 'images.tar') as archive:
        entries = json.load(archive.extractfile('manifest.json'))
        for image in images.values():
            matches = [entry for entry in entries if image['tag'] in (entry.get('RepoTags') or [])]
            if len(matches) != 1:
                raise Failure('archive_image_identity_missing')
            config_bytes = archive.extractfile(matches[0]['Config']).read()
            metadata = json.loads(config_bytes)
            if (metadata.get('architecture') != 'arm64' or metadata.get('os') != 'linux'
                    or metadata.get('config', {}).get('Labels', {}).get('parkingfinder.source') != source_hash):
                raise Failure('archive_image_identity_mismatch')
            image['config_id'] = 'sha256:' + hashlib.sha256(config_bytes).hexdigest()
    with tarfile.open(directory / 'source.tar.gz', 'w:gz') as archive:
        for name, p in source_files():
            archive.add(p, arcname=name, recursive=False)
    for name in ('settings.json', 'remote.py'):
        shutil.copyfile(HERE / name, directory / name)
    manifest = {'schema': 1, 'release': release, 'source_sha256': source_hash, 'source_files': files,
                'git_head': run(['git', '-C', str(SOURCE), 'rev-parse', 'HEAD']).decode().strip(),
                'working_tree_dirty': bool(run(['git', '-C', str(SOURCE), 'status', '--porcelain'])),
                'images': images, 'artifacts': {name: {'sha256': digest(directory / name), 'size': (directory / name).stat().st_size}
                for name in ('settings.json', 'remote.py', 'images.tar', 'source.tar.gz')}}
    write_json(directory / 'manifest.json', manifest)
    emit('release_built', release=release, source_sha256=source_hash, directory=str(directory))
    return release


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action', choices=['plan', 'build', 'deploy', 'status', 'rollback'], nargs='?', default='plan')
    parser.add_argument('--release')
    args = parser.parse_args()
    if args.action in ('build', 'deploy'):
        budget = COST_MODEL / 'budget.py'
        result = subprocess.run([sys.executable, str(budget), 'release-check'], stdout=sys.stderr)
        if result.returncode:
            raise Failure('operating_cost_release_check_failed')
    c = settings()
    if args.action == 'build':
        build(c)
        return 0
    client = Client(c)
    identity = client.identity()
    instance = client.instance()
    emit('target_verified', identity=identity, instance=c['instance_id'], state=instance['State']['Name'])
    if args.action == 'plan':
        emit('plan', local_source=str(SOURCE), remote_root=c['remote_root'],
             commands=['build', 'deploy --release ID', 'status --release ID', 'rollback --release ID'],
             changes='release images and six managed services; preserve existing data and original configuration')
        return 0
    if not args.release or not RELEASE_RE.fullmatch(args.release):
        raise Failure('valid_release_required')
    directory = RUNTIME / 'releases' / args.release
    if args.action in ('status', 'rollback'):
        client.connect()
        result = client.call_remote(args.release, args.action, timeout=600 if args.action == 'rollback' else 120)
        return 0 if result.get('ok') else 1
    manifest = json.loads((directory / 'manifest.json').read_text())
    if manifest['release'] != args.release:
        raise Failure('release_manifest_mismatch')
    check_release_cost_sources(manifest)
    for name, info in manifest['artifacts'].items():
        if name not in ('settings.json', 'remote.py', 'images.tar', 'source.tar.gz') or digest(directory / name) != info['sha256']:
            raise Failure('release_artifact_changed')
    endpoint = client.aws('iot', 'describe-endpoint', '--endpoint-type', 'iot:Data-ATS')['endpointAddress']
    manifest['iot_endpoint_sha256'] = hashlib.sha256(endpoint.encode()).hexdigest()
    write_json(directory / 'manifest.json', manifest)
    try:
        client.start_if_needed()
        client.connect()
        client.stage(directory, manifest)
        preflight = client.call_remote(args.release, 'preflight', timeout=120)
        if not preflight.get('ok'):
            raise Failure('remote_preflight_failed')
        result = client.call_remote(args.release, 'apply', timeout=1200)
        write_json(directory / 'result.json', result)
        if not result.get('ok'):
            raise Failure('remote_deployment_failed')
        emit('deployment_verified', release=args.release, public_ip=client.ip, instance_state=client.instance()['State']['Name'])
        return 0
    except Exception:
        try:
            client.stop_after_safe_failure(args.release)
        except Exception:
            emit('instance_stop_not_proven_safe', note='inspect remote operation before stopping; no force stop')
        raise


if __name__ == '__main__':
    try:
        sys.exit(main())
    except Failure as error:
        emit('failed', code=str(error))
        sys.exit(1)
    except Exception as error:
        emit('failed', code=type(error).__name__)
        sys.exit(1)
