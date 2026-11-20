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

`test` 在固定 Go 1.26.9 的 Docker build stage 執行格式檢查、vet、單元測試；`build` 建立 ARM64 執行檔與 distroless runtime。
API 健康檢查改用隨映像附上的 Go probe，檢查 `/api/spots` 的 HTTP 狀態，三秒逾時。
`smoke` 使用不含真實裝置資訊的 fixture，驗證 Webhook／CoAP／Raw UDP → MQTT → Worker → DB／Redis → REST／WebSocket，及重複訊息的歷史唯一性；測試資料會保留。

限制：這不是 AWS IoT policy、真實感測器、正式資料、外網認證或 Flutter App 驗收。既有後端秒時間戳與 App 毫秒解析差異仍待獨立處理；本機驗證不改 App 設定。
內建 `cmd/tools/send-sd123` 仍硬編碼舊雲端 IP，本機測試使用 `dev/smoke.py`，不要拿該工具發包。
目前 BKV parser 的長度實作與註解／舊發包工具不一致；本機 fixture 只驗證現有 parser 能接受的格式。真實 SD123 封包須取得廠商規格及確認過的封包另外驗證，不把本機通過當作設備相容性證明。
筆記的 `systemctl` 適用 Linux／EC2；Mac 引擎由 Docker Desktop 管理。
