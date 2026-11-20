"""Reject accidental cloud configuration before local service startup."""
import json
import sys
from pathlib import Path

if not __debug__:
    raise SystemExit('拒絕 Python optimized mode：隔離檢查不可停用。')

c = json.load(sys.stdin)
root = Path(__file__).resolve().parent.parent
assert c['name'] == 'parkingfinder-local'
assert set(c['services']) == {'postgres', 'redis', 'mqtt', 'worker', 'gateway', 'webhook', 'api', 'ingress'}
assert set(c['networks']) == {'default','edge'} and c['networks']['default']['internal'] is True
assert c['networks']['edge']['driver']=='bridge'
assert set(c['volumes']) == {'pgdata', 'redisdata'}
allowed_mounts = {str(root/'sql/init'), str(root/'dev/mosquitto.conf'), str(root/'dev/nginx.conf'),
                  str(root/'dev/.runtime/client'), str(root/'dev/.runtime/broker')}
for name, service in c['services'].items():
    assert not service.get('env_file'), name
    assert not service.get('network_mode') and not service.get('privileged'), name
    assert not service.get('container_name'), name
    assert set(service['networks']) == ({'default','edge'} if name=='ingress' else {'default'}), name
    for port in service.get('ports', []):
        assert port['host_ip'] == '127.0.0.1', name
    if name!='ingress':
        assert not service.get('ports'), name
    else:
        assert {(str(p['published']),p['target'],p['protocol']) for p in service['ports']}=={
            ('18080',8080,'tcp'),('19090',9090,'tcp'),('15683',5683,'udp'),('15684',5684,'udp')}
        assert len(service.get('volumes',[]))==1 and service['volumes'][0]['source']==str(root/'dev/nginx.conf')
    for volume in service.get('volumes', []):
        if volume['type'] == 'bind':
            assert volume['source'] in allowed_mounts and volume.get('read_only'), name
        else:
            assert volume['source'] in {'pgdata','redisdata'}, name
    if name in {'worker','gateway','webhook','api'}:
        env=service['environment']
        assert env['IOT_ENDPOINT'] == 'mqtt' and env['REDIS_ADDR'] == 'redis:6379', name
        assert env['PG_URL'] == 'postgres://parking_local:local-development-only@postgres:5432/parking_local?sslmode=disable', name
        assert env['IOT_KEY_PATH'] == '/test-certs/client.key', name
        assert not any(k.startswith(('AWS_','GOOGLE_','FIREBASE_')) for k in env), name
print('PASS: seven isolated backends plus fixed loopback ingress; test-only mounts.')
