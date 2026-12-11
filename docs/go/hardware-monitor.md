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

同步 `DeviceStats.hardware` 是可選欄位，Go hub 驗證範圍/清單長度後轉送；舊資料仍可顯示。要看到其他電腦的新值，需要該台 agent 與轉送的 hub 都更新。Windows C# 採集器未在此次 Go 主線工作中擴充，原有 GPU/CPU 溫度仍顯示，新增感測值顯示未提供。

## 驗證

- `go test -race ./internal/sysstat ./internal/syncproto`：感測值界線、缺值/零、macmon 單位、程序名稱隱私、工具輸出/時間上限及 JSON→網頁傳送。
- `go test -race ./internal/agent -run '^(TestHardwareWork|TestStats)'`：工作數摘要/快取不可變，以及現有跨機狀態同步情境。
- `node --test tools/ui-probe/*.test.mjs`：855 個網頁純規則；包含 hardware 過時、傳輸 age、舊 GPU/溫度保留、原因提示與走勢缺值。
- 瀏覽器 monitor 探針包含展開詳細資訊、更新後保留展開、文字 XSS、窄版溢位與四張小圖。整體探針後續的 `devfilesFolderSelect` 在原始 c4ea4f1 也失敗（選擇按鈕未啟用），不是此改動造成。
- Apple M5 Max 原生 helper 實測能取得 CPU/GPU 溫度、GPU 使用率、兩個風扇、PSTR 整機功耗和磁碟累計值。
- macOS universal app 建置（含 helper、臨時簽章驗證）與 `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/myriagent`。

不自動停止其他程式，不自動安裝可選工具；新版 app 取代正在執行的版本前需安排重啟。
