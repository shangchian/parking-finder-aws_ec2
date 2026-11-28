# 本機隔離開發

前置：Apple Silicon Mac、已啟動的 Docker Desktop、Python 3、OpenSSL。沒有本機 Go 也能建置與測試。
入口固定目前電腦的 `desktop-linux` Unix socket；換電腦時先核對並更新 `local.sh`，不要指向遠端 Docker。

Docker Desktop、本機 `parkingfinder-local` 與 EC2 容器各自何時要啟停，統一見 [部署 README 的 Docker 啟停備忘](../deploy/README.md#docker-啟停備忘)。本機整合測試需要引擎與測試容器；工作結束可用下列 `stop` 保留測試資料，停止本機環境不會停止 EC2。

在 `AWS-EC2/iot-parking/` 執行：

```bash
bash dev/local.sh setup
bash dev/local.sh check
bash dev/local.sh test
bash dev/local.sh build
bash dev/local.sh up
bash dev/local.sh smoke
bash dev/local.sh status
# 工作結束後停止本機服務；保留測試資料
bash dev/local.sh stop
```

`setup` 只在 `dev/.runtime/` 建立 30 天有效的本機測試 CA／憑證，目錄不進 Git 或 build context。
重複執行保留既有狀態。憑證到期需在停止本機服務後明確重建，入口不自動刪除未知資料。
本機資料卷名稱為 `parkingfinder-local_pgdata`、`parkingfinder-local_redisdata`；stop/up 保留資料，不使用 `down -v` 或全域 prune。

| 入口 | 位址 |
|---|---|
| REST | `http://127.0.0.1:18080/api/spots` |
| WebSocket | `ws://127.0.0.1:18080/ws/spots` |
| CTWing Webhook | `http://127.0.0.1:19090/iot/ctwing` |
| CoAP | `127.0.0.1:15683/udp`，路徑 `/sd123` |
| SD123 Raw UDP | `127.0.0.1:15684/udp` |

七個後端服務只接單一 internal network，完全不發布 host port；`smoke` 會核對實際容器網路並測試後端對外 TCP 無法連線。
另有一個 nginx ingress 同時接 internal 與 edge bridge，只將上述四個 loopback 埠轉接到固定 api／webhook／gateway。這不是任意目的地代理。只有 ingress 可使用 edge 網路；後端不能藉此直接連到 AWS。Docker 在純 internal 網路不發布 host port，因此需要這個本機入口。
`compose.local.yaml` 是完整獨立設定，沒有合併既有 Compose，也不讀 `.env`／`*.env` 或 `/opt/iot/secrets`。
Docker build 只允許 Go／SQL 必要來源進入，環境檔、金鑰與 `.runtime/` 均排除。不要直接用裸 `docker compose up`。

### 實體 iPhone 的暫時 Wi-Fi 入口

本機 `up` 完成後，執行 `bash dev/local.sh iphone-wifi`。命令會偵測 Mac 的 Wi-Fi IPv4、建立 `dev/.runtime/iphone-wifi.json`，並以前景的臨時 ingress 只發布該位址的 TCP 18080 到本機 API。預設 Compose 與模擬器的 loopback 入口仍可使用。Wi-Fi 上可連到 Mac 的裝置均可讀取測試 API。

按 Ctrl-C 關閉 Wi-Fi 入口。若終端異常結束，可執行 `docker --context desktop-linux stop parkingfinder-local-iphone-wifi`。手機設定與 Flutter 命令請見 [App 的實體 iPhone 內測說明](../../../APP/README.md#實體-iphone-與-mac-在同一個-wi-fi)。

`test` 在固定 Go 1.26.9 的 Docker build stage 執行格式檢查、vet、單元測試；`build` 建立 ARM64 執行檔與 distroless runtime。
API 健康檢查改用隨映像附上的 Go probe，檢查 `/api/spots` 的 HTTP 狀態，三秒逾時。
`smoke` 使用不含真實裝置資訊的 fixture，驗證 Webhook／CoAP／Raw UDP → MQTT → Worker → DB／Redis → REST／WebSocket，及重複訊息的歷史唯一性；測試資料會保留。

限制：這不是 AWS IoT policy、真實感測器、正式資料、外網認證或 Flutter App 驗收。既有後端秒時間戳與 App 毫秒解析差異仍待獨立處理；本機驗證不改 App 設定。
內建 `cmd/tools/send-sd123` 仍硬編碼舊雲端 IP，本機測試使用 `dev/smoke.py`，不要拿該工具發包。
目前 BKV parser 的長度實作與註解／舊發包工具不一致；本機 fixture 只驗證現有 parser 能接受的格式。真實 SD123 封包須取得廠商規格及確認過的封包另外驗證，不把本機通過當作設備相容性證明。
筆記的 `systemctl` 適用 Linux／EC2；Mac 引擎由 Docker Desktop 管理。

## 臺南 TDX 地圖

本機先以既有的 `setup`、`build`、`up` 啟動開發環境。下列指令從 Go module 目錄執行。

```bash
bash dev/local.sh tdx-sync
curl --fail 'http://127.0.0.1:18080/api/v2/spots?bbox=120.198,22.988,120.207,22.998'
```

已啟用東京快照的 Mac 由登入服務持續接收資料。`tdx-sync` 可立即讀取兩層的下一批，`tdx-watch` 會辨識正在運行的鏡像。來源時間、三分鐘期限和追蹤狀態保存在原本的 internal 資料庫。發生斷線會重建 SSH 隧道，再從各層最後成功提交的序號補批。如果缺失批次已超過東京保留期限，服務記錄 HTTP 410，保留收據與來源期限。

安裝時先核對東京的帳戶、個體和 SSH 指紋，固定與發布端同一版的 macOS ARM64 採集器。將下方兩個變數設成該版本實際的本機檔案與 SHA-256。既有直連採集須在東京發布第一批前停止，並核對第一批能銜接 Mac 既有來源水位。

```bash
python3 dev/tdx-mirror.py prepare --binary "$MAC_ARTIFACT" --sha256 "$MAC_SHA256"
python3 dev/tdx-mirror.py probe
python3 dev/tdx-mirror.py enable
launchctl print "gui/$(id -u)/com.realtime.spot.finder.tdx-mirror"
```

快照由 SSH 轉送東京的 `127.0.0.1:18769`。Mac 鏡像使用空的家目錄；資料庫透過使用者私有 Unix socket 接既有本機 Docker 網路。登入服務以 `KeepAlive` 常駐，批次摘要寫入 `dev/.runtime/tdx-mirror.log`，SSH 診斷寫入同目錄的 `tdx-mirror.err`。如需回滾，執行 `python3 dev/tdx-mirror.py disable` 卸載服務，再執行 `bash dev/local.sh tdx-watch` 恢復原採集。此時本機才會讀取 `~/.config/parking-finder/tdx.env` 的 TDX 憑證並使用會員額度。

第一次匯入會在同一筆交易建立獨立的 PostGIS 表與空間索引，包括既有的本機資料卷。批次失敗會保留上一批及原期限。車格識別包含來源、路段與格位，靜態位置或車種衝突的識別會隱藏，保留觀測時間以防止舊資料重播。舊 IoT 繼續使用 `/api/spots` 與 `/ws/spots`。

`bbox` 順序為西、南、東、北。回應中的 `spots` 最多 500 格、`segments` 最多 100 個路段，超出時 `truncated=true`。僅營業中、設備正常、車格狀態為空位且類型為一般小客車、位置配對有效時，才會回傳 `eligible=true`。路段數量是該路段來源回報的總餘位。回應使用 RFC 3339 時間，`validUntil` 是來源更新與逐筆採集兩者各加有效窗口後的較早值。共用快照固定為三分鐘。使用舊直連採集時可用 `TDX_FRESHNESS=2m bash dev/local.sh tdx-sync` 縮短開發環境的窗口。重讀同一筆觀測沿用原期限。App 每分鐘刷新目前視窗，並獨立在期限到達時更新畫面。

### 臺南改道模擬通知

本機 Compose 的 API 開啟 `TDX_INTERNAL_REROUTE=1`。首次匯入完整臺南批次時會升級既有地圖資料庫。每個 internal 安裝最多追蹤一格。建立與換格會重新檢查原格資格。安裝憑證由 App 的 secure storage 保存，各路由需帶安裝的 Bearer 憑證。

| HTTP | 用途 |
|---|---|
| `POST /api/v2/watches` | 送出 `id`（可重試的 UUID）、`spotId`、`expiresAt`（UTC RFC 3339）。新建回 201，同一有效請求回 200。車格已不可停回 409。 |
| `POST /api/v2/external-watches` | 外部導航行程。送出新的 `id`、`spotId`、UTC `issuedAt`；接受改道時另帶仍有效的 `previousId`。後端在同一交易關閉原格並從建立新格當下核發 1 小時、`version=1`。重送同一筆沿用已核發的期限。 |
| `GET /api/v2/external-watches/{id}` | 讀取該安裝目前行程的版本及後端截止時間。已關閉或到期回 410，其他安裝回 404。 |
| `POST /api/v2/external-watches/{id}/extensions` | 送出卡片的 `version` 與唯一 `actionId`。成功後在原期限加 1 小時並遞增版本。重複動作只加一次；版本落後回 409，已到期回 410。 |
| `GET /api/v2/watches/{id}/notification` | 模擬收件，回傳 `eventId` 或 null。 |
| `GET /api/v2/reroute-events/{id}` | 依目前原格和候選回傳 `suggested`、`original_available`、`unconfirmed` 或 `no_candidate`。事件已過期或追蹤已取消回 410，其他安裝或未知事件回 404。 |
| `DELETE /api/v2/watches/{id}` | 停止追蹤。相同安裝重送取消回 204。 |

模擬收件使用一般匯入交易已產生的事件。要重現指定車格先占用、重新回空、替代格到期等情境，可執行[暫存資料庫的重播測試](../../../docs/ai/tasks/tdx-tainan-reroute/walkthrough.md#重播合成資料)。

### Internal 真機派送

先執行一次 `tdx-sync` 建立資料表，以 `bash dev/local.sh push-pair android <安裝指紋>` 配對測試機，iPhone 用 `ios`。手機在選單的「導航途中提醒」啟用後，才會向本機 API 登記 token。兩個終端分別執行 `bash dev/local.sh tdx-watch` 與 `bash dev/local.sh push-send`。前者匯入觀測並產生事件，後者使用主機既有的具名 Google Cloud 登入向 FCM HTTP v1 個別發送。測試後按 Ctrl-C 停止並以 `bash dev/local.sh push-pair revoke <安裝指紋>` 解除配對。真機重播可改用獨立暫存資料庫。[測試方法與結果](../../../docs/ai/tasks/tdx-internal-push/walkthrough.md)
