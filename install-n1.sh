#!/bin/sh
set -eu

REPO="xiaobei206/baya"
ASSET_URL="https://github.com/${REPO}/releases/latest/download/baya-linux-arm64"
SUM_URL="https://github.com/${REPO}/releases/latest/download/SHA256SUMS.txt"
INSTALL_BIN="/usr/local/bin/baya"
APP_DIR="/opt/baya"
CONFIG_DIR="/etc/baya"
CONFIG_FILE="${CONFIG_DIR}/config.json"
LOG_DIR="/var/log"

say() { printf '%s\n' "[baya] $*"; }
die() { printf '%s\n' "[baya] ERROR: $*" >&2; exit 1; }

if [ "$(id -u)" -ne 0 ]; then
  die "请以 root 运行：curl -fsSL https://github.com/${REPO}/releases/latest/download/install-n1.sh | sudo sh"
fi

ARCH="$(uname -m)"
case "$ARCH" in
  aarch64|arm64) ;;
  *) die "当前架构是 $ARCH；本安装包仅支持 N1 常见的 aarch64/ARM64。" ;;
esac

command -v curl >/dev/null 2>&1 || command -v wget >/dev/null 2>&1 || die "系统需要 curl 或 wget"
mkdir -p "$APP_DIR" "$CONFIG_DIR" "$LOG_DIR" "$(dirname "$INSTALL_BIN")"

TMP_BIN="${INSTALL_BIN}.new"
TMP_SUM="/tmp/baya-SHA256SUMS.txt"
rm -f "$TMP_BIN" "$TMP_SUM"
say "下载最新 Linux ARM64 程序..."
say "安装目录：$(dirname "$INSTALL_BIN")"
if command -v curl >/dev/null 2>&1; then
  curl -fL --retry 3 --connect-timeout 15 "$ASSET_URL" -o "$TMP_BIN" || {
    rm -f "$TMP_BIN"
    die "下载失败。请先确认 GitHub Actions 已完成首次发布。"
  }
  curl -fL --retry 3 --connect-timeout 15 "$SUM_URL" -o "$TMP_SUM" || {
    rm -f "$TMP_BIN" "$TMP_SUM"
    die "校验文件下载失败，拒绝安装未校验的程序。"
  }
else
  wget -O "$TMP_BIN" "$ASSET_URL" || {
    rm -f "$TMP_BIN"
    die "下载失败。请先确认 GitHub Actions 已完成首次发布。"
  }
  wget -O "$TMP_SUM" "$SUM_URL" || {
    rm -f "$TMP_BIN" "$TMP_SUM"
    die "校验文件下载失败，拒绝安装未校验的程序。"
  }
fi

[ -s "$TMP_BIN" ] || die "下载文件为空"
if command -v sha256sum >/dev/null 2>&1; then
  EXPECTED="$(awk '$2 == "baya-linux-arm64" {print $1}' "$TMP_SUM")"
  ACTUAL="$(sha256sum "$TMP_BIN" | awk '{print $1}')"
  [ -n "$EXPECTED" ] && [ "$EXPECTED" = "$ACTUAL" ] || die "SHA256 校验失败，拒绝安装。"
  say "SHA256 校验通过"
else
  say "系统无 sha256sum，跳过本地校验"
fi
rm -f "$TMP_SUM"
chmod 0755 "$TMP_BIN"
mv -f "$TMP_BIN" "$INSTALL_BIN"

# Keep the old configuration untouched. On first installation, the Go app
# creates a default config automatically on its first start.
chmod 0700 "$CONFIG_DIR"
if [ ! -f "$CONFIG_FILE" ]; then
  for candidate in "$APP_DIR/config.json" "/root/baya/config.json"; do
    if [ -f "$candidate" ]; then
      cp "$candidate" "$CONFIG_FILE"
      chmod 0600 "$CONFIG_FILE"
      say "已迁移现有配置：$candidate"
      break
    fi
  done
fi

say "程序已安装到 $INSTALL_BIN"
say "配置文件：$CONFIG_FILE"

# Use an existing Supervisor when present; otherwise use the native service
# manager of the distro (procd on iStoreOS/OpenWrt, systemd on general Linux).
if command -v supervisord >/dev/null 2>&1 && command -v supervisorctl >/dev/null 2>&1; then
  SUP_DIR=""
  for d in /etc/supervisor/conf.d /etc/supervisord.d; do
    if [ -d "$d" ]; then SUP_DIR="$d"; break; fi
  done
  if [ -z "$SUP_DIR" ]; then
    SUP_DIR="/etc/supervisor/conf.d"
    mkdir -p "$SUP_DIR"
  fi
  cat > "${SUP_DIR}/baya.conf" <<EOF
[program:baya]
command=${INSTALL_BIN} ${CONFIG_FILE}
directory=${APP_DIR}
autostart=true
autorestart=true
startsecs=3
startretries=10
stopsignal=TERM
stopasgroup=true
killasgroup=true
redirect_stderr=true
stdout_logfile=${LOG_DIR}/baya.log
stdout_logfile_maxbytes=5MB
stdout_logfile_backups=3
EOF
  if command -v systemctl >/dev/null 2>&1; then
    systemctl enable supervisor >/dev/null 2>&1 || true
    systemctl start supervisor >/dev/null 2>&1 || true
  elif command -v service >/dev/null 2>&1; then
    service supervisor start >/dev/null 2>&1 || true
  fi
  supervisorctl reread >/dev/null 2>&1 || true
  supervisorctl update >/dev/null 2>&1 || true
  supervisorctl restart baya >/dev/null 2>&1 || supervisorctl start baya >/dev/null 2>&1 || true
  say "已配置 Supervisor 自动启动与异常重启"
elif [ -f /etc/rc.common ]; then
  cat > /etc/init.d/baya <<'EOF'
#!/bin/sh /etc/rc.common
START=99
STOP=10
USE_PROCD=1

start_service() {
    procd_open_instance
    procd_set_param command /usr/local/bin/baya /etc/baya/config.json
    procd_set_param respawn 3600 5 5
    procd_set_param stdout 1
    procd_set_param stderr 1
    procd_close_instance
}
EOF
  chmod 0755 /etc/init.d/baya
  /etc/init.d/baya enable
  /etc/init.d/baya restart || /etc/init.d/baya start
  say "已配置 OpenWrt/iStoreOS procd 开机启动与异常拉起"
elif command -v systemctl >/dev/null 2>&1; then
  cat > /etc/systemd/system/baya.service <<EOF
[Unit]
Description=苏州12320号源雷达
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=${APP_DIR}
ExecStart=${INSTALL_BIN} ${CONFIG_FILE}
Restart=always
RestartSec=5
LimitNOFILE=4096

[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload
  systemctl enable baya
  systemctl restart baya
  say "已配置 systemd 开机启动与异常重启"
else
  die "没有发现 Supervisor、OpenWrt procd 或 systemd，无法配置开机守护。"
fi

say "安装/升级完成。打开 http://<N1局域网IP>:12320 配置医院、科室、医生和邮件。"
say "首次运行会自动生成默认配置；如接口为 HTTP，程序会按当前已知 12320 接口直接工作。"
