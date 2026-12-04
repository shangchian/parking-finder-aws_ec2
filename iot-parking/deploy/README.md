# ParkingFinder EC2 部署

以下命令在 Mac 的 `AWS-EC2/iot-parking/` 執行。需要 Python 3；雲端命令需要已登入的 AWS CLI `parkingfinder` profile 與既有 SSH 金鑰；本機 `build` 需要 Docker Desktop。

`build` 是在 Mac 檢查並打包程式；`deploy` 是把已打包版本上傳至 EC2，備份資料、更新容器及驗證服務。修改本機程式後，要重新 build 再 deploy 才會更新雲端版本。

這兩個發版入口會先在完整 ParkingFinder 工作區執行本機 [`budget.py release-check`](../../docs/operating-cost/README.md)。若成本參數、PDF 或情境差額需要更新，請依提示完成核對再重試。部署固定 release 時，部署器會將 manifest 內納入成本監測的映像來源檔與目前已複核的來源逐檔比對。若出現 `release_cost_source_mismatch`，請在符合該固定版的工作區完成成本核對再部署。日常隔離開發使用 `dev/local.sh`，查詢、預覽及回滾走原指令。

在 Agent 對話中輸入 [`/deploy`](../../../docs/ai/commands/deploy.md)，即可依專案流程檢查、建置、部署目前後端修改並驗收。也可以輸入 `/deploy 只建置，不部署` 或 `/deploy 只預覽部署目標`。這是與 `/sop-dev` 相同的 Markdown 指令入口，不是在終端機執行；完整操作流程沿用 [parkingfinder-deploy skill](../../../docs/ai/skills/parkingfinder-deploy/SKILL.md)，實際操作範圍依當次指示與專案規範。

正式臺南地圖同步使用同一個固定 release 的獨立 systemd 附件。帳號、憑證、啟用及停止步驟見[臺南同步服務](tdx-tainan/README.md)。

## Docker 啟停備忘

Docker Desktop 是 Mac 上的 Docker 引擎；畫面中的 `parkingfinder-local` 是本機測試容器群組。EC2 上的 `parkingfinder-prod` 是另一套容器，由 EC2 的 Docker 執行。

| 你正在做什麼 | Docker Desktop | 畫面中的本機容器 |
|---|---|---|
| 在 Mac 執行後端整合測試 | 要開啟 | 要啟動 |
| 執行 `build`，打包部署版本 | 要開啟 | 可以停止 |
| 執行 `deploy`，上傳已打包版本 | 可以關閉 | 可以停止 |
| 讓 EC2 上的後端持續提供服務 | 可以關閉 | 可以停止 |

`plan`／`status`／`rollback` 也不需要本機 Docker 引擎運行；CLI／SSH 與目標狀態仍須符合各命令前置條件。此分工依目前 `deploy.py` 與 `dev/local.sh`，若日後部署腳本改為當場 build，須同步更新本表。

- 開始本機測試：先開 Docker Desktop，等待引擎就緒，再使用 [本機開發流程](../dev/README.md)。既有環境可在 `AWS-EC2/iot-parking/` 執行 `bash dev/local.sh up`。
- 暫停本機測試：執行 `bash dev/local.sh stop`，或在 Docker Desktop 對 `parkingfinder-local` 按 Stop（■）；保留容器與測試資料。下次用 `up` 或 Start（▶）啟動。
- 不再進行本機測試或 build 時，可結束 Docker Desktop。只有要 build 時，不必先啟動整組本機測試容器。
- 關閉 Mac 的 Docker 不會停止 EC2 或 AWS 計費。部署成功後 EC2 維持 running；若另外停止 EC2，該主機上的服務會暫停，保留的 EBS 等資源仍可能有費用。

## 指令與版本

先進入工作目錄：

```bash
cd /Users/liushangchian/Documents/FullStack/parking-finder/AWS-EC2/iot-parking
```

以下是命令清單，依需求逐步執行；`rollback` 是回復用途，不是每次部署的固定最後一步。

```bash
python3 deploy/deploy.py plan
python3 -m unittest discover -s deploy -p 'test_*.py' -v
python3 deploy/deploy.py build
# 將 RELEASE_ID 換成這次 build 實際輸出的 release 值：
python3 deploy/deploy.py deploy --release RELEASE_ID
python3 deploy/deploy.py status --release RELEASE_ID
# 只有需要回復且已核對版本與授權時執行：
python3 deploy/deploy.py rollback --release RELEASE_ID
```

