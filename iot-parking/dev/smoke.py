"""Synthetic local-only integration checks. Requires dev/local.sh up.

Uses only Python's standard library; preserves all prior test rows and volumes.
"""
import base64
import hashlib
import json
import os
import socket
import struct
import subprocess
import time
import urllib.error
import urllib.request
import uuid
from pathlib import Path

if not __debug__:
    raise SystemExit('拒絕 Python optimized mode：整合測試不可停用。')

ROOT = Path(__file__).resolve().parent.parent
HTTP = urllib.request.build_opener(urllib.request.ProxyHandler({}))
DC = ['docker', '--context', 'desktop-linux', 'compose', '--env-file', '/dev/null',
      '--project-directory', str(ROOT), '-p', 'parkingfinder-local', '-f', str(ROOT/'compose.local.yaml')]

def run(*args):
    return subprocess.check_output([*DC, *args], text=True, timeout=20).strip()

def sql(statement):
    return run('exec','-T','postgres','psql','-X','-v','ON_ERROR_STOP=1',
               '-U','parking_local','-d','parking_local','-Atc',statement)

def post(payload):
    request=urllib.request.Request('http://127.0.0.1:19090/iot/ctwing',
        data=json.dumps(payload).encode(),headers={'Content-Type':'application/json'})
    try:
        with HTTP.open(request,timeout=10) as response:
            return response.status,response.read().decode()
    except urllib.error.HTTPError as error:
        return error.code,error.read().decode()

def spot(sid):
    with HTTP.open('http://127.0.0.1:18080/api/spots',timeout=3) as response:
        return next((x for x in (json.load(response) or []) if x['sid']==sid), None)

def eventually(predicate, description):
    deadline=time.monotonic()+15
    while time.monotonic()<deadline:
        value=predicate()
        if value: return value
        time.sleep(.2)
    raise AssertionError(description)

def publish(message):
    run('exec','-T','mqtt','mosquitto_pub','-h','mqtt','-p','8883',
        '--cafile','/test-certs/ca.crt','--cert','/test-certs/client.crt','--key','/test-certs/client.key',
        '-q','1','-t',f"parking/local/spot/{message['sid']}/up",'-m',json.dumps(message))

def open_websocket():
    s=socket.create_connection(('127.0.0.1',18080),timeout=10)
    key=base64.b64encode(os.urandom(16)).decode()
    s.sendall((f'GET /ws/spots HTTP/1.1\r\nHost: 127.0.0.1:18080\r\n'
               f'Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: {key}\r\n'
               'Sec-WebSocket-Version: 13\r\n\r\n').encode())
    response=b''
    while not response.endswith(b'\r\n\r\n'):
        b=s.recv(1)
        if not b: raise AssertionError('websocket handshake closed')
        response+=b
    assert response.startswith(b'HTTP/1.1 101 '), 'websocket upgrade failed'
    accept=base64.b64encode(hashlib.sha1((key+'258EAFA5-E914-47DA-95CA-C5AB0DC85B11').encode()).digest())
    assert accept in response
    return s

def receive_json(s):
    def exact(n):
        data=b''
        while len(data)<n:
            chunk=s.recv(n-len(data))
            if not chunk: raise AssertionError('websocket closed')
            data+=chunk
        return data
    while True:
        first,second=exact(2)
        length=second & 127
        if length==126: length=struct.unpack('!H',exact(2))[0]
        elif length==127: length=struct.unpack('!Q',exact(8))[0]
        assert not second & 128 and length<65536
        payload=exact(length)
        if first & 15 == 1: return json.loads(payload)

def frame(imei, timestamp):
    # Exercise the current parser, not a vendor-certified sensor wire fixture.
    bkv=bytes([16,1,3])+imei.encode()+bytes([5,1,4])+struct.pack('!I',timestamp)
    bkv+=bytes([2,1,1,1,3,1,2,1,9,2,1,6,1,2,1,17,10])
    return b'\xfc\xfe'+struct.pack('!H',len(bkv)+1)+bkv+bytes([sum(bkv)%256])

