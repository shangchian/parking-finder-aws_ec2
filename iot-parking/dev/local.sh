#!/usr/bin/env bash
set -euo pipefail
root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"
for name in $(env | cut -d= -f1); do
  case "$name" in COMPOSE_*|DOCKER_HOST|DOCKER_CONTEXT|DOCKER_TLS*|DOCKER_CERT_PATH)
    echo "拒絕 Docker/Compose 環境覆寫：$name" >&2; exit 1;; esac
done
endpoint="$(docker context inspect desktop-linux --format '{{.Endpoints.docker.Host}}')"
[[ "$endpoint" == "unix:///Users/liushangchian/.docker/run/docker.sock" ]] || {
  echo '僅允許已驗證的本機 Docker Desktop socket；換電腦時先審查此入口。' >&2; exit 1;
}
dc() { docker --context desktop-linux compose --env-file /dev/null --project-directory "$root" -p parkingfinder-local -f "$root/compose.local.yaml" "$@"; }
case "${1:-status}" in
  setup)
    if [[ -f dev/.runtime/owner ]]; then
      [[ "$(cat dev/.runtime/owner)" == "$root" ]] || exit 1
      echo '本機測試設定已存在。'; exit 0
    fi
    [[ ! -e dev/.runtime ]] || { echo '未知 runtime 目錄，保留並停止。' >&2; exit 1; }
    for kind in container volume network; do
      case "$kind" in
        container) ids="$(docker --context desktop-linux ps -aq --filter label=com.docker.compose.project=parkingfinder-local)";;
        *) ids="$(docker --context desktop-linux "$kind" ls -q --filter label=com.docker.compose.project=parkingfinder-local)";;
      esac
      [[ -z "$ids" ]] || { echo "發現既有本機 $kind；先確認歸屬。" >&2; exit 1; }
    done
    # The CA private key stays outside every mounted directory. Only test keys.
    python3 - <<'PY'
from pathlib import Path
import subprocess, os, shutil
p = Path('dev/.runtime')
p.mkdir(mode=0o700)
for name in ['ca', 'broker', 'client']:
    (p/name).mkdir(mode=0o755)
