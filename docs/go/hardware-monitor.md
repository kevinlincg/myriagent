# 電腦狀態：更多硬體資訊

右側每台電腦的卡片沿用原本的 CPU、記憶體、磁碟、網路、延遲與在線狀態，增加：

- 概要：各風扇 RPM、整機功耗、執行中的 Myriagent provider 工作數。
- 最近一分鐘：CPU、記憶體、第一張 GPU 使用率與 CPU 溫度小圖；缺資料時留空，不以 0 代替。
- 「更多電腦資訊」：CPU/GPU 溫度、GPU 使用率/記憶體、各風扇、系統記憶體壓力/Swap、電池/充電/AC、整機功耗、散熱狀態、磁碟讀寫速率、CPU 平均最高的五個程序。
- 狀態提示：OS 記憶體壓力、OS 散熱壓力，以及磁碟剩餘空間不到 10%。不以單一溫度斷言硬體已節流。

展開狀態在取樣更新期間保留。程序只發布執行檔名稱、CPU 平均與 RSS，不發布路徑、命令列、對話名稱或提示詞。`ps %cpu` 是系統提供的平均值，不是這個採樣區間的 CPU 使用率；多核心程序可能超過 100%。

## 採集來源與限制

| 項目 | macOS | Linux |
|---|---|---|
| CPU/GPU 溫度、風扇 | 打包的 `myriagent-sensors`，唯讀 AppleSMC；溫度為可辨識核心感測器最高值 | CPU hwmon/thermal；GPU DRM hwmon；風扇 hwmon |
| GPU 使用率/VRAM | IOAccelerator；macmon 可選補缺值；統一記憶體不冒充專用 VRAM | 驅動有提供 DRM `gpu_busy_percent` / `mem_info_vram_*` 才能讀 |
| 整機功耗 | AppleSMC PSTR；macmon 可選補缺值 | 暫無通用整機功耗來源，顯示未提供 |
| Swap/記憶體壓力 | `vm.swapusage`、`kern.memorystatus_vm_pressure_level` | `/proc/meminfo`、PSI 的近 10 秒等待比例（不假裝 OS 壓力分級） |
| 電源 | pmset | power_supply sysfs |
| 散熱狀態 | ProcessInfo.thermalState | 暫無等價的整機狀態，顯示未提供 |
| 磁碟速率 | IOBlockStorageDriver 累計位元組差 | `/sys/block/*/stat` 累計 sector 差（排除 loop/ram/dm；非每磁碟明細） |

感測器支援依機型、驅動與權限而異。沒有回報不代表 0；只有確認 FNum=0 才標無風扇。macOS 不安裝驅動、不要求 sudo、不寫 SMC。helper 隨 Universal app 打包；直接 `go run` 而且沒有 helper 時，只會使用已安裝的可選 macmon，並顯示感測器缺少的說明。

硬體採集在背景最多每五秒一次，全機共用快取，外部工具逐一最多 2.5 秒、輸出最多 512 KiB；不阻塞原本每秒的 CPU/網路取樣。硬體快取加上傳輸/伺服器留存時間超過 15 秒後顯示過時，保留獨立頂層舊協定的 GPU/溫度資料。

同步 `DeviceStats.hardware` 是可選欄位，Go hub 驗證範圍/清單長度後轉送；舊資料仍可顯示。要看到其他電腦的新值，需要該台 agent 與轉送的 hub 都更新。Windows C# 採集器與 C# hub 亦已擴充 hardware；原有 GPU/CPU 溫度來源繼續保留。Desktop/Hub 的嵌入網頁來源已對齊根目錄 web/，避免 Go fork 搬移網頁後 Windows 包缺介面。

## Windows

`HardwareReader` 在背景最多每五秒採集一次，不安裝 SDK／驅動／服務、不要求提權：

- 電源／電池：GetSystemPowerStatus；記憶體壓力：Windows 原生低／高記憶體通知（中間狀態不臆測分級）。
- 分頁檔用量：Win32_PageFileUsage；磁碟速率：PhysicalDisk(*) 的 PDH 計數器，只取 _Total，第一輪只收基準。
- 風扇／GPU 溫度／整機功耗：只讀現有 LibreHardwareMonitor／OpenHardwareMonitor 的 WMI。沒有來源時回 null，提示需要監控工具；不拿 CPU/GPU 封裝功耗冒充整機。
- 程序：平均 CPU 最高五名，排除 PID 0 的 Idle；工作摘要：UI 執行緒建立不可變 provider 計數快照。
- 查詢、程序、通知 handle 與 PDH 有釋放路徑；WMI 不在 UI 採集。原生散熱狀態沒有可靠整機 API 時仍回 null。

## 驗證

- `go test -race ./internal/sysstat ./internal/syncproto`：感測值界線、缺值/零、macmon 單位、程序名稱隱私、工具輸出/時間上限及 JSON→網頁傳送。
- `go test -race ./internal/agent -run '^(TestHardwareWork|TestStats)'`：工作數摘要/快取不可變，以及現有跨機狀態同步情境。
- `node --test tools/ui-probe/*.test.mjs`：855 個網頁純規則；包含 hardware 過時、傳輸 age、舊 GPU/溫度保留、原因提示與走勢缺值。
- 瀏覽器 monitor 探針包含展開詳細資訊、更新後保留展開、文字 XSS、窄版溢位與四張小圖。整體探針後續的 `devfilesFolderSelect` 在原始 c4ea4f1 也失敗（選擇按鈕未啟用），不是此改動造成。
- Apple M5 Max 原生 helper 實測能取得 CPU/GPU 溫度、GPU 使用率、兩個風扇、PSTR 整機功耗和磁碟累計值。
- macOS universal app 建置（含 helper、臨時簽章驗證）與 `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/myriagent`。

不自動停止其他程式，不自動安裝可選工具；新版 app 取代正在執行的版本前需安排重啟。

## 本次完整驗證結果

- `go vet ./...`、Linux amd64 無 cgo 建置、Mac universal 打包/簽章驗證通過。
- 完整 `go test -race -count=1 -timeout 15m -p 2 ./...` 完成；除 `TestSyncPolicyEndToEnd`（full 對話第一次開啟時尚未收到項目）外全部通過。該測試在本分支與 c4ea4f1 基準單獨重跑均通過；沒有把這次整批測試宣稱為全綠，也未修改該測試掩蓋問題。
- 相關 Go 採集／協定／跨機同步／工作摘要 race 測試通過；855 個網頁規則通過。
- 最後 monitor 瀏覽器探針的名稱完整、詳細資訊展開/保留、四張小圖、XSS 與溢位檢查均通過；原有 devfilesFolderSelect 在基準與本分支同樣失敗。
- Mac 隔離真實 agent→WebSocket 探針通過，不開正式帳戶/資料或安裝服務；M5 感測器數值在原生與臨時簽章版本一致。
- iMac 既有 .NET 10 SDK 編譯 Windows 完整主程式成功（四個原有未修改檔案的 nullable 警告，零錯誤），發佈為自含式 win-x64。PEReader 確認新版網頁已嵌入。
- 共用 C# 硬體協定與 Windows 採集器編譯探針通過（非法值、null/零、camelCase、資源釋放與 sampler 故障隔離）。Windows 真機的自含探針取得磁碟讀 524362 B/s／寫 4329179 B/s、分頁檔 232783872 B、記憶體正常、AC 電源與五個程序。該台無 LHM/OHM，風扇/GPU 溫度/功耗如實未提供。
- 最終唯讀獨立程式審查通過。尚未更新或重啟任何正式 app/hub。
