# 正式 IP 的 HTTPS 與 WebSocket

目標是東京 EC2 的 EIP `35.74.49.237`。宿主機 Nginx 在 TCP 443 終結 TLS，把 `/api/spots` 和 `/ws/spots` 交給 `127.0.0.1:8080`。TCP 80 僅提供 Let's Encrypt HTTP-01 驗證檔。以下命令留給日後開機測試，從主機上含本目錄檔案的位置執行。

## 開機前置

1. 核對 EIP 仍綁在預定主網卡。對外開放 TCP 80、443，主機能以 HTTPS 連到 ACME 服務。公網入站應封閉 8080，包括較舊 release 仍將 Docker 8080 發布至所有介面的情況。檢查 security group、Docker 的實際 port binding，以及從外網連線的結果。
2. 確認 `curl --fail http://127.0.0.1:8080/api/spots` 成功。若主機尚未安裝工具，Ubuntu 可用 `sudo apt-get install nginx`、`sudo snap install --classic certbot`。以 `/snap/bin/certbot --version` 確認為 5.4 以上。確認 `sudo nginx -T` 沒有另一個服務佔用此 IP 的 443 預設憑證，及 80 上重複的 `server_name`。
3. 保留現有 Nginx 設定備份。安裝 HTTP challenge 站台與成功續期後的 reload hook。下列步驟使用 Ubuntu 的 `/etc/nginx/conf.d/*.conf` include。

```bash
sudo install -d -m 0755 /var/lib/parkingfinder-acme/.well-known/acme-challenge
sudo install -m 0644 parkingfinder-acme.conf /etc/nginx/conf.d/parkingfinder-acme.conf
sudo install -D -m 0755 reload-parkingfinder-nginx \
  /etc/letsencrypt/renewal-hooks/deploy/reload-parkingfinder-nginx
sudo nginx -t && sudo systemctl enable --now nginx && sudo systemctl reload nginx
```

## 首次簽發與啟用

在 Bash 輸入維運信箱，先以測試 CA 驗證 HTTP-01。第二次指令才會取得手機系統信任的憑證。固定的 cert name 對應 Nginx 與 hook 中的路徑。私鑰留在主機的 `/etc/letsencrypt`。

```bash
read -rp 'ACME 聯絡信箱：' acme_email
args=(certonly --webroot -w /var/lib/parkingfinder-acme
      --preferred-profile shortlived --ip-address 35.74.49.237
      --cert-name parkingfinder-ip --email "$acme_email" --agree-tos --non-interactive)
sudo /snap/bin/certbot "${args[@]}" --dry-run
# 上一步成功後執行
sudo /snap/bin/certbot "${args[@]}"
sudo install -m 0644 parkingfinder-api.conf /etc/nginx/conf.d/parkingfinder-api.conf
sudo nginx -t && sudo systemctl reload nginx
```

## 自動續期與停機恢復

Let's Encrypt 的 IP 憑證效期為 **160 小時**。讓官方 snap 的排程定期執行 renew，Certbot 會沿用此 lineage 的 webroot 與 IP。成功更新後 hook 檢查 Nginx 語法並平滑 reload。保留 HTTP challenge 入口，確認 timer 已啟用、有下次執行時間，並測一次含 hook 的續期流程。[Let's Encrypt 短效憑證](https://letsencrypt.org/2026/01/15/6day-and-ip-general-availability/) · [Certbot 的 IP 憑證與安裝說明](https://letsencrypt.org/2026/03/11/shorter-certs-certbot/)

```bash
sudo systemctl enable --now snap.certbot.renew.timer
systemctl list-timers --all snap.certbot.renew.timer
sudo /snap/bin/certbot renew --cert-name parkingfinder-ip --dry-run --run-deploy-hooks
```

EC2 停止期間無法續期。再次開機後先檢查時間、80 的可達性與 timer，再執行 `sudo /snap/bin/certbot renew --cert-name parkingfinder-ip`。憑證已到期時，獨立的 HTTP 站台仍可完成驗證。若 TLS 檔案遺失導致 Nginx 無法啟動，先停用 `parkingfinder-api.conf`，只載入 HTTP 站台，重新簽發後再啟用 443。可用 `sudo journalctl -u snap.certbot.renew.service` 診斷失敗。

## 對外驗收與回復

從另一個網路驗證客戶端未提供 SNI 時送出的憑證、IP SAN 與公開信任鏈，並檢查 REST 200、WS 101。WebSocket 連線會保持開啟，以下 curl 在印出握手後於五秒結束。手機驗收另確認停車位資料能解析、收到實際更新，並在斷網恢復後重新連線。

```bash
openssl s_client -connect 35.74.49.237:443 -noservername \
  -verify_ip 35.74.49.237 -verify_return_error </dev/null
curl --fail --show-error https://35.74.49.237/api/spots
curl --http1.1 -i --max-time 5 https://35.74.49.237/ws/spots \
  -H 'Connection: Upgrade' -H 'Upgrade: websocket' \
  -H 'Sec-WebSocket-Version: 13' -H "Sec-WebSocket-Key: $(openssl rand -base64 16)"
```

驗收失敗時暫緩正式 App 分發。需要回復代理時先還原已驗證的 Nginx 設定，再執行 `nginx -t` 和 reload。保留 challenge、憑證與帳戶資料。如果回復較舊的後端 release，重新從外網確認 TCP 8080 無法連入，再驗 443 的憑證與兩條路由。
