#!/usr/bin/env bash
# =============================================================================
# MCP Hub 更新ツール (Linux / Ubuntu など)
#
# 使い方:
#   sudo bash hub-update.sh                 # 最新リリースに更新 (すでに最新なら何もしない)
#   sudo bash hub-update.sh --check         # 今の版と最新リリースを表示するだけ
#   sudo bash hub-update.sh --version v0.1.1
#   sudo bash hub-update.sh --force         # 同じ版でも入れ直す
#   curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/hub-update.sh | sudo bash
#
# やること:
#   1. /etc/mcphub/VERSION の版と、GitHub の latest Release のタグを比べる
#   2. mcphub / hubctl / SHA256SUMS.txt を取得し、SHA-256 を照合する (合わなければ中止)
#   3. 今の /usr/local/bin/mcphub と hubctl を /var/backups/mcphub/<日時>/ にバックアップ
#   4. 新しいバイナリとアトミックに入れ替え、mcphub.service を再起動
#   5. systemctl is-active mcphub を確認し、起動しなければ自動で元に戻す
#
# 触らないもの: /etc/mcphub/hub.toml, /etc/mcphub/env, /var/lib/mcphub/ (設定とデータ)
#
# オプション:
#   --version vX.Y.Z   この版にする
#   --repo owner/name  リポジトリ (既定: DTT-JP/mcphub)
#   --force            同じ版でも入れ直す
#   --check            確認だけして終わる
#   -y, --yes          確認を省く
#   --non-interactive  質問しない
# =============================================================================
set -euo pipefail

REPO="${MCPHUB_REPO:-DTT-JP/mcphub}"
TARGET_VERSION="${MCPHUB_VERSION:-}"
FORCE=0
CHECK_ONLY=0
ASSUME_YES=0
NON_INTERACTIVE=0
INTERACTIVE=1

BIN_DIR="/usr/local/bin"
ETC_DIR="/etc/mcphub"
VERSION_FILE="$ETC_DIR/VERSION"
BACKUP_ROOT="/var/backups/mcphub"

TMP_ROOT=""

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
err()  { printf '%s[エラー]%s %s\n' "$C_RED" "$C_RESET" "$*" >&2; }
die()  { err "$*"; exit 1; }

cleanup() {
  if [[ -n "$TMP_ROOT" && -d "$TMP_ROOT" ]]; then
    rm -rf "$TMP_ROOT"
  fi
}
trap cleanup EXIT

usage() {
  cat <<'USAGE'
MCP Hub 更新ツール (Linux)

使い方:
  sudo bash hub-update.sh [オプション]
  curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/hub-update.sh | sudo bash

オプション:
  --version vX.Y.Z   この版にする (既定: 最新リリース)
  --repo owner/name  リポジトリ (既定: DTT-JP/mcphub)
  --force            同じ版でも入れ直す
  --check            今の版と最新リリースを表示するだけ
  -y, --yes          確認を省く
  --non-interactive  質問しない
USAGE
}

main() {
while [[ $# -gt 0 ]]; do
  case "$1" in
    -h|--help|help)
      usage
      exit 0
      ;;
    --version)
      [[ $# -ge 2 ]] || die "--version の後にタグ (例: v0.1.1) を指定してください"
      TARGET_VERSION="$2"
      shift
      ;;
    --version=*)
      TARGET_VERSION="${1#*=}"
      ;;
    --repo)
      [[ $# -ge 2 ]] || die "--repo の後に owner/name を指定してください"
      REPO="$2"
      shift
      ;;
    --repo=*)
      REPO="${1#*=}"
      ;;
    --force)
      FORCE=1
      ;;
    --check)
      CHECK_ONLY=1
      ;;
    -y|--yes)
      ASSUME_YES=1
      ;;
    --non-interactive)
      NON_INTERACTIVE=1
      ;;
    *)
      die "知らない引数です: $1 (--help で使い方)"
      ;;
  esac
  shift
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
  local prompt="$1" reply=""
  if [[ "$NON_INTERACTIVE" -eq 1 || "$INTERACTIVE" -eq 0 || "$ASSUME_YES" -eq 1 ]]; then
    return 0
  fi
  read -r -p "$prompt [Y/n]: " reply || reply=""
  reply="${reply:-y}"
  case "$reply" in
    y|Y|yes|YES|Yes) return 0 ;;
    *) return 1 ;;
  esac
}