建置成功會輸出 `event: release_built` 及 `release`；複製該次完整版本值，不含引號，替換命令中的 `RELEASE_ID`。部署命令成功結束且輸出 `event: deployment_verified` 後，再用相同版本查 `status`；不能只憑上傳完成判定部署成功。登入過期時依後端 README 完成具名 AWS 登入後再重試。

`plan` 不啟動 EC2，也不部署。`build` 在這台 Mac 的固定 Docker Desktop context 執行 Go 驗證、建置 linux/arm64 映像，產生唯一版本與來源雜湊；工作樹可以有未提交修改，manifest 會記錄實際來源檔案雜湊，不把 Git SHA 當成全部內容。

`deploy` 是雲端寫入入口，依當次核准範圍使用。固定 AWS `427979937245`／東京／`i-0b211cf1be961f2dc`，每次重新核對登入、IP 與可信 ED25519 指紋。必要時啟動 EC2；成功後維持 running，持續產生運行費用。入口拒絕 AWS／Docker／Compose 環境覆寫，不自動登入或改安全群組。

## 保留與版本

- 原始遠端 `/opt/iot/iot-parking/`、其 env 檔和 `/opt/iot/secrets/` 保留。正式服務執行的是新 release 映像；原始目錄不自動同步成本機工作樹。
- 新版本在 `/opt/iot/parkingfinder-deploy/releases/<id>/`，包括來源封存檔、映像、manifest、遠端 runner；本機產物在被 Git 忽略的 `deploy/.runtime/`。
- 正式設定在 EC2 記憶體展開並驗證；有效 Compose 設定以 root-only `0600` 保存於 release 目錄，不下載、不輸出、不提交。字元跳脫測試保護既有密碼不被二次插值改變。
- PostgreSQL／Redis 固定沿用 `iot-parking_pgdata`、`iot-parking_redisdata`；缺少卷或 PG major 不是 16 就拒絕。資料庫映像固定為已盤點的 image ID，不自動升級。
- 每次寫入資料前，確認所有 Docker／主機原生寫入者已停止，再做冷備份及壓縮完整性、SHA256檢查。備份在同一 EC2 的 `backups/`；它保護本次部署操作，不能防整顆 EBS 遺失。

## 啟動與回復

先啟動資料庫，驗證 PostgreSQL 存取／必要 schema 與 Redis 認證；再啟動 API 並確認 HTTP、WebSocket，最後啟動 Worker／Gateway／Webhook。部署鎖涵蓋啟動、驗證及失敗回復；`current.json` 只在健康檢查通過後更新。

首次恢復沒有上一個健康部署，失敗會停止本次建立的服務，保留資料卷與備份。後續更新可切回本工具保存的前一版本；不自動還原資料，也不能撤銷啟動後已接收的真實事件。SSH 斷線或操作狀態不明時，先查 `status`，不可直接停止仍在部署的主機。

手動 `rollback` 只回復服務版本，不會自動停止 EC2；重複對同一版本執行仍可能重新啟動已回復的服務，應先查 `status`。部署失敗的自動停機則只適用於本次啟動的主機，且必須持續取得部署鎖、確認無運行服務與目前版本；無法證明時保留 running 並明確回報。

入口不執行 `down -v`、prune、SQL 初始化或遷移，並保留舊映像與資料卷。既有資料庫 host ports 不再發布。新 release 的 API 綁定 `127.0.0.1:8080`，供健康檢查與[正式 IP HTTPS／WSS 代理](ip-tls/README.md)使用。既有 release 的 port binding 會保留至容器重建。TCP 9090、UDP 5684、UDP 5683 與安全群組沿用原設定。

## 驗收邊界

30秒觀察服務狀態、重啟與 MQTT 連線；Worker 需要連線及訂閱成功，Gateway 需要連線成功。Webhook HTTP 可用不代表它的 MQTT 發布已驗收。正式環境不送合成感測器資料、不輸出資料表內容或完整日誌。

真實設備上報、公開 CoAP 5683、Flutter 秒／毫秒契約、App 舊 endpoint 與 BKV 格式問題另列；部署健康不代表這些項目通過。EC2 公開 IP 每次啟動重新查詢，不能把歷史 IP 寫死於腳本。
