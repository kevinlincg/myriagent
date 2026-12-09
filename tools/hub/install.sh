#!/usr/bin/env bash
# myriagent hub 的安裝、更新、回滾（Linux：systemd；macOS：LaunchDaemon）。
# 對應 C# 版的 tools/hub/Setup-MyriagentHub.ps1 與 tools/deploy/Install-MyriagentHubRelease.ps1：
#   更新 = 新版 preflight → 排空 → 停止 → 停止狀態下複製資料庫 → 切換 current 連結 → 啟動 → 健康檢查 → 失敗自動回滾（只換回程式，不還原資料庫）。
# 用法見 tools/hub/README.md；--dry-run 只印出要執行的指令（不需要 root、不改任何東西）。
set -euo pipefail

DRY_RUN=0
OS="${MYRIAGENT_HUB_OS:-$(uname -s)}"  # 測試 --dry-run 用：可以指定 Linux／Darwin

if [[ "$OS" == "Darwin" ]]; then
  SVC_USER="_myriagenthub"
  INSTALL_ROOT="/usr/local/myriagent-hub"
  DATA_DIR="/Library/Application Support/MyriagentHub"
  PLIST="/Library/LaunchDaemons/tw.kevinlincg.myriagent-hub.plist"
  LABEL="tw.kevinlincg.myriagent-hub"
else
  SVC_USER="myriagent-hub"
  INSTALL_ROOT="/opt/myriagent-hub"
  DATA_DIR="/var/lib/myriagent-hub"
  UNIT="/etc/systemd/system/myriagent-hub.service"
fi
RELEASES="$INSTALL_ROOT/releases"
CURRENT="$INSTALL_ROOT/current"
PREVIOUS="$INSTALL_ROOT/previous"
WRAPPER="/usr/local/bin/myriagent-hub-admin"

log() { printf '[myriagent-hub] %s\n' "$*"; }
die() { printf '[myriagent-hub] 錯誤：%s\n' "$*" >&2; exit "${2:-1}"; }

# run：執行指令；--dry-run 時只印出來
run() {
  if (( DRY_RUN )); then
    printf '+'; printf ' %q' "$@"; printf '\n'
  else
    "$@"
  fi
}

# write_file 路徑 權限：從 stdin 寫檔（--dry-run 時印出內容）
write_file() {
  local path="$1" mode="$2"
  if (( DRY_RUN )); then
    printf '+ 寫入 %s（%s）：\n' "$path" "$mode"
    sed 's/^/    /'
  else
    local tmp
    tmp="$(mktemp "${path}.XXXXXX")"
    cat > "$tmp"
    chmod "$mode" "$tmp"
    mv -f "$tmp" "$path"
  fi
}

# as_svc：以服務帳號執行（主控台的收件匣檔案要是服務帳號的）
as_svc() { run sudo -u "$SVC_USER" "$@"; }

require_root() {
  (( DRY_RUN )) && return 0
  [[ "${EUID:-$(id -u)}" -eq 0 ]] || die "要用 root 執行（sudo $0 ...）"
}

# ---- 服務帳號 ----

ensure_user() {
  if id "$SVC_USER" >/dev/null 2>&1; then
    log "服務帳號 $SVC_USER 已經存在"
    return
  fi
  if [[ "$OS" == "Darwin" ]]; then
    local id=""
    for i in $(seq 200 499); do
      if ! dscl . -list /Users UniqueID 2>/dev/null | awk '{print $2}' | grep -qx "$i" &&
         ! dscl . -list /Groups PrimaryGroupID 2>/dev/null | awk '{print $2}' | grep -qx "$i"; then
        id="$i"; break
      fi
    done
    [[ -n "$id" ]] || die "找不到可用的 UniqueID（200～499）"
    run dscl . -create "/Groups/$SVC_USER"
    run dscl . -create "/Groups/$SVC_USER" PrimaryGroupID "$id"
    run dscl . -create "/Users/$SVC_USER"
    run dscl . -create "/Users/$SVC_USER" UniqueID "$id"
    run dscl . -create "/Users/$SVC_USER" PrimaryGroupID "$id"
    run dscl . -create "/Users/$SVC_USER" UserShell /usr/bin/false
    run dscl . -create "/Users/$SVC_USER" NFSHomeDirectory "$DATA_DIR"
    run dscl . -create "/Users/$SVC_USER" RealName "Myriagent Hub"
    run dscl . -create "/Users/$SVC_USER" IsHidden 1
  else
    run useradd --system --home-dir "$DATA_DIR" --shell /usr/sbin/nologin --user-group "$SVC_USER"
  fi
}

