"""Offline deployment safety tests. No cloud, Docker daemon, credentials, or production data."""
import copy
from contextlib import ExitStack
import importlib.util
import io
import json
from pathlib import Path
import tarfile
import tempfile
import unittest
from unittest.mock import patch, MagicMock

SPEC = importlib.util.spec_from_file_location('remote', Path(__file__).with_name('remote.py'))
remote = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(remote)
CLIENT_SPEC = importlib.util.spec_from_file_location('deploy_client', Path(__file__).with_name('deploy.py'))
client_module = importlib.util.module_from_spec(CLIENT_SPEC)
CLIENT_SPEC.loader.exec_module(client_module)


def config():
    env = {'PG_URL': 'postgres://pf:synthetic%24pass@postgres:5432/parking', 'REDIS_ADDR': 'redis:6379',
           'REDIS_PASS': 'synthetic$redis'}
    services = {name: {'environment': copy.deepcopy(env)} for name in remote.SERVICES}
    services['postgres'] = {'environment': {'POSTGRES_USER': 'pf', 'POSTGRES_PASSWORD': 'synthetic$pass', 'POSTGRES_DB': 'parking'}}
    services['redis'] = {'command': ['redis-server', '--appendonly', 'yes', '--requirepass', 'synthetic$redis'], 'environment': {}}
    return {'services': services}


