#!/usr/bin/env bash
# =============================================================================
# MCP Hub アンインストーラー (Linux / Ubuntu など)
#
# 使い方:
#   curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/hub-uninstall.sh | sudo bash
#   sudo bash hub-uninstall.sh            # サービスとバイナリを削除 (設定とデータは残す)
#   sudo bash hub-uninstall.sh --purge    # 設定(/etc/mcphub)・データ・mcphub ユーザーも削除
#   sudo bash hub-uninstall.sh -y         # 確認を省く
#
# 既定では /etc/mcphub と /var/lib/mcphub (または設定の data_dir) を残します。
# 消すと Hub の DB・端末の鍵・共有ファイルが戻せなくなります。
# =============================================================================
set -euo pipefail

PURGE=0
ASSUME_YES=0
NON_INTERACTIVE=0
INTERACTIVE=1

BIN_DIR="/usr/local/bin"
ETC_DIR="/etc/mcphub"
CONF_FILE="$ETC_DIR/hub.toml"
UNIT_FILE="/etc/systemd/system/mcphub.service"
SERVICE_USER="mcphub"

if [[ -t 1 ]]; then
  C_RESET=$'\033[0m'
  C_BOLD=$'\033[1m'
  C_RED=$'\033[31m'
  C_GREEN=$'\033[32m'
  C_YELLOW=$'\033[33m'
  C_BLUE=$'\033[34m'
else
  C_RESET="" C_BOLD="" C_RED="" C_GREEN="" C_YELLOW="" C_BLUE=""
fi

info() { printf '%s==>%s %s\n' "$C_BLUE" "$C_RESET" "$*"; }
ok()   { printf '%s[OK]%s %s\n' "$C_GREEN" "$C_RESET" "$*"; }
warn() { printf '%s[注意]%s %s\n' "$C_YELLOW" "$C_RESET" "$*" >&2; }
die()  { printf '%s[エラー]%s %s\n' "$C_RED" "$C_RESET" "$*" >&2; exit 1; }

for arg in "$@"; do
  case "$arg" in
    --purge) PURGE=1 ;;
    -y|--yes) ASSUME_YES=1 ;;
    --non-interactive) NON_INTERACTIVE=1 ;;
    -h|--help|help)
      cat <<'USAGE'
MCP Hub アンインストーラー (Linux)

使い方:
  sudo bash hub-uninstall.sh [オプション]
  curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/hub-uninstall.sh | sudo bash

オプション:
  --purge            設定(/etc/mcphub)・データ・mcphub ユーザーも削除
  -y, --yes          確認を省く
  --non-interactive  質問しない
USAGE
      exit 0
      ;;
    *) die "知らない引数です: $arg (--help で使い方)" ;;
  esac
done

if [[ "${EUID:-$(id -u)}" -ne 0 ]]; then
  die "root 権限が必要です。sudo を付けて実行してください (例: curl ... | sudo bash)"
fi

if [[ "$NON_INTERACTIVE" -eq 0 && ! -t 0 ]]; then
  if [[ -r /dev/tty && -w /dev/tty ]]; then
    exec < /dev/tty
  else
    INTERACTIVE=0
    NON_INTERACTIVE=1
  fi
fi

confirm() {
  local prompt="$1" def="${2:-n}" reply=""
  if [[ "$NON_INTERACTIVE" -eq 1 || "$INTERACTIVE" -eq 0 || "$ASSUME_YES" -eq 1 ]]; then
    [[ "$def" == "y" ]]
    return
  fi
  if [[ "$def" == "y" ]]; then
    read -r -p "$prompt [Y/n]: " reply || reply=""
    reply="${reply:-y}"
  else
    read -r -p "$prompt [y/N]: " reply || reply=""
    reply="${reply:-n}"
  fi
  case "$reply" in
    y|Y|yes|YES|Yes) return 0 ;;
    *) return 1 ;;
  esac
}

toml_get() {  # toml_get <file> <key>
  local file="$1" key="$2"
  sed -n "s/^[[:space:]]*${key}[[:space:]]*=[[:space:]]*\"\([^\"]*\)\".*/\1/p" "$file" | head -n 1
}

systemd_available() {
  command -v systemctl >/dev/null 2>&1 && [[ -d /run/systemd/system ]]
}

echo
echo "${C_BOLD}== MCP Hub アンインストール ==${C_RESET}"

data_dir="/var/lib/mcphub"
if [[ -f "$CONF_FILE" ]]; then
  cur=$(toml_get "$CONF_FILE" data_dir)
  if [[ -n "$cur" ]]; then
    data_dir="$cur"
  fi
fi

if systemd_available; then
  systemctl disable --now mcphub >/dev/null 2>&1 || true
  systemctl stop mcphub >/dev/null 2>&1 || true
  ok "mcphub サービスを停止しました"
fi
if [[ -f "$UNIT_FILE" ]]; then
  rm -f "$UNIT_FILE"
  if systemd_available; then
    systemctl daemon-reload || true
  fi
  ok "systemd ユニットを削除しました: $UNIT_FILE"
fi

for b in "$BIN_DIR/mcphub" "$BIN_DIR/hubctl"; do
  if [[ -f "$b" ]]; then
    rm -f "$b"
    ok "削除しました: $b"
  fi
done

if [[ "$PURGE" -eq 0 && "$NON_INTERACTIVE" -eq 0 && "$INTERACTIVE" -eq 1 && "$ASSUME_YES" -eq 0 ]]; then
  echo
  warn "設定 ($ETC_DIR) とデータ ($data_dir) はまだ残っています。"
  if confirm "設定とデータ(mcphub の DB・トークン・共有ファイル)も削除しますか? 元に戻せません" n; then
    PURGE=1
  fi
fi

if [[ "$PURGE" -eq 1 ]]; then
  if [[ "$data_dir" == /* && "$data_dir" != "/" && ${#data_dir} -gt 4 ]]; then
    rm -rf "$data_dir"
    ok "データを削除しました: $data_dir"
  else
    warn "データ置き場のパスが不正なので削除しませんでした: $data_dir"
  fi
  rm -rf "$ETC_DIR"
  ok "設定を削除しました: $ETC_DIR"
  if id -u "$SERVICE_USER" >/dev/null 2>&1; then
    if userdel "$SERVICE_USER" 2>/dev/null; then
      ok "システムユーザー $SERVICE_USER を削除しました"
    else
      warn "ユーザー $SERVICE_USER を削除できませんでした (手動で userdel $SERVICE_USER)"
    fi
  fi
else
  echo
  echo "設定とデータは残しました:"
  echo "  $ETC_DIR"
  echo "  $data_dir"
  echo "  消す場合は: sudo bash hub-uninstall.sh --purge"
fi
echo
ok "アンインストールが完了しました。"