svc_group() {
  if (( DRY_RUN )) && ! id "$SVC_USER" >/dev/null 2>&1; then echo "$SVC_USER"; return; fi
  id -gn "$SVC_USER"
}

ensure_data_dir() {
  run mkdir -p "$DATA_DIR"
  run chown "$SVC_USER:$(svc_group)" "$DATA_DIR"
  run chmod 700 "$DATA_DIR"
}

# ---- 版本資料夾與連結 ----

# new_release 二進位檔：複製進新的版本資料夾，回傳資料夾路徑
new_release() {
  local bin="$1" ver stamp dir
  # 版本取執行檔的 sha256 前 8 碼（沒有 version 子指令；同一個檔重複安裝也分得出來）
  ver="$(shasum -a 256 "$bin" 2>/dev/null | cut -c1-8 || echo myriagent)"
  stamp="$(date +%Y%m%d-%H%M%S)"
  dir="$RELEASES/${ver}-${stamp}"
  run mkdir -p "$dir" >&2
  run install -m 0755 "$bin" "$dir/myriagent" >&2
  echo "$dir"
}

# switch_link 連結 目標：原子地換連結
switch_link() {
  local link="$1" target="$2"
  if [[ "$OS" == "Darwin" ]]; then
    run ln -sfh "$target" "$link"
  else
    run ln -sfn "$target" "$link.tmp"
    run mv -T "$link.tmp" "$link"
  fi
}

resolve() { if [[ -L "$1" ]]; then readlink "$1"; fi; }

# ---- 服務 ----

write_service() {
  if [[ "$OS" == "Darwin" ]]; then
    write_file "$PLIST" 0644 <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>$LABEL</string>
  <key>UserName</key><string>$SVC_USER</string>
  <key>ProgramArguments</key>
  <array>
    <string>$CURRENT/myriagent</string>
    <string>hub</string>
    <string>serve</string>
    <string>--data</string>
    <string>$DATA_DIR</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ExitTimeOut</key><integer>60</integer>
  <key>StandardOutPath</key><string>$DATA_DIR/stdout.log</string>
  <key>StandardErrorPath</key><string>$DATA_DIR/stderr.log</string>
</dict>
</plist>
EOF
  else
    write_file "$UNIT" 0644 <<EOF
[Unit]
Description=Myriagent Hub（多台電腦同步與網頁版）
After=network-online.target
Wants=network-online.target

[Service]
User=$SVC_USER
Group=$(svc_group)
ExecStart=$CURRENT/myriagent hub serve --data $DATA_DIR
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=yes
ProtectSystem=strict
ReadWritePaths=$DATA_DIR
ProtectHome=yes
PrivateTmp=yes
Restart=on-failure
RestartSec=5
TimeoutStopSec=60

[Install]
WantedBy=multi-user.target
EOF
  fi
}

svc_start() {
  if [[ "$OS" == "Darwin" ]]; then
    run launchctl bootstrap system "$PLIST"
  else
    run systemctl daemon-reload
    run systemctl enable myriagent-hub.service
    run systemctl start myriagent-hub.service
  fi
}

svc_stop() {
  if [[ "$OS" == "Darwin" ]]; then
    run launchctl bootout "system/$LABEL" || true
  else
    run systemctl stop myriagent-hub.service || true
  fi
}

svc_status() {
  if [[ "$OS" == "Darwin" ]]; then
    run launchctl print "system/$LABEL" || true
  else
    run systemctl --no-pager status myriagent-hub.service || true
  fi
}

