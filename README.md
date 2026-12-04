# ParkingFinder AWS 後端

Go 後端在 `iot-parking/`；Flutter App 在父工作區的 `APP/`，兩者分屬不同 Git repository。

本機開發使用 [dev/README.md](iot-parking/dev/README.md) 的獨立 Docker 環境。
EC2 版本建置、部署預覽、執行、狀態與回復入口見 [部署說明](iot-parking/deploy/README.md)。
`docker-compose.yml` 是既有雲端設定；本機請用 `bash dev/local.sh ...`，不直接啟動它。

服務流程：CoAP／Raw UDP Gateway 或 HTTP Webhook → MQTT → Worker → PostgreSQL／Redis → REST／WebSocket。
本機 MQTT 使用測試 TLS 憑證，並非 AWS IoT Core。API 在本機 `http://127.0.0.1:18080/api/spots`。

[導航中目標車位被占用通知](iot-parking/docs/backend_design.md) 是待實作的功能規格，涵蓋導航狀態、定位判讀、改道建議與 FCM 推播。

AWS CLI 安裝在目前電腦的 `~/.local/aws-cli`，具名 profile 為 `parkingfinder`，區域 `ap-northeast-1`。
需由使用者完成登入：

```bash
aws login --profile parkingfinder --region ap-northeast-1
```

在父工作區執行 `bash tools/aws-readonly.sh identity` 或 `inventory`：每次先核對 AWS account `427979937245`，再查東京指定 EC2。
入口只支援這兩個唯讀動作，拒絕 AWS 環境覆寫。Chrome Console、AWS CLI、SSH／SSM 是不同連線；登入 CLI 不代表已登入 EC2。

EC2 的 Docker 版本、遠端程式、資料卷與備份須透過另行驗證的 SSH／SSM 盤點。正式啟動／部署前確認資源、版本、健康檢查及回復方式，不沿用筆記中的舊 public IP。

調整地圖刷新、TDX 採集、行程／推播、資料留存或主機規格時，依[營運成本估算維護說明](docs/operating-cost/README.md)核對月費、年費及管理者總表。