sha_cmd() {
  if command -v sha256sum >/dev/null 2>&1; then
    printf 'sha256sum'
  elif command -v shasum >/dev/null 2>&1; then
    printf 'shasum -a 256'
  else
    die "sha256sum も shasum も見つかりません。coreutils を入れてください。"
  fi
}

systemd_available() {
  command -v systemctl >/dev/null 2>&1 && [[ -d /run/systemd/system ]]
}

# GitHub の releases/latest が指すタグ (例: v0.1.1) を返す
resolve_latest_tag() {
  local url
  if url=$(curl -fsSL -o /dev/null --connect-timeout 20 --max-time 60 -w '%{url_effective}' \
      "https://github.com/$REPO/releases/latest" 2>/dev/null); then
    case "$url" in
      */tag/*)
        printf '%s' "${url##*/}"
        return 0
        ;;
    esac
  fi
  return 1
}

download_file() {  # download_file <url> <保存先>
  local url="$1" dest="$2" code
  if ! code=$(curl -sS -L --retry 2 --retry-delay 2 --connect-timeout 20 -o "$dest" -w '%{http_code}' "$url"); then
    rm -f "$dest"
    die "ダウンロードに失敗しました(通信できません): $url"
  fi
  if [[ "$code" == "200" ]]; then
    return 0
  fi
  rm -f "$dest"
  err "ダウンロードに失敗しました (HTTP $code): $url"
  if [[ "$code" == "404" || "$code" == "401" || "$code" == "403" ]]; then
    cat >&2 <<EOF
  確認してください:
    ・リポジトリ $REPO が公開 (Public) のままか (非公開だと認証が必要です)。
    ・その Version ($TARGET_VERSION) の Release が公開済みか。
    ・別のリポジトリなら --repo owner/name を指定してください。
EOF
  fi
  exit 1
}

# ---- 今の版と、入れ先の版を決める ----
CURRENT_VERSION=""
if [[ -f "$VERSION_FILE" ]]; then
  CURRENT_VERSION=$(tr -d '[:space:]' < "$VERSION_FILE" || true)
fi

if [[ -z "$TARGET_VERSION" ]]; then
  info "最新リリースを確認しています: https://github.com/$REPO/releases/latest"
  if ! TARGET_VERSION=$(resolve_latest_tag); then
    die "最新リリースのタグを確認できませんでした。ネットワーク接続とリポジトリ($REPO)が公開かどうかを確認してください。"
  fi
fi

echo
echo "${C_BOLD}== MCP Hub の更新確認 ==${C_RESET}"
echo "  いまの版 : ${CURRENT_VERSION:-未記録}"
echo "  入れ先   : $TARGET_VERSION ($REPO)"

if [[ "$CHECK_ONLY" -eq 1 ]]; then
  if [[ -n "$CURRENT_VERSION" && "$CURRENT_VERSION" == "$TARGET_VERSION" ]]; then
    ok "すでに最新です ($CURRENT_VERSION)"
  else
    info "更新があります: ${CURRENT_VERSION:-未記録} -> $TARGET_VERSION"
  fi
  exit 0
fi

if [[ -n "$CURRENT_VERSION" && "$CURRENT_VERSION" == "$TARGET_VERSION" && "$FORCE" -eq 0 ]]; then
  ok "すでに最新です ($CURRENT_VERSION)。入れ直すには --force を付けてください。"
  exit 0
fi

if [[ ! -x "$BIN_DIR/mcphub" ]]; then
  die "$BIN_DIR/mcphub がありません。先に hub-install.sh でインストールしてください。"
fi

if ! confirm "いまの版 (${CURRENT_VERSION:-未記録}) を $TARGET_VERSION に更新して mcphub を再起動しますか?"; then
  info "中止しました (何も変更していません)。"
  exit 0
fi