def openssl(*args):
    r = subprocess.run(['openssl', *map(str,args)], stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
    if r.returncode: raise SystemExit('test TLS generation failed; partial runtime preserved')
openssl('req','-x509','-newkey','rsa:2048','-nodes','-days','30','-subj','/CN=ParkingFinder local test CA',
        '-keyout',p/'ca/ca.key','-out',p/'ca/ca.crt')
os.chmod(p/'ca/ca.key',0o600)
for name, target, cn, usage in [('server','broker','mqtt','serverAuth'),('client','client','parkingfinder-local','clientAuth')]:
    folder=p/target
    openssl('req','-newkey','rsa:2048','-nodes','-subj',f'/CN={cn}',
            '-keyout',folder/f'{name}.key','-out',p/f'{name}.csr')
    ext=p/f'{name}.ext'
    ext.write_text(f'extendedKeyUsage={usage}\nsubjectAltName=DNS:{cn}\n')
    openssl('x509','-req','-days','30','-in',p/f'{name}.csr','-CA',p/'ca/ca.crt',
            '-CAkey',p/'ca/ca.key','-CAcreateserial','-extfile',ext,'-out',folder/f'{name}.crt')
    shutil.copyfile(p/'ca/ca.crt',folder/'ca.crt')
    # Parent .runtime is owner-only on host; broker must read its mounted files.
    os.chmod(folder/f'{name}.key',0o644)
for name in ['client.crt','client.key']:
    shutil.copyfile(p/'client'/name,p/'broker'/name)
(p/'owner').write_text(str(Path.cwd())+'\n')
print('Created local-only test certificates (30 days); no cloud credentials read.')
PY
    ;;
  check) dc config --format json | python3 dev/check-isolation.py;;
  build) "$0" check; dc build;;
  up)
    [[ -f dev/.runtime/owner && "$(cat dev/.runtime/owner)" == "$root" ]] || { echo '先執行 setup。' >&2; exit 1; }
    "$0" check
    dc up -d --wait --wait-timeout 120
    ;;
  push-pair)
    [[ "$#" == 3 ]] || { echo 'push-pair android|ios|revoke <安裝指紋>' >&2; exit 2; }
    dc exec -T api /app/api push-pair "$2" "$3"
    ;;
  push-send)
    "$0" check
    python3 dev/push-sender.py
    ;;
  push-channel)
    [[ ! -t 1 ]] || { echo '派送管線需要主機 sender' >&2; exit 2; }
    dc exec -T api /app/api push-channel
    ;;
  tdx-sync|tdx-watch)
    "$0" check
    [[ -f dev/.runtime/owner && "$(cat dev/.runtime/owner)" == "$root" ]] || { echo '請先執行 setup。' >&2; exit 1; }
    if [[ -f dev/.runtime/shared-active ]]; then
      if [[ "$1" == tdx-watch ]]; then
        exec python3 dev/tdx-mirror.py watch
      fi
      exec python3 dev/tdx-mirror.py once
    fi
    mode=-snapshot
    importer=import-tdx
    if [[ "$1" == tdx-watch ]]; then mode=-watch; importer=watch-tdx; fi
    go run ./cmd/tools/tdx-tainan "$mode" -static-cache dev/.runtime/tdx-tainan-static.json |
      dc exec -T -e "TDX_FRESHNESS=${TDX_FRESHNESS:-3m}" api /app/api "$importer"
    ;;
  iphone-wifi)
    "$0" check
    [[ -f dev/.runtime/owner && "$(cat dev/.runtime/owner)" == "$root" ]] || { echo '請先執行 setup 和 up。' >&2; exit 1; }
    curl --noproxy '*' --fail --silent --show-error --max-time 5 -o /dev/null http://127.0.0.1:18080/api/spots || {
      echo '本機 API 未就緒，請先執行 bash dev/local.sh up。' >&2; exit 1;
    }
    wifi_device=$(networksetup -listallhardwareports | awk '/^Hardware Port: (Wi-Fi|AirPort)$/ {wifi=1; next} wifi && /^Device:/ {print $2; wifi=0}')
    wifi_ip=$(ipconfig getifaddr "$wifi_device") || { echo '請確認 Mac 已連上 Wi-Fi 且有 IPv4 位址。' >&2; exit 1; }
    python3 - "$wifi_ip" <<'PY'
import ipaddress
import json
import os
import sys
import tempfile

ip = ipaddress.IPv4Address(sys.argv[1])
if not any(ip in ipaddress.IPv4Network(net) for net in ('10.0.0.0/8', '172.16.0.0/12', '192.168.0.0/16')):
    sys.exit('Wi-Fi 必須使用 RFC1918 私有 IPv4。')
config = {'APP_ENV': 'internal', 'API_BASE_URL': f'http://{ip}:18080', 'WS_URL': f'ws://{ip}:18080/ws/spots'}
with tempfile.NamedTemporaryFile(mode='w', dir='dev/.runtime', delete=False) as f:
    json.dump(config, f, indent=2)
    f.write('\n')
os.replace(f.name, 'dev/.runtime/iphone-wifi.json')
PY
    echo "iPhone API $wifi_ip:18080；Flutter 設定 dev/.runtime/iphone-wifi.json。按 Ctrl-C 結束 Wi-Fi 測試。"
    dc run --rm --no-deps --pull never -T --interactive=false --name parkingfinder-local-iphone-wifi \
      --publish "$wifi_ip:18080:8080/tcp" ingress
    ;;
  test) docker --context desktop-linux build --target verify -f build/Dockerfile -t parkingfinder-local-verify:dev .;;
  smoke) "$0" check; python3 dev/smoke.py;;
  status) dc ps -a;;
  stop) dc stop;;
  *) echo '用法：bash dev/local.sh setup|check|build|up|tdx-sync|tdx-watch|push-pair|push-send|iphone-wifi|test|smoke|status|stop' >&2; exit 2;;
esac