def main():
    # Refuse direct invocation with ambient Docker/Compose overrides too.
    assert not any(k.startswith('COMPOSE_') or k in {'DOCKER_HOST','DOCKER_CONTEXT','DOCKER_CERT_PATH'} or k.startswith('DOCKER_TLS') for k in os.environ)
    cfg=subprocess.check_output([*DC,'config','--format','json'],text=True)
    subprocess.run(['python3',str(ROOT/'dev/check-isolation.py')],input=cfg,text=True,check=True)
    network=json.loads(subprocess.check_output(['docker','--context','desktop-linux','network','inspect','parkingfinder-local_default'],text=True))[0]
    assert network['Internal'] is True
    ids=run('ps','-q').splitlines()
    assert len(ids)==8, 'all seven backends plus ingress must be running'
    inspected=json.loads(subprocess.check_output(['docker','--context','desktop-linux','inspect',*ids],text=True))
    for x in inspected:
        ingress=x['Config']['Labels']['com.docker.compose.service']=='ingress'
        assert set(x['NetworkSettings']['Networks'])==({'parkingfinder-local_default','parkingfinder-local_edge'} if ingress else {'parkingfinder-local_default'})
        ports=x['NetworkSettings'].get('Ports') or {}
        if not ingress:
            assert not any(ports.values())
        else:
            assert {(k,v[0]['HostIp'],v[0]['HostPort']) for k,v in ports.items() if v}=={
                ('8080/tcp','127.0.0.1','18080'),('9090/tcp','127.0.0.1','19090'),
                ('5683/udp','127.0.0.1','15683'),('5684/udp','127.0.0.1','15684')}
    # Positive control proves that nc exists and these flags work.
    subprocess.run([*DC,'exec','-T','mqtt','sh','-c','nc -z -w 2 mqtt 8883'],check=True,timeout=5,capture_output=True)
    # Numeric address excludes DNS as a false explanation for failure.
    egress=subprocess.run([*DC,'exec','-T','mqtt','sh','-c','nc -z -w 2 1.1.1.1 443'],capture_output=True,timeout=5)
    assert egress.returncode != 0 and b'not found' not in egress.stderr, 'external network must be unreachable'
    print('PASS: runtime isolated network and external TCP egress blocked')

    tag=uuid.uuid4().hex[:10]
    sid='LOCAL-'+tag
    imei=str(900000000000000+int(tag,16))
    ts=int(time.time())-10
    # Synthetic mapping only, never deletes other fixtures.
    sql(f"INSERT INTO parking_spots(sid,imei,geom) VALUES ('{sid}','{imei}',ST_SetSRID(ST_MakePoint(120.2,23.0),4326))")
    message={'sid':sid,'status':'vacant','ts':ts,'lat':23.0,'lng':120.2,'battery':80}
    publish(message)
    eventually(lambda: spot(sid),'MQTT -> worker -> REST')
    with open_websocket() as ws:
        time.sleep(.3)
        publish(message)
        duplicate=receive_json(ws)
        assert duplicate['sid']==sid and duplicate['ts']==ts
    # WS delivery proves the worker processed the second publish before counting.
    assert sql(f"SELECT count(*) FROM spot_status_history WHERE sid='{sid}'")=='1'
    assert run('exec','-T','redis','redis-cli','HGET',f'spot:{sid}','ts')==str(ts)
    assert sql(f"SELECT EXTRACT(EPOCH FROM ts)::bigint FROM spot_status_history WHERE sid='{sid}'")==str(ts)
    print('PASS: MQTT -> worker -> PostgreSQL/Redis/REST; duplicate history and seconds preserved')

    assert post({'payload':{}})[0]==400
    assert post({'IMEI':imei,'payload':{'report_why':'heartbeat'}})==(200,'ignored')
    assert post({'IMEI':'LOCAL-UNKNOWN-'+tag,'payload':{'parkingspot_state':1}})[0]==404
    with open_websocket() as ws:
        time.sleep(.3) # allow Redis subscription to finish after HTTP upgrade
        assert post({'IMEI':imei,'payload':{'parkingspot_state':1,'battery_level':75}})==(200,'ok')
        event=receive_json(ws)
        assert event['sid']==sid and event['status']=='occupied'
    eventually(lambda: (spot(sid) or {}).get('status')=='occupied','webhook -> REST')
    assert event['ts']>ts and event['battery']==75
    assert sql(f"SELECT count(*) FROM spot_status_history WHERE sid='{sid}' AND status='occupied' AND battery=75 AND EXTRACT(EPOCH FROM ts)::bigint={event['ts']}")=='1'
    print('PASS: webhook missing/unknown/heartbeat cases; HTTP -> MQTT -> worker -> REST and WebSocket')

    for label,port,coap in [('Raw UDP',15684,False),('CoAP',15683,True)]:
        sid2='LOCAL-'+uuid.uuid4().hex[:10]
        imei2=str(900000000000000+int(uuid.uuid4().hex[:10],16))
        sql(f"INSERT INTO parking_spots(sid,imei,geom) VALUES ('{sid2}','{imei2}',ST_SetSRID(ST_MakePoint(120.2,23.0),4326))")
        payload=frame(imei2,int(time.time()))
        if coap:
            # Confirmable POST, one Uri-Path option sd123, binary payload.
            payload=b'\x40\x02\x12\x34\xb5sd123\xff'+payload
        with socket.socket(socket.AF_INET,socket.SOCK_DGRAM) as udp:
            udp.settimeout(5)
            udp.sendto(payload,('127.0.0.1',port))
            response=udp.recv(2048)
        assert response, label+' response missing'
        if coap: assert response[1]==68, 'expected CoAP 2.04 Changed'
        else: assert response.startswith(b'\xfc\xfe'), 'expected SD123 ACK'
        eventually(lambda: (spot(sid2) or {}).get('status')=='occupied',label+' -> MQTT -> REST')
        assert sql(f"SELECT count(*) FROM spot_status_history WHERE sid='{sid2}'")=='1'
        print('PASS: synthetic '+label+' -> gateway -> MQTT -> worker -> storage/API')
    print('PASS: local smoke complete; real sensor, AWS IoT policy and Flutter parity are not verified.')

if __name__=='__main__':
    main()