# ---- 取得と SHA-256 照合 ----
TMP_ROOT=$(mktemp -d "/tmp/mcphub-update.XXXXXX")
BASE="https://github.com/$REPO/releases/download/$TARGET_VERSION"
SHA=$(sha_cmd)
info "リリース $TARGET_VERSION から取得します: $BASE"
download_file "$BASE/SHA256SUMS.txt" "$TMP_ROOT/SHA256SUMS.txt"
download_file "$BASE/mcphub" "$TMP_ROOT/mcphub"
download_file "$BASE/hubctl" "$TMP_ROOT/hubctl"
chmod 755 "$TMP_ROOT/mcphub" "$TMP_ROOT/hubctl"
for name in mcphub hubctl; do
  expected=$(awk -v n="$name" '{f=$2; sub(/^\*/,"",f); if (f==n) {print $1; exit}}' "$TMP_ROOT/SHA256SUMS.txt")
  if [[ -z "$expected" ]]; then
    die "SHA256SUMS.txt に $name のハッシュがありません。リリースの内容を確認してください。"
  fi
  # shellcheck disable=SC2086
  actual=$($SHA "$TMP_ROOT/$name" | awk '{print $1}')
  if [[ "$actual" != "$expected" ]]; then
    die "SHA-256 が一致しません: $name (期待値 $expected / 実際 $actual)。ダウンロードされたファイルを信用できないため中止します。"
  fi
  ok "$name の SHA-256 を確認しました ($actual)"
done

# ---- バックアップして入れ替える ----
STAMP=$(date +%Y%m%d-%H%M%S)
BACKUP_DIR="$BACKUP_ROOT/$STAMP"
mkdir -p "$BACKUP_DIR"
BACKED_UP=""
for name in mcphub hubctl; do
  if [[ -f "$BIN_DIR/$name" ]]; then
    cp -p "$BIN_DIR/$name" "$BACKUP_DIR/$name"
    BACKED_UP="$BACKED_UP $name"
  fi
done
if [[ -n "$BACKED_UP" ]]; then
  ok "今のバイナリをバックアップしました: $BACKUP_DIR ($BACKED_UP)"
fi

for name in mcphub hubctl; do
  install -m 755 "$TMP_ROOT/$name" "$BIN_DIR/.$name.new"
  mv -f "$BIN_DIR/.$name.new" "$BIN_DIR/$name"
  ok "$BIN_DIR/$name を入れ替えました"
done

restart_and_check() {
  if ! systemd_available; then
    warn "systemd が見つからない環境のため、再起動の確認はスキップしました。"
    return 0
  fi
  systemctl restart mcphub || true
  local _ i=0
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    if systemctl is-active --quiet mcphub; then
      i=1
      break
    fi
    sleep 1
  done
  if [[ "$i" -ne 1 ]]; then
    return 1
  fi
  ok "mcphub サービスは起動しています (systemctl is-active: active)"
  return 0
}

if restart_and_check; then
  install -d -m 755 "$ETC_DIR"
  printf '%s\n' "$TARGET_VERSION" > "$ETC_DIR/.VERSION.new.$$"
  chmod 644 "$ETC_DIR/.VERSION.new.$$"
  mv -f "$ETC_DIR/.VERSION.new.$$" "$VERSION_FILE"
  echo
  ok "更新が完了しました: ${CURRENT_VERSION:-未記録} -> $TARGET_VERSION"
  echo "  前のバイナリ: $BACKUP_DIR"
  echo "  設定とデータには触れていません: $ETC_DIR/hub.toml, $ETC_DIR/env, /var/lib/mcphub"
  exit 0
fi

# ---- 起動しなかったら自動で元に戻す ----
err "mcphub サービスが起動しませんでした。前のバイナリに戻します..."
ROLLBACK_OK=1
for name in mcphub hubctl; do
  if [[ -f "$BACKUP_DIR/$name" ]]; then
    if install -m 755 "$BACKUP_DIR/$name" "$BIN_DIR/.$name.rollback" && mv -f "$BIN_DIR/.$name.rollback" "$BIN_DIR/$name"; then
      ok "$BIN_DIR/$name を元に戻しました"
    else
      ROLLBACK_OK=0
    fi
  elif [[ "$BACKED_UP" != *" $name"* ]]; then
    rm -f "$BIN_DIR/$name"
    warn "もともと無かった $BIN_DIR/$name を削除しました"
  fi
done
if [[ "$ROLLBACK_OK" -eq 1 ]] && restart_and_check; then
  err "更新に失敗したため、前の版 (${CURRENT_VERSION:-未記録}) に戻しました。バックアップ: $BACKUP_DIR"
else
  err "元に戻しましたが、サービスが起動しません。次でログを確認してください: journalctl -u mcphub -n 80 --no-pager"
fi
return 1
}

main "$@"