write_wrapper() {
  write_file "$WRAPPER" 0755 <<EOF
#!/bin/sh
# 主控台：以服務帳號執行（收件匣的檔案要是服務帳號的）
# hub admin 要子指令在前、選項在後，所以 --data 接在子指令後面
if [ \$# -eq 0 ]; then exec sudo -u $SVC_USER "$CURRENT/myriagent" hub admin; fi
cmd="\$1"; shift
exec sudo -u $SVC_USER "$CURRENT/myriagent" hub admin "\$cmd" --data "$DATA_DIR" "\$@"
EOF
}

# health_gate [build]：最多等 60 秒到健康檢查通過
health_gate() {
  local build="${1:-}" args=(hub admin health --data "$DATA_DIR")
  [[ -n "$build" ]] && args+=(--expect-build "$build")
  if (( DRY_RUN )); then
    run sudo -u "$SVC_USER" "$CURRENT/myriagent" "${args[@]}"
    return 0
  fi
  local i
  for i in $(seq 1 30); do
    if sudo -u "$SVC_USER" "$CURRENT/myriagent" "${args[@]}"; then return 0; fi
    sleep 2
  done
  return 1
}

# ---- 子指令 ----

cmd_install() {
  local bin="" domain="" email="" tls="" listen="" redirect="" cert="" key="" origin=""
  while (($#)); do
    case "$1" in
      --binary) bin="$2"; shift 2 ;;
      --domain) domain="$2"; shift 2 ;;
      --email) email="$2"; shift 2 ;;
      --tls) tls="$2"; shift 2 ;;
      --listen) listen="$2"; shift 2 ;;
      --http-redirect) redirect="$2"; shift 2 ;;
      --cert) cert="$2"; shift 2 ;;
      --key) key="$2"; shift 2 ;;
      --public-origin) origin="$2"; shift 2 ;;
      --dry-run) DRY_RUN=1; shift ;;
      *) die "不認得的選項 $1" ;;
    esac
  done
  [[ -n "$bin" && -x "$bin" ]] || die "要用 --binary 指定 myriagent 執行檔"
  [[ -n "$domain" ]] || die "要用 --domain 指定對外的網域"
  require_root
  ensure_user
  ensure_data_dir
  run mkdir -p "$RELEASES"
  local rel
  rel="$(new_release "$bin")"
  switch_link "$CURRENT" "$rel"
  local init=(hub init --data "$DATA_DIR" --domain "$domain")
  [[ -n "$email" ]] && init+=(--email "$email")
  [[ -n "$tls" ]] && init+=(--tls "$tls")
  [[ -n "$listen" ]] && init+=(--listen "$listen")
  [[ -n "$redirect" ]] && init+=(--http-redirect "$redirect")
  [[ -n "$cert" ]] && init+=(--cert "$cert")
  [[ -n "$key" ]] && init+=(--key "$key")
  [[ -n "$origin" ]] && init+=(--public-origin "$origin")
  as_svc "$CURRENT/myriagent" "${init[@]}"
  write_service
  write_wrapper
  svc_start
  if ! health_gate; then
    die "服務啟動了但健康檢查沒通過：看 $DATA_DIR/hub.log" 3
  fi
  as_svc "$CURRENT/myriagent" hub admin status --data "$DATA_DIR" || true
  log "安裝完成。請馬上到 https://$domain/ 以 admin／changeme2026 登入並改密碼（改之前不能使用網頁版、也不能核准電腦的配對）"
  log "主控台：sudo myriagent-hub-admin status"
}

# 停止狀態下複製資料庫（含 -wal、-shm），只留最新的 5 份
predeploy_copy() {
  local stamp="$1" dst="$DATA_DIR/predeploy"
  run mkdir -p "$dst"
  local f
  for f in hub.db hub.db-wal hub.db-shm; do
    if (( DRY_RUN )) || [[ -f "$DATA_DIR/$f" ]]; then
      run cp -p "$DATA_DIR/$f" "$dst/${f/hub.db/hub-$stamp.db}"
    fi
  done
  run chown -R "$SVC_USER:$(svc_group)" "$dst"
  if (( ! DRY_RUN )); then
    # shellcheck disable=SC2012
    ls -1t "$dst"/hub-*.db 2>/dev/null | tail -n +6 | while read -r old; do rm -f "$old" "$old-wal" "$old-shm"; done
  fi
}

