# 正式版臺南地圖同步

單獨發行採集器或同步服務附件時，在 Mac 父工作區先執行 `python3 AWS-EC2/docs/operating-cost/budget.py release-check`，再比對本次附件與已核對的輪詢、分頁、退避及保存參數。通過後依本節上傳與安裝。相關[成本維護紀錄](../../../docs/operating-cost/README.md)隨此次發布結果交付。

API release 為 `pf-20261126t033701z-167120f8584d`，臺南採集器附件為 `supplements/tdx-collector-a8535fd63a2f/`。本服務以主機上的 Linux ARM64 採集器讀取臺南 TDX，在同版且健康的 API 容器執行 `TDX_INTERNAL_REROUTE=0 /app/tdx-tainan-<SHA256> import-map-layers`，各自提交車格與路段。每層都寫既有批次水位與該層地圖資料。採集器使用專用帳號，Docker 操作留在 root 擁有的同步腳本。現有部署器不會安裝此服務。

## 東京既有服務更新

在上述 release 的 `supplements/tdx-collector-a8535fd63a2f/` 核對 `manifest.json` 與 `SHA256SUMS`。Linux ARM64 `tdx-tainan` 與監督程式 `sync.py` 的 SHA-256 分別為 `a8535fd63a2f7023c183d193654036f81f0b6e3db2ce45d854a17f5c0bee9380`、`75d6b3873e877e2699a0806fc528d5192ea62fd1d47ecf9b19331206d3965e88`。已啟用分層快照的東京服務使用此附件的 `install.sh`，由 root 傳入 `stage` 指向已校驗、其他帳號不可寫且備有這兩個檔案的暫存目錄。腳本核對舊檔、API 健康、磁碟與兩層快照連續性，把舊配對備份至 `/usr/local/lib/parkingfinder-tdx/rollback-55b84e1c-f3e1e55e/`，只停止及啟動這個 systemd 單元。切換成功條件包括同一個新 invocation 觀察到兩層成功發布。[東京自適應配額驗收](../../../../docs/ai/tasks/tdx-tainan-map/walkthrough.md#adaptive-quota-tokyo)

**重啟時交接配額帳本。** 每分鐘請求數、低／高額度觀測及共享退避截止時間都保存在採集器程序記憶體。這次舊版轉新版時，安裝腳本先記下舊 invocation、停止舊採集器，從舊 journal 找出最後資料頁時間和最晚的 `Retry-After` 截止。腳本最早在舊請求分鐘的最後五秒啟動新程序，且會等到已知退避截止；新程序在之後的固定時槽發出第一個 GET。這樣兩個程序不會在同一分鐘各拿一份本地預算。日後有計畫的重啟或還原也要先以離任 invocation 的最後一次請求及最長退避安排交接。新版可讀 `tdx.quota_request.started / received / retry_not_before`、`tdx.quota_deferred` 及 `tdx.backoff`。systemd 意外自動重啟使用單元原有的 15 秒等待，無法從記憶體續接舊計數。

## 首次安裝及啟用

以下供取得部署授權後在目標 Linux 主機使用。需要 Python 3.9 以上、systemd、`/usr/bin/docker`、本機 Docker socket、PostGIS 及臺南 TDX 的有效憑證與輪詢額度。先部署並驗收固定 API release，在啟用前停妥舊的臺南同步來源。用 `current.json`、容器標籤、映像和健康檢查核對目標。

1. 首次安裝需要兩個已驗證附件。將同一 release 的 `tdx-collector-a8535fd63a2f/` 與 `shared-f3e1e55e6783-50356b8aaa8f/` 放至 root 擁有且其他帳號不可寫的暫存目錄。令 `collector_dir` 與 `shared_dir` 分別指向這兩個目錄；各自的校驗清單須先與可信封存比對。新版採集器及監督程式取自第一個附件；共用快照發布器、封存程式及 systemd 單元取自第二個附件。

   ```sh
   (cd "$collector_dir" && sha256sum -c SHA256SUMS)
   (cd "$shared_dir" && sha256sum -c sha256sums)
   target=/usr/local/lib/parkingfinder-tdx
   sudo install -d -o root -g root -m 0755 "$target"
   sudo install -o root -g root -m 0755 "$collector_dir/tdx-tainan" "$shared_dir/shared-publisher" "$target/"
   sudo install -o root -g root -m 0644 "$collector_dir/sync.py" "$shared_dir/shared_archive.py" "$target/"
   sudo install -o root -g root -m 0644 "$shared_dir/parkingfinder-tdx-tainan.service" /etc/systemd/system/
   ```

2. 首次建立系統帳號；若帳號已存在，核對其主目錄、群組與登入 shell。帳號只需要讀取自己的憑證和寫入靜態快取。`TDX_ENV_FILE` 指向維運已安全備妥、內含 `TDX_CLIENT_ID`、`TDX_CLIENT_SECRET` 的檔案。

   ```sh
   getent passwd parkingfinder-tdx || sudo useradd --system --user-group --no-create-home \
     --home-dir /var/lib/parkingfinder-tdx --shell /usr/sbin/nologin parkingfinder-tdx
   id parkingfinder-tdx
   sudo install -d -o root -g root -m 0755 /var/lib/parkingfinder-tdx
   sudo install -d -o root -g parkingfinder-tdx -m 0750 \
     /var/lib/parkingfinder-tdx/.config /var/lib/parkingfinder-tdx/.config/parking-finder
   sudo install -o parkingfinder-tdx -g parkingfinder-tdx -m 0600 "$TDX_ENV_FILE" \
     /var/lib/parkingfinder-tdx/.config/parking-finder/tdx.env
   sudo install -d -o parkingfinder-tdx -g parkingfinder-tdx -m 0700 /var/cache/parkingfinder-tdx
   ```

3. 啟用前核對沒有以 cron、timer 或其他服務重複採集。首次正式匯入及連續批次的 SQL、HTTP 核對方式見東京上線計畫。

   ```sh
   sudo systemd-analyze verify /etc/systemd/system/parkingfinder-tdx-tainan.service
   sudo systemctl daemon-reload
   sudo systemctl enable --now parkingfinder-tdx-tainan.service
   systemctl is-enabled parkingfinder-tdx-tainan.service
   systemctl is-active parkingfinder-tdx-tainan.service
   sudo journalctl -b -u parkingfinder-tdx-tainan.service -o short-iso
   ```

## 每分鐘配額與排程

- 正常模式在每分鐘 `:00` 啟動車格，在 `:30` 啟動路段。兩層各自循序採集，錯過的時槽直接略過。車格仍在執行時，該分鐘的路段讓出時槽。每個動態批次的首頁至少要有 2 次可用請求；只有完整讀到同版本空末頁，該層才會進入匯入。路段正在讀取時其截止時間為本分鐘結束，避免遲到的路段佔用下一分鐘車格的請求。
- 車格、路段、兩個靜態目錄的資料 GET 與每次重試共享每 UTC 分鐘最多 5 次的本機上限。可信回應標頭所報的剩餘額度與本分鐘本程序已成功的次數相加，受本機及有效上游上限約束；窗內採可信估計的最小值。例如本分鐘首次成功後剩 3 次，表示本程序至少觀測到可用 4 次。只有相鄰兩個已結算且都有可信觀測的分鐘，才能觸發模式切換。無有效觀測的分鐘中斷連續計數；跨窗回應另保守保留一次額度，該窗容量列未知。
- 連續兩分鐘估計可用額度各為 3 次以下，下一分鐘先補路段，之後每分鐘輪一層；獲選車格仍在 `:00`、路段在 `:30` 啟動。連續兩分鐘各至少有 4 次可用，下一分鐘起恢復雙層。只剩一次或來源多次換版時可能無法完成一批，空位標示仍依原觀測與來源的 180 秒期限撤下。
- 任一資料 GET 收到 429 後，兩層及靜態目錄共用最晚的 `Retry-After`。數字按秒計，HTTP 日期按截止時間；缺少或無法解析時採 1 分鐘。數字 0 允許立即重試，每次嘗試仍扣本地額度。動態批次若必須跨窗重試，放棄該輪部分頁，於下次獲選的時槽從首頁重新讀取。首次啟動或四小時靜態資料到期時只啟動一份共用更新，保留已讀進度跨窗取得兩份完整目錄，再寫回快取。

API 缺席、版本不符或尚未健康時，服務會記錄原因並在 15 秒後重試；通過檢查才啟動採集。服務選定唯一的 `parkingfinder-prod/api`，以完整容器 ID 安裝雜湊命名的匯入工具，透過 Docker 複製回讀核對 SHA-256 及可執行權限，再執行匯入。容器重建或串流中斷後會重新核對。驗收以 journal 的 `Tainan imported N map records`、資料庫中的來源時間與同 bbox 的 v2 回應為準。來源重送時，原有 `validUntil` 可能已到期。

## 比對採集與匯入耗時

正式服務傳入 `-watch -map-layers -timings`。採集事件寫入 stderr，stdout 按完成順序傳送完整的單層快照。車格及路段用自己的來源時間和版本檢查分頁，完成的圖層立即送入獨立交易。讀取同一次服務啟動的紀錄可用下列命令。

```sh
inv=$(systemctl show -p InvocationID --value parkingfinder-tdx-tainan.service)
sudo journalctl "_SYSTEMD_INVOCATION_ID=$inv" -o cat --no-pager
```

| 事件 | 判讀方式 |
|---|---|
| `tdx.quota_window` | 結算已結束的 `minute`、`attempts` 與 `successes`；`estimated_capacity=-1` 表示未知。`low_streak / high_streak`、`mode`、`next_minute / selected_layer` 表示下一窗決策；正常模式的選層為空字串。 |
| `tdx.quota_request` | 每次實際送出資料 GET 的 UTC `started`、取得回應標頭的 `received`，以及 `feed / skip / status`。`remaining` 是本機可用餘額，`gateway_remaining_known` 為真才採信 `gateway_remaining`。共享退避讀 `retry_not_before`。 |
| `tdx.quota_skip / tdx.quota_deferred` | 前者表示時槽未啟動，以 `reason` 判別輪替、額度不足、共享退避或車格尚在工作。後者表示這一頁未能在原輪次繼續，記 `feed / skip / reason`；有跨窗退避時併記 `retry_not_before`。 |
| `tdx.page` | `cycle` 是採集輪次。依 `feed / pass / page / attempt` 排列各來源、重讀輪次、頁碼及 HTTP 嘗試。`started / elapsed_ms` 涵蓋取得配額、請求及回應解析；成功時記 `SrcUpdateTime`、版本值與筆數。來源未提供 `VersionID` 時，既有解析值為 0，仍以來源時間判定是否換批。零筆頁是原有的完整性檢查。 |
| `tdx.backoff / tdx.backoff_end` | 區分 429 指定的 `retry_after` 秒數和預設等待。開始事件記預定毫秒，結束事件記實等毫秒與是否取消。已達重試上限或需跨窗放棄動態批次時記 `tdx.retry_deferred`。 |
| `tdx.source_changed / tdx.feed_retry` | 前者記換版的頁碼和前後來源時間／版本；後者才表示實際丟棄部分結果，從第一頁重讀。 |
| `tdx.snapshot_ready / tdx.snapshot_sent` | 各層快照備妥及寫入串流的兩個時間點。以 `layer` 讀取該層的來源時間，兩個事件都有 `stream_seq`。採集失敗記 `tdx.snapshot_failed`，不占已送出的序號。 |
| `tdx.import_result` | 同次服務內，以 `layer` 與 `stream_seq` 對應送出紀錄；`committed` 及筆數取自匯入器提交後的成功訊息，拒絕則為 `rejected`。`finished_unix_us` 是監督腳本讀到結果的 Unix 微秒時間。從 `snapshot_sent` 到結果包含解碼、資料庫作業與日誌傳遞。 |

採集器僅記錄來源名稱與診斷欄位，未輸出憑證、請求內容或整頁車格。服務重啟後序號會重新計算，跨啟動比對請一併保留 journal 的 invocation ID。

以同次 invocation 的 `layer + cycle` 對照 `tdx.snapshot_started.scheduled_at`、`tdx.page` 與 `tdx.quota_request` 的實際 GET 時間。`tdx.schedule_skipped` 記錄錯過的固定時槽。核對全層更新時，將有實際空末頁的來源、`snapshot_sent` 的 `stream_seq` 與成功的 `tdx.import_result` 串起來；只有來源時間推進才算新一批。

## 停用與回復

```sh
sudo systemctl disable --now parkingfinder-tdx-tainan.service
systemctl show parkingfinder-tdx-tainan.service -p UnitFileState -p ActiveState
sudo docker --host unix:///var/run/docker.sock ps --no-trunc \
  --filter label=com.docker.compose.project=parkingfinder-prod --filter label=com.docker.compose.service=api
```

確認為 `disabled`、`inactive`，再對上述完整容器 ID 執行 `sudo docker top <ID> -eo pid,args`，確認 `import-map-layers` 已退出。停用會先結束採集並關閉串流，讓匯入器收尾。保留資料表、既有觀測截止時間、憑證與快取。在後續部署、資料冷備份或回切舊版之前，先完成上述停用檢查。回到本服務固定版本且 API 健康後，可再次 `enable --now`，核對後續提交。

**本版回滾。** 東京的 `/usr/local/lib/parkingfinder-tdx/rollback-55b84e1c-f3e1e55e/` 保存上一組仍支援分層快照的 `tdx-tainan`（SHA-256 以 `55b84e1c` 開頭）和 `sync.py`（以 `f3e1e55e` 開頭）。核對 `manifest.json` 的 `previous_collector`、`previous_supervisor` 完整雜湊；記下現有 invocation 並停止單一同步服務，兩檔以 root 權限依序還原至 `/usr/local/lib/parkingfinder-tdx/`，模式分別為 0755、0644。完成前述配額交接後啟動原單元，核對兩層新來源成功匯入及發布、Mac 游標續號、正式 API 回應與原格有效期限。資料表、快照目錄及 systemd 單元可沿用。[東京自適應配額驗收](../../../../docs/ai/tasks/tdx-tainan-map/walkthrough.md#adaptive-quota-tokyo)

歷史版本若須回到整批匯入，停止單一同步服務，從 `/usr/local/lib/parkingfinder-tdx/rollback-67cf52c8-f66f9149/` 將配對的 `tdx-tainan` 與 `sync.py` 還原至原路徑，核對封存雜湊再啟動同一單元。舊匯入器可沿用既有兩張表及四欄水位，接續提交下一個完整批次。

從獨立排程回到上一版的分層採集時，使用東京主機上的 `/usr/local/lib/parkingfinder-tdx/rollback-bfee1cb6-9b8c5b73/` 還原成對的 `tdx-tainan` 與 `sync.py`。先停止單一同步服務，再校驗並安裝，啟動後核對車格與路段各自的提交紀錄。

測試路段避開整點的版本期間觸發保護回滾。東京的 `/usr/local/lib/parkingfinder-tdx/rollback-55b84e1c-36e637dd/` 保存當時恢復的獨立排程版本。

## 東京分層快照供 Mac internal 讀取

正式採集與地圖匯入使用上述 ARM64 附件 `a8535fd63a2f`。監督程式在 `/var/lib/parkingfinder-shared` 暫存該次原始單層資料，正式匯入成功後才以固定版 `shared-publisher publish-shared-object DIR SEQUENCE` 建立該層的下一個不可變物件。服務在僅本機可連的 `127.0.0.1:18769` 提供 `/spot/N.json` 與 `/segment/N.json`，使用 gzip 傳送完整的原始 JSON envelope。Mac 透過既有可信 SSH 通道讀取。安全群組與對外 HTTPS 路由沿用原設定。

每層的序號獨立。監督程序中斷時，`.pending` 透過原有地圖匯入器重查提交結果，`.ready` 可依原序號再次發布。保留近期完整的壓縮物件，車格與路段上限分別為 448 MiB 與 64 MiB，並保留每層最新的原始物件供發布器續號。磁碟保留至少 1.5 GiB 給主機；當其他工作消耗空間時，歷史保留時間隨之縮短。11 月 23 日封存輸入經實際發布程式壓縮後，單批車格約 262 KiB，單批路段約 16 KiB。以這份資料和每分鐘成功提交一次估算，車格約可保留 29 小時，實際時間依批次大小、提交次數及主機空間而異。

| 快照 HTTP | Mac 應採取的動作 |
|---|---|
| 200 | 驗證層別、序號、SHA-256 與來源時間，依順序提交 internal 資料庫。 |
| 404 | 下一個序號尚未發布，保留游標，等下次輪詢。 |
| 410 | 該序號已超出保留範圍，維持原期限並回報缺批，禁止跳號。 |
| 503 | 歷史出現無法證明完整的缺口，核對 `tdx.shared_unarchived_commit` 與主機空間；保留追蹤與原始到期判斷。 |

健康檢查可讀 `systemctl show parkingfinder-tdx-tainan.service -p ActiveState -p InvocationID`，並比較同一 invocation 的 `tdx.import_result`、`tdx.shared_published` 與 Mac 已提交序號。發布紀錄含層別、序號及壓縮後位元組數。原始暫存不成功時，服務先持久記下該層連續性異常，正式地圖仍可繼續提交；值班時應保留現有資料，從可信完整歷史復原後才可繼續該層。勿直接重設 Mac 收件表或東京的 `.continuous`。

前一版導入共用快照時所用的補充附件封存在對應 API release 的 `supplements/shared-f3e1e55e6783-50356b8aaa8f/`，包含安裝腳本、manifest 與四個檔案的 SHA-256。東京主機上 `/usr/local/lib/parkingfinder-tdx/rollback-pre-shared-36e637dd/` 保留原監督程式及原 systemd 單元。若須撤回整個共用快照功能，先使用本版回滾步驟回到相容的 `55b84e1c` 採集器，再停止 Mac 鏡像消費，再執行下列命令，確認原本正式採集恢復；需將 Mac 切回原先採集方式時，應先確定鏡像已停，避免雙寫。

```sh
unit=parkingfinder-tdx-tainan.service
backup=/usr/local/lib/parkingfinder-tdx/rollback-pre-shared-36e637dd
sudo systemctl stop "$unit"
sudo install -m 0644 "$backup/sync.py" /usr/local/lib/parkingfinder-tdx/sync.py
sudo install -m 0644 "$backup/$unit" "/etc/systemd/system/$unit"
sudo systemctl daemon-reload
sudo systemctl start "$unit"
systemctl is-active "$unit"
```

回復後以兩層 `tdx.import_result`、正式 API 與 `ss -ltn` 核對正常匯入及 18769 已關閉。保留既有資料卷、已發布快照與原期限。
