# 架設 myriagent hub（Linux／macOS）

`tools/hub/install.sh` 安裝、更新、回滾 Go 版的 hub（`myriagent hub`）。舊的 `*.ps1` 是 Windows 版（C#）用的。

## 準備

- 一台對外開 **443 埠**的主機與網域（DNS 指到它）。Let's Encrypt 以 TLS-ALPN-01 驗證：**443 要從網際網路連得到**，不需要 80 埠。
- 防火牆只開 443（要 http 轉 https 才另開 80，安裝時加 `--http-redirect :80`）。
- 建好的 `myriagent` 執行檔（`CGO_ENABLED=0 go build -o myriagent ./cmd/myriagent`，可以交叉編譯：`GOOS=linux GOARCH=amd64`）。

## 安裝

```sh
# Linux（systemd；服務帳號 myriagent-hub，資料在 /var/lib/myriagent-hub，程式在 /opt/myriagent-hub）
sudo tools/hub/install.sh install --binary ./myriagent --domain hub.example.com --email you@example.com

# macOS（LaunchDaemon；服務帳號 _myriagenthub，資料在 /Library/Application Support/MyriagentHub，程式在 /usr/local/myriagent-hub）
sudo tools/hub/install.sh install --binary ./myriagent --domain hub.example.com --email you@example.com
```

裝好後**馬上**到 `https://hub.example.com/` 以 `admin`／`changeme2026` 登入、改密碼。改之前不能使用網頁版、也不能核准電腦的配對。

Linux 的服務以 `AmbientCapabilities=CAP_NET_BIND_SERVICE` 綁 443，不用 root 執行；macOS 10.14 起一般帳號可以直接綁 443。

## 配對電腦

在電腦上跑 `myriagent agent`，設定頁「多電腦同步」填 `https://hub.example.com` → 畫面出現配對碼與指紋 →
在 hub 的網頁 `https://hub.example.com/#pair` 輸入配對碼、**對照指紋一致**才核准（要再輸入一次密碼）。
之後在那台電腦的設定頁把「其他電腦的遠端操作」改成「可以操作」，網頁版才能對它送訊息、核准、停止（預設不允許）。

## 更新與回滾

```sh
sudo tools/hub/install.sh update --binary ./myriagent    # preflight → 排空 → 停止 → 複製資料庫 → 換版 → 健康檢查（失敗自動回滾，exit 4）
sudo tools/hub/install.sh rollback                       # 換回上一版（資料庫不動）
sudo tools/hub/install.sh status
sudo tools/hub/install.sh uninstall [--purge]            # --purge 連資料一起刪
```

自動回滾只換回程式、不還原資料庫；換版前的資料庫在 `<資料夾>/predeploy/hub-<時間>.db`，要還原：停止服務後
`sudo myriagent-hub-admin restore <檔案>`。每個子指令都可以加 `--dry-run` 只印出要執行的指令。

## 主控台

```sh
sudo myriagent-hub-admin status               # 設定、伺服器身分指紋（電腦要本機確認新身分時與這裡比對）、密碼、裝置
sudo myriagent-hub-admin reset-owner          # 忘記密碼：改回預設、所有瀏覽器登出
sudo myriagent-hub-admin backup-now [--out 檔案]
sudo myriagent-hub-admin restore 檔案         # 服務要先停
sudo myriagent-hub-admin drain [--seconds 60] / undrain
sudo myriagent-hub-admin rotate-hub-identity  # 換伺服器身分金鑰（電腦重連時自動改釘）
sudo myriagent-hub-admin preflight | health | devices
```

## 本機測試（自簽憑證）

```sh
myriagent hub serve --data /tmp/hubdata --listen 127.0.0.1:8443 --tls self --public-origin https://localhost:8443
# 電腦配對時信任這張自簽憑證（或開發時 MYRIAGENT_HUB_INSECURE_TLS=1，配對那一刻不驗憑證）
MYRIAGENT_HUB_CA=/tmp/hubdata/tls/self.pem myriagent agent
```