retention() {
  local keep="$1" cur prev
  cur="$(resolve "$CURRENT")"; prev="$(resolve "$PREVIOUS")"
  (( DRY_RUN )) && { log "（dry-run）保留最新的 $keep 個版本"; return; }
  # shellcheck disable=SC2012
  ls -1dt "$RELEASES"/*/ 2>/dev/null | sed 's:/$::' | tail -n +"$((keep + 1))" | while read -r d; do
    [[ "$d" == "$cur" || "$d" == "$prev" ]] && continue
    rm -rf "$d"
  done
}

free_space_ok() {
  (( DRY_RUN )) && return 0
  local need avail
  need=$(du -sk "$DATA_DIR"/hub.db* 2>/dev/null | awk '{s+=$1} END {print s+0}')
  avail=$(df -Pk "$DATA_DIR" | awk 'NR==2 {print $4}')
  (( avail > need * 2 + 102400 ))
}

cmd_update() {
  local bin="" keep=5 skip_drain=0 build=""
  while (($#)); do
    case "$1" in
      --binary) bin="$2"; shift 2 ;;
      --keep) keep="$2"; shift 2 ;;
      --skip-drain) skip_drain=1; shift ;;
      --build) build="$2"; shift 2 ;;
      --dry-run) DRY_RUN=1; shift ;;
      *) die "不認得的選項 $1" ;;
    esac
  done
  [[ -n "$bin" && -x "$bin" ]] || die "要用 --binary 指定新版的 myriagent 執行檔"
  require_root
  local old new stamp
  old="$(resolve "$CURRENT")"
  (( DRY_RUN )) || [[ -n "$old" ]] || die "還沒安裝（$CURRENT 不存在）：先執行 install"
  new="$(new_release "$bin")"
  log "preflight（新版、舊版的服務照常運作）"
  as_svc "$new/myriagent" hub admin preflight --data "$DATA_DIR" || die "新版的 preflight 沒通過，沒有換版" 2
  free_space_ok || die "磁碟空間不夠複製資料庫，沒有換版" 2
  if (( ! skip_drain )); then
    as_svc "$CURRENT/myriagent" hub admin drain --data "$DATA_DIR" --seconds 120 ||
      log "排空沒成功（服務沒在跑或沒回應）：照樣繼續，電腦會在重啟期間重連"
  fi
  svc_stop
  stamp="$(date +%Y%m%d-%H%M%S)"
  predeploy_copy "$stamp"
  [[ -n "$old" ]] && switch_link "$PREVIOUS" "$old"
  switch_link "$CURRENT" "$new"
  svc_start
  if health_gate "$build"; then
    retention "$keep"
    log "更新完成：$new"
    return 0
  fi
  log "新版的健康檢查沒通過：回滾到 $old"
  svc_stop
  switch_link "$CURRENT" "$old"
  svc_start
  if health_gate; then
    log "已回滾到舊版（資料庫沒有還原）。換版前的資料庫在 $DATA_DIR/predeploy/hub-$stamp.db；"
    log "要還原：停止服務後執行 sudo myriagent-hub-admin restore $DATA_DIR/predeploy/hub-$stamp.db"
  else
    log "回滾之後健康檢查也沒通過：看 $DATA_DIR/hub.log"
  fi
  exit 4
}

cmd_rollback() {
  while (($#)); do
    case "$1" in
      --dry-run) DRY_RUN=1; shift ;;
      *) die "不認得的選項 $1" ;;
    esac
  done
  require_root
  local prev cur
  prev="$(resolve "$PREVIOUS")"; cur="$(resolve "$CURRENT")"
  (( DRY_RUN )) || [[ -n "$prev" && -d "$prev" ]] || die "沒有上一版可以回滾"
  svc_stop
  switch_link "$CURRENT" "$prev"
  [[ -n "$cur" ]] && switch_link "$PREVIOUS" "$cur"
  svc_start
  health_gate || die "回滾之後健康檢查沒通過：看 $DATA_DIR/hub.log" 3
  log "已回滾到 ${prev}（資料庫沒有變動）"
}

cmd_uninstall() {
  local purge=0
  while (($#)); do
    case "$1" in
      --purge) purge=1; shift ;;
      --dry-run) DRY_RUN=1; shift ;;
      *) die "不認得的選項 $1" ;;
    esac
  done
  require_root
  svc_stop
  if [[ "$OS" == "Darwin" ]]; then
    run rm -f "$PLIST"
  else
    run systemctl disable myriagent-hub.service || true
    run rm -f "$UNIT"
    run systemctl daemon-reload
  fi
  run rm -f "$WRAPPER"
  run rm -rf "$INSTALL_ROOT"
  if (( purge )); then
    run rm -rf "$DATA_DIR"
    log "已移除程式與資料（${DATA_DIR}）"
  else
    log "已移除程式；資料留在 ${DATA_DIR}（--purge 才刪）"
  fi
}

cmd_status() {
  while (($#)); do
    case "$1" in
      --dry-run) DRY_RUN=1; shift ;;
      *) die "不認得的選項 $1" ;;
    esac
  done
  svc_status
  run "$WRAPPER" status || true
}

usage() {
  cat <<'EOF'
用法：sudo tools/hub/install.sh <子指令> [選項]
  install   --binary PATH --domain hub.example.com [--email 信箱] [--tls acme|self|files] [--listen :443] [--http-redirect :80]
            [--cert PEM --key PEM]（--tls files：自備憑證）[--public-origin https://網域:埠]（非 443 埠）
  update    --binary PATH [--keep 5] [--skip-drain] [--build 組建]
  rollback
  uninstall [--purge]
  status
每個子指令都可以加 --dry-run：只印出要執行的指令，不需要 root、不改任何東西。
EOF
}

main() {
  local sub="${1:-}"
  [[ $# -gt 0 ]] && shift
  case "$sub" in
    install) cmd_install "$@" ;;
    update) cmd_update "$@" ;;
    rollback) cmd_rollback "$@" ;;
    uninstall) cmd_uninstall "$@" ;;
    status) cmd_status "$@" ;;
    -h|--help|help|"") usage ;;
    *) usage; exit 2 ;;
  esac
}

main "$@"