class DeploymentSafety(unittest.TestCase):
    def test_fixed_release_matches_only_monitored_packaged_sources(self):
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            rules = {'成本': {'paths': ['AWS-EC2/iot-parking/internal/tdx/*.sql', 'App/lib/map.dart']}}
            (root / 'implementation.json').write_text(json.dumps(rules))
            current = root / 'current.sql'
            current.write_text('current')
            name = 'internal/tdx/current.sql'
            old = 'internal/tdx/old.sql'
            other = 'cmd/unrelated/main.go'
            base = {name: client_module.digest(current), other: 'older unrelated content'}
            with patch.object(client_module, 'COST_MODEL', root), \
                    patch.object(client_module, 'source_files', return_value=[(name, current), (other, current)]):
                client_module.check_release_cost_sources({'source_files': base})
                for entries in ({}, {name: 'different digest'}, {**base, old: 'removed file'}):
                    with self.subTest(entries=entries), self.assertRaisesRegex(client_module.Failure, 'release_cost_source_mismatch'):
                        client_module.check_release_cost_sources({'source_files': entries})

    def test_unreviewed_cost_stops_release_before_build_or_cloud_access(self):
        for action in ('build', 'deploy'):
            with self.subTest(action=action), patch.object(client_module.sys, 'argv', ['deploy.py', action]), \
                    patch.object(client_module.subprocess, 'run') as command, \
                    patch.object(client_module, 'settings') as settings:
                command.return_value.returncode = 1
                with self.assertRaisesRegex(client_module.Failure, 'operating_cost_release_check_failed'):
                    client_module.main()
                budget = client_module.SOURCE.parent / 'docs' / 'operating-cost' / 'budget.py'
                command.assert_called_once_with([client_module.sys.executable, str(budget), 'release-check'],
                                                stdout=client_module.sys.stderr)
                settings.assert_not_called()

    def test_plan_status_and_rollback_can_enter_without_budget_report(self):
        for action in ('plan', 'status', 'rollback'):
            with self.subTest(action=action), patch.object(client_module.sys, 'argv', ['deploy.py', action]), \
                    patch.object(client_module.subprocess, 'run') as command, \
                    patch.object(client_module, 'settings', side_effect=ValueError('entered original flow')):
                with self.assertRaisesRegex(ValueError, 'entered original flow'):
                    client_module.main()
                command.assert_not_called()

    def test_inspection_accepts_missing_health_and_excludes_health_logs(self):
        for health in [None, {'Status': 'healthy', 'Log': [{'Output': 'private application output'}]}]:
            row = {'id': 'owned-id', 'name': '/worker', 'image_id': 'image', 'restarts': 0,
                   'state': {'Running': True, 'Pid': 123, 'Status': 'running', 'OOMKilled': False},
                   'labels': {'com.docker.compose.service': 'worker'}, 'mounts': [], 'ports': {}}
            if health is not None:
                row['state']['Health'] = health
            calls = [remote.subprocess.CompletedProcess([], 0, b'owned-id\n', b''),
                     remote.subprocess.CompletedProcess([], 0, json.dumps(row).encode(), b'')]
            with self.subTest(health=health is not None), patch.object(remote, 'run', side_effect=calls):
                result = remote.containers()
                self.assertEqual(result[0]['health'], 'healthy' if health else None)
                self.assertNotIn('private application output', json.dumps(result))
                self.assertNotIn('state', result[0])

    def test_literal_dollars_roundtrip(self):
        value = {'environment': {'PASSWORD': 'test$a ${UNSET:-bad} $$ tail'}, 'command': ['$SHELL']}
        encoded = remote.transform_dollars(value, encode=True)
        self.assertEqual(remote.transform_dollars(encoded, encode=False), value)

    def test_runtime_preserves_volumes_and_limits_ports(self):
        old = config()
        manifest = {'release': 'pf-20261109t000000z-0123456789ab', 'source_sha256': 'source',
                    'images': {'api': {'tag': 'api:release'}, 'services': {'tag': 'services:release'}}}
        result = remote.transform_dollars(remote.runtime_config(old, manifest, {'postgres_image': 'pg-id', 'redis_image': 'redis-id'}), encode=False)
        self.assertEqual(result['volumes'], {k: {'external': True, 'name': v} for k, v in remote.VOLUMES.items()})
        self.assertNotIn('ports', result['services']['postgres'])
        self.assertNotIn('ports', result['services']['redis'])
        self.assertEqual(result['services']['gateway']['ports'], ['5684:5684/udp'])
        self.assertEqual(result['services']['api']['ports'], ['127.0.0.1:8080:8080'])
        self.assertEqual(result['services']['webhook']['ports'], ['9090:9090'])
        self.assertEqual(result['services']['api']['environment']['REDIS_PASS'], 'synthetic$redis')
        self.assertEqual(result['services']['redis']['environment']['REDISCLI_AUTH'], 'synthetic$redis')
        self.assertTrue(all('build' not in v for v in result['services'].values()))
        self.assertNotIn('docker-entrypoint-initdb.d', json.dumps(result))
        self.assertEqual(old, config())

    def test_env_mismatch_blocks_before_certificate_reads(self):
        value = config()
        value['services']['api']['environment']['PG_URL'] = 'postgres://wrong:wrong@postgres/parking'
        with self.assertRaisesRegex(remote.Failure, 'postgres_environment_mismatch:api'):
            remote.check_configuration(value, {})

    def test_external_pg_endpoint_refused(self):
        value = config()
        value['services']['api']['environment']['PG_URL'] = 'postgres://pf:synthetic%24pass@example.com/parking'
        with self.assertRaises(remote.Failure):
            remote.check_configuration(value, {})

    def test_pg_query_cannot_override_valid_target(self):
        for option in ['host=another-host', 'user=another-user', 'password=another-password', 'dbname=other', 'port=5555']:
            value = config()
            value['services']['api']['environment']['PG_URL'] += '?' + option
            with self.subTest(option=option), self.assertRaisesRegex(remote.Failure, 'unsupported_postgres_url_options'):
                remote.check_configuration(value, {})

    def test_data_paths_cannot_bypass_preserved_volumes(self):
        value = config()
        value['services']['postgres']['environment']['PGDATA'] = '/tmp/new'
        with self.assertRaisesRegex(remote.Failure, 'postgres_data'):
            remote.check_configuration(value, {})
        for option, target in [('--dir', '/tmp/new'), ('--dbfilename', 'other.rdb'), ('--appenddirname', 'other')]:
            value = config()
            value['services']['redis']['command'] += [option, target]
            with self.subTest(option=option), self.assertRaisesRegex(remote.Failure, 'redis_data'):
                remote.check_configuration(value, {})

    def test_expired_deadline_does_not_execute_command(self):
        with patch.object(remote, 'DEADLINE', 1), patch.object(remote.time, 'monotonic', return_value=2), patch.object(remote.subprocess, 'run') as command:
            with self.assertRaisesRegex(remote.Failure, 'deadline_expired'):
                remote.run(['docker', 'fake'])
            command.assert_not_called()

    def test_capacity_failure_blocks_upload_and_install(self):
        client = client_module.Client({})
        manifest = {'release': 'pf-20261109t010000z-0123456789ab',
                    'artifacts': {'images.tar': {'size': 1024}}, 'images': {'api': {'size': 2048}}}
        with patch.object(client, 'ssh', return_value=b'{"ok":false}') as ssh, patch.object(client_module, 'run') as command:
            with self.assertRaisesRegex(client_module.Failure, 'insufficient_disk_before_upload'):
                client.stage(Path('/unused'), manifest)
            ssh.assert_called_once()
            command.assert_not_called()

    def test_unknown_redis_config_refused(self):
        with self.assertRaisesRegex(remote.Failure, 'unsupported_redis'):
            remote.redis_password({'command': ['redis-server', '/etc/redis.conf']})

    def test_existing_redis_appendfsync_mode_supported_without_weakening_gate(self):
        value = config()
        value['services']['redis']['command'] += ['--appendfsync', 'everysec']
        value['services']['api']['environment']['PG_URL'] = 'postgres://wrong:wrong@postgres/parking'
        with self.assertRaisesRegex(remote.Failure, 'postgres_environment_mismatch:api'):
            remote.check_configuration(value, {})
        value['services']['redis']['command'][-1] = 'no'
        with self.assertRaisesRegex(remote.Failure, 'redis_data_configuration'):
            remote.check_configuration(value, {})

    def test_wrong_project_or_release_refused(self):
        item = {'project': 'another-project', 'service': 'api', 'release': 'x', 'running': False}
        with self.assertRaises(remote.Failure):
            remote.assert_managed([item], None)
        item['project'] = remote.PROJECT
        with self.assertRaises(remote.Failure):
            remote.assert_managed([item], 'different')

    def test_stopped_owned_failed_attempt_can_be_retried(self):
        release = 'pf-20261109t000000z-0123456789ab'
        with tempfile.TemporaryDirectory() as directory, patch.object(remote, 'ROOT', Path(directory)):
            p = Path(directory) / 'releases' / release
            p.mkdir(parents=True)
            (p / 'state.json').write_text(json.dumps({'release': release, 'rollback_completed': True}))
            c = {'project': remote.PROJECT, 'service': 'api', 'release': release, 'running': False}
            remote.assert_managed([c], None)
            c['running'] = True
            with self.assertRaises(remote.Failure):
                remote.assert_managed([c], None)

    def test_global_volume_writer_blocks_backup(self):
        volumes = {'pgdata': {'path': '/var/lib/docker/volumes/iot-parking_pgdata/_data'}}
        c = {'running': True, 'mounts': [{'Name': 'iot-parking_pgdata'}]}
        with patch.object(remote, 'containers', return_value=[c]):
            with self.assertRaisesRegex(remote.Failure, 'running_container_writer'):
                remote.assert_no_writers(volumes)

    def test_parent_bind_mount_writer_blocks_backup(self):
        volumes = {'pgdata': {'path': '/var/lib/docker/volumes/iot-parking_pgdata/_data'}}
        c = {'running': True, 'mounts': [{'Source': '/var/lib/docker'}]}
        with patch.object(remote, 'containers', return_value=[c]):
            with self.assertRaisesRegex(remote.Failure, 'running_container_writer'):
                remote.assert_no_writers(volumes)

    def test_archive_paths_and_links_refused(self):
        for name, symlink in [('../escape', False), ('/absolute', False), ('file.go', True), ('unknown.go', False)]:
            with self.subTest(name=name), tempfile.TemporaryDirectory() as directory:
                p = Path(directory) / 'source.tar'
                with tarfile.open(p, 'w') as archive:
                    info = tarfile.TarInfo(name)
                    if symlink:
                        info.type = tarfile.SYMTYPE
                        info.linkname = '/etc/passwd'
                        archive.addfile(info)
                    else:
                        info.size = 1
                        archive.addfile(info, io.BytesIO(b'x'))
                with self.assertRaises(remote.Failure):
                    remote.archive_members(p, expected={'file.go': 'not-a-match'})

    def test_lock_excludes_second_operation(self):
        with tempfile.TemporaryDirectory() as directory, patch.object(remote, 'ROOT', Path(directory)):
            fd = remote.lock()
            try:
                with self.assertRaisesRegex(remote.Failure, 'another_deployment_active'):
                    remote.lock()
            finally:
                remote.os.close(fd)

    def test_command_errors_do_not_include_raw_output(self):
        p = remote.subprocess.CompletedProcess([], 3, b'secret output', b'private error payload')
        with patch.object(remote.subprocess, 'run', return_value=p):
            with self.assertRaises(remote.Failure) as error:
                remote.run(['docker', 'fake'])
            self.assertNotIn('secret', str(error.exception))
            self.assertNotIn('private', str(error.exception))

    def test_websocket_closed_peer_fails_without_looping(self):
        sock = MagicMock()
        sock.__enter__.return_value = sock
        sock.recv.return_value = b''
        with patch.object(remote.socket, 'create_connection', return_value=sock):
            with self.assertRaisesRegex(remote.Failure, 'websocket_upgrade_failed'):
                remote.websocket_check()
        sock.recv.assert_called_once()


class DeploymentRecovery(unittest.TestCase):
    def setUp(self):
        self.stack = ExitStack()
        self.addCleanup(self.stack.close)
        self.root = Path(self.stack.enter_context(tempfile.TemporaryDirectory()))
        self.release = 'pf-20261109t010000z-0123456789ab'
        self.previous = 'pf-20261109t000000z-0123456789ab'
        self.here = self.root / 'releases' / self.release
        self.here.mkdir(parents=True)
        self.stack.enter_context(patch.object(remote, 'ROOT', self.root))
        self.stack.enter_context(patch.object(remote, 'HERE', self.here))
        self.manifest = {'release': self.release}

    def mock(self, name, **kwargs):
        return self.stack.enter_context(patch.object(remote, name, **kwargs))

    def prepare(self, previous=None):
        self.mock('current', return_value=previous)
        self.mock('preflight', return_value=({}, {}, {}, {}))
        self.mock('runtime_config', return_value={})
        self.compose = self.mock('compose')
        self.mock('backup', return_value=[{'volume': 'preserved'}])
        self.mock('load_images')
        self.mock('resolved_config', return_value=({}, {}))
        self.mock('assert_no_writers')
        self.mock('database_checks', return_value={'passed': True})
        self.mock('http_check')
        self.mock('websocket_check')
        self.verify = self.mock('verify', return_value={'passed': True})

    def test_partial_previous_stop_attempts_restore(self):
        self.prepare(self.previous)
        self.compose.side_effect = lambda directory, *args, **kwargs: (_ for _ in ()).throw(remote.Failure('partial_stop')) if args[0] == 'stop' else None
        restore = self.mock('restore', return_value=True)
        result = remote.apply(self.manifest, {})
        self.assertFalse(result['ok'])
        self.assertTrue(result['rollback_completed'])
        restore.assert_called_once_with(self.previous, self.release)
        self.assertFalse((self.root / 'current.json').exists())

    def test_failed_restore_does_not_claim_rollback(self):
        self.prepare(self.previous)
        self.verify.side_effect = remote.Failure('health_failed')
        self.mock('restore', side_effect=remote.Failure('restore_failed'))
        result = remote.apply(self.manifest, {})
        self.assertFalse(result['ok'])
        self.assertFalse(result['rollback_completed'])
        self.assertFalse((self.root / 'current.json').exists())

    def test_first_start_failure_stops_owned_containers_without_removing_data(self):
        self.prepare()
        def command(directory, *args, **kwargs):
            if args[0] == 'up':
                raise remote.Failure('start_failed')
        self.compose.side_effect = command
        owned = {'project': remote.PROJECT, 'service': 'postgres', 'release': self.release, 'running': True}
        self.mock('containers', side_effect=[[owned], []])
        preserved = self.root / 'original-volume-marker'
        preserved.write_text('existing-data')
        result = remote.apply(self.manifest, {})
        self.assertFalse(result['ok'])
        self.assertTrue(result['rollback_completed'])
        self.assertTrue(any(call.args[1] == 'stop' for call in self.compose.call_args_list))
        self.assertFalse(any(call.args[1] in {'down', 'rm'} for call in self.compose.call_args_list))
        self.assertEqual(preserved.read_text(), 'existing-data')

    def test_previous_release_health_failure_attempts_restore(self):
        self.prepare(self.previous)
        self.verify.side_effect = remote.Failure('health_failed')
        restore = self.mock('restore', return_value=True)
        result = remote.apply(self.manifest, {})
        restore.assert_called_once_with(self.previous, self.release)
        self.assertTrue(result['rollback_completed'])
        self.assertFalse((self.root / 'current.json').exists())

    def test_current_pointer_published_only_after_validation(self):
        self.prepare()
        def verify(release):
            self.assertFalse((self.root / 'current.json').exists())
            return {'passed': True}
        self.verify.side_effect = verify
        result = remote.apply(self.manifest, {})
        self.assertTrue(result['ok'])
        self.assertEqual(json.loads((self.root / 'current.json').read_text())['release'], self.release)

    def test_restore_reloads_then_verifies_previous_images(self):
        previous = self.root / 'releases' / self.previous
        previous.mkdir()
        (previous / 'runtime.compose.json').write_text('{}')
        (previous / 'state.json').write_text(json.dumps({'runtime_config_sha256': remote.digest(previous / 'runtime.compose.json')}))
        (self.here / 'runtime.compose.json').write_text('{}')
        self.mock('containers', return_value=[])
        self.mock('validate_release', return_value=({'release': self.previous}, {}))
        events = []
        self.mock('load_images', side_effect=lambda *a: events.append('load'))
        self.mock('compose', side_effect=lambda directory, *args, **kwargs: events.append(args[0]))
        self.mock('verify', side_effect=lambda *a: events.append('verify'))
        self.assertTrue(remote.restore(self.previous, self.release))
        self.assertEqual(events, ['stop', 'load', 'up', 'verify'])
        self.assertEqual(json.loads((self.root / 'current.json').read_text())['release'], self.previous)

    def test_stop_guard_holds_deploy_lock_until_client_releases(self):
        self.mock('current', return_value=None)
        self.mock('containers', return_value=[])
        self.mock('emit')
        def while_held(*args):
            with self.assertRaisesRegex(remote.Failure, 'another_deployment_active'):
                remote.lock()
        self.stack.enter_context(patch.object(remote.select, 'select', side_effect=while_held))
        remote.hold_stop_guard()
        remote.os.close(remote.lock())


if __name__ == '__main__':
    unittest.main()
