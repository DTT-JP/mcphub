#!/usr/bin/env bash
# =============================================================================
# MCP Hub 緊急修復・レスキューツール (Linux / Ubuntu などの VPS)
#
# ふだんの導入・更新・削除は単体スクリプトを使ってください:
#   sudo bash sinstall.sh   # 新規インストール (未導入のときだけ)
#   sudo bash supdate.sh    # 更新
#   sudo bash sremove.sh    # 削除
#
# この shub.sh は、smcphub / shubctl が壊れたときや設定・権限・ユニットを直したいときの
# 便利メニューです (状態診断 / サービス再起動 / バイナリ再配置 / 権限・所有者修復 /
# 設定作り直し / ユニット再生成 / インストール / 更新 / アンインストール)。
#
# 使い方:
#   curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/suzume/v0.3-snp/scripts/shub.sh | sudo bash
#     → 未導入ならインストール / 導入済みなら緊急修復・レスキューメニューが出ます。
#   sudo bash shub.sh              # メニュー (未導入ならインストール)
#   sudo bash shub.sh install      # インストール (sinstall.sh と同じ)
#   sudo bash shub.sh update       # 更新 (supdate.sh と同じ。別名: upgrade)
#   sudo bash shub.sh remove       # 削除 (sremove.sh と同じ。別名: uninstall)
#   sudo bash shub.sh configure    # URL・待受・データ置き場・Gemini キーの変更
#   sudo bash shub.sh status       # 状態・設定の表示 (root 不要・キーは非表示)
#
# 主なオプション:
#   --version vX.Y.Z    使うリリースを指定 (既定: latest = 最新の v*-Suzume.* プレリリース / v は省略可)
#   --repo owner/name   リポジトリを指定 (既定: DTT-JP/mcphub)
#   --check             update の確認だけして終わる
#   --force             update: 同じ版でも入れ直す / install: 導入済みでも上書き再インストール
#   --non-interactive   質問せず、環境変数と既定値で進める
#   --purge             remove/uninstall で /etc/smcphub・データ・smcphub ユーザーも消す
#   -y, --yes           確認を省く
#
# 非対話 (--non-interactive) で使う環境変数:
#   SMCPHUB_PUBLIC_URL / SMCPHUB_WEB_CLIENT_URL / SMCPHUB_LISTEN / SMCPHUB_DATA_DIR /
#   SMCPHUB_GEMINI_MODEL / GEMINI_API_KEY / SMCPHUB_REPO / SMCPHUB_VERSION
# =============================================================================
set -euo pipefail

# ---------- 既定値 ----------
REPO="${SMCPHUB_REPO:-DTT-JP/mcphub}"
VERSION="${SMCPHUB_VERSION:-latest}"
MODE=""
NON_INTERACTIVE=0
INTERACTIVE=1
PURGE=0
ASSUME_YES=0
FORCE=0
CHECK_ONLY=0

BIN_DIR="/usr/local/bin"
ETC_DIR="/etc/smcphub"
CONF_FILE="$ETC_DIR/hub.toml"
ENV_FILE="$ETC_DIR/env"
VERSION_FILE="$ETC_DIR/VERSION"
BACKUP_ROOT="/var/backups/smcphub"
UNIT_FILE="/etc/systemd/system/smcphub.service"
SERVICE_USER="smcphub"

DEFAULT_PUBLIC_URL=""
DEFAULT_LISTEN="127.0.0.1:8797"
DEFAULT_DATA_DIR="/var/lib/smcphub"
DEFAULT_GEMINI_MODEL="gemini-3.8-flash"

TMP_ROOT=""
LAST_BACKUP_DIR=""

# ---------- 表示 ----------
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
MCP Hub 緊急修復・レスキューツール (Linux)
ふだんの導入・更新・削除は sinstall.sh / supdate.sh / sremove.sh を使ってください。
この shub.sh は、壊れたときの修復や設定・権限・ユニットの直しに使う便利メニューです。

使い方:
  curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/suzume/v0.3-snp/scripts/shub.sh | sudo bash
    → 未導入ならインストール / 導入済みなら緊急修復・レスキューメニューが出ます
  sudo bash shub.sh [コマンド] [オプション]

コマンド:
  (なし)        未導入ならインストール / 導入済みなら緊急修復・レスキューメニュー
  install       Hub をインストールして起動する (sinstall.sh と同じ)
  update        最新リリース(または --version の版)に更新して再起動 (supdate.sh と同じ、別名: upgrade)
  remove        停止・サービス削除・バイナリ削除 (sremove.sh と同じ、別名: uninstall)
  configure     URL・待受・データ置き場・Gemini API キーを変更して再起動
  status        サービスの状態・設定の要約(キーは非表示)・待受ポートを表示 (root 不要)
  help, -h      このヘルプ

メニュー (導入済みで無指定のとき):
  1) 状態診断  2) サービス再起動  3) バイナリ再配置  4) 権限・所有者の修復
  5) 設定の作り直し  6) systemd ユニット再生成  7) インストール  8) 最新へ更新
  9) アンインストール  0) 終了 (q でも終了)

オプション:
  --version vX.Y.Z   使うリリース (既定: latest = 最新の v*-Suzume.* プレリリース / v は省略可。0.2.1 のように v なしでも可)
  --repo owner/name  リポジトリ (既定: DTT-JP/mcphub)
  --check            update の確認だけして終わる
  --force            update: 同じ版でも入れ直す / install: 導入済みでも上書き再インストール
  --non-interactive  質問せず環境変数と既定値で進める
  --purge            remove/uninstall で /etc/smcphub・データ・smcphub ユーザーも消す
  -y, --yes          確認を省く

非対話時の環境変数:
  SMCPHUB_PUBLIC_URL  SMCPHUB_WEB_CLIENT_URL  SMCPHUB_LISTEN  SMCPHUB_DATA_DIR
  SMCPHUB_GEMINI_MODEL  GEMINI_API_KEY  SMCPHUB_REPO  SMCPHUB_VERSION
USAGE
}

# ---------- 引数 ----------
# --version に v が無ければ補う (例: 0.2.1 -> v0.2.1)。latest はそのまま。
normalize_version() {
  local v="$1"
  v="${v#v}"
  if [[ -z "$v" || "$v" == "latest" ]]; then
    printf 'latest'
    return 0
  fi
  printf 'v%s' "$v"
}

parse_args() {
  while [[ $# -gt 0 ]]; do
    case "$1" in
      install|update|upgrade|configure|status|remove|uninstall)
        [[ -z "$MODE" ]] || die "コマンドが2つ指定されました: $MODE / $1"
        case "$1" in
          upgrade) MODE="update" ;;
          remove)  MODE="uninstall" ;;
          *)       MODE="$1" ;;
        esac
        ;;
      bootstrap)
        die "bootstrap は廃止されました。端末の登録は英数字 8 文字コードで行います (端末でコードを表示し、サーバーで 'sudo -u smcphub smcphub -config $CONF_FILE pair XXXX-XXXX' を実行)。"
        ;;
      help|-h|--help)
        usage
        exit 0
        ;;
      --version)
        [[ $# -ge 2 ]] || die "--version の後にタグ (例: v0.1.3) を指定してください"
        VERSION="$2"
        shift
        ;;
      --version=*)
        VERSION="${1#*=}"
        ;;
      --repo)
        [[ $# -ge 2 ]] || die "--repo の後に owner/name を指定してください"
        REPO="$2"
        shift
        ;;
      --repo=*)
        REPO="${1#*=}"
        ;;
      --non-interactive)
        NON_INTERACTIVE=1
        ;;
      --bootstrap|--no-bootstrap)
        die "--bootstrap / --no-bootstrap は廃止されました。端末の登録は英数字 8 文字コードで行います (sudo bash sinstall.sh の完了メッセージを参照)。"
        ;;
      --purge)
        PURGE=1
        ;;
      --check)
        CHECK_ONLY=1
        ;;
      --force)
        FORCE=1
        ;;
      -y|--yes)
        ASSUME_YES=1
        ;;
      *)
        die "知らない引数です: $1 (--help で使い方を表示)"
        ;;
    esac
    shift
  done
  [[ -n "$REPO" ]] || die "--repo が空です"
  [[ -n "$VERSION" ]] || die "--version が空です"
  VERSION=$(normalize_version "$VERSION")
  if [[ "$CHECK_ONLY" -eq 1 && -n "$MODE" && "$MODE" != "update" ]]; then
    die "--check は update と一緒に使ってください (例: shub.sh update --check)"
  fi
}

# 標準入力が curl パイプのときは fd 3 で /dev/tty から質問を読む (シェル全体の stdin は差し替えない)。
# TTY がなければ非対話にする。
TTY_FD=0
# 質問を読む端末。テストからは SMCPHUB_TTY_DEV で差し替えられる。
TTY_DEV="${SMCPHUB_TTY_DEV:-/dev/tty}"
setup_stdin() {
  TTY_FD=0
  if [[ "$NON_INTERACTIVE" -eq 1 ]]; then
    INTERACTIVE=0
    return
  fi
  if [[ -t 0 ]]; then
    INTERACTIVE=1
    return
  fi
  # 注意: `exec 3<"$TTY_DEV" 2>/dev/null` のようにコマンド無しの exec で 2>/dev/null を
  # 付けると、stderr の差し替えがシェル全体に残ってしまう。以降の read のプロンプト
  # (stderr に出る) や warn/err がすべて見えなくなる (#63)。fd 3 を開くときだけ
  # 一時的に stderr を隠すよう、{ ...; } 2>/dev/null で囲む。
  if [[ -r "$TTY_DEV" && -w "$TTY_DEV" ]] && { exec 3<"$TTY_DEV"; } 2>/dev/null; then
    TTY_FD=3
    INTERACTIVE=1
  else
    TTY_FD=0
    INTERACTIVE=0
    NON_INTERACTIVE=1
  fi
}

need_root() {
  if [[ "${EUID:-$(id -u)}" -ne 0 ]]; then
    die "root 権限が必要です。sudo を付けて実行してください (例: curl ... | sudo bash)"
  fi
}

# ---------- インストール状態の判定 ----------
is_installed() {
  [[ -e "$BIN_DIR/smcphub" || -e "$UNIT_FILE" || -e "$CONF_FILE" ]]
}

# /etc/smcphub/VERSION に控えた版 (無ければ空)
read_version_file() {
  local v=""
  if [[ -f "$VERSION_FILE" ]]; then
    v=$(tr -d '[:space:]' < "$VERSION_FILE" 2>/dev/null || true)
  fi
  printf '%s' "$v"
}

# ---------- 質問 ----------
# プロンプトは read -p に頼らず、こちらから stderr に明示的に出す。
# そうすれば fd 3 (/dev/tty) やパイプ入力のときでも必ず画面に表示され、
# テストでも「待機表示が出たか」を確かめられる。
ask() {  # ask "表示文" "既定値" -> 答えを標準出力へ
  local prompt="$1" def="${2:-}" reply=""
  if [[ "$NON_INTERACTIVE" -eq 1 || "$INTERACTIVE" -eq 0 ]]; then
    printf '%s' "$def"
    return 0
  fi
  if [[ -n "$def" ]]; then
    printf '  %s [%s] (Enter だけ押すと既定値): ' "$prompt" "$def" >&2
  else
    printf '  %s: ' "$prompt" >&2
  fi
  if ! read -r -u "${TTY_FD:-0}" reply; then
    printf '\n' >&2
    reply=""
  fi
  if [[ -z "$reply" ]]; then
    reply="$def"
  fi
  printf '%s' "$reply"
}

confirm() {  # confirm "表示文" y|n
  local prompt="$1" def="${2:-y}" reply=""
  if [[ "$NON_INTERACTIVE" -eq 1 || "$INTERACTIVE" -eq 0 || "$ASSUME_YES" -eq 1 ]]; then
    [[ "$def" == "y" ]]
    return
  fi
  if [[ "$def" == "y" ]]; then
    printf '  %s [Y/n] (Enter だけ押すと Y / 中止するなら n を入力して Enter): ' "$prompt" >&2
  else
    printf '  %s [y/N] (Enter だけ押すと N / 続けるなら y を入力して Enter): ' "$prompt" >&2
  fi
  if ! read -r -u "${TTY_FD:-0}" reply; then
    printf '\n' >&2
    reply=""
  fi
  reply="${reply//[[:space:]]/}"
  reply="${reply:-$def}"
  case "$reply" in
    y|Y|yes|YES|Yes) return 0 ;;
    *) return 1 ;;
  esac
}

ask_secret() {  # ask_secret "表示文" 既定値(環境変数) -> 標準出力へ
  local prompt="$1" def="${2:-}" reply=""
  if [[ "$NON_INTERACTIVE" -eq 1 || "$INTERACTIVE" -eq 0 ]]; then
    printf '%s' "$def"
    return 0
  fi
  if [[ -n "$def" ]]; then
    printf '  %s [入力すると置き換え / 空欄なら既存を保持]: ' "$prompt" >&2
  else
    printf '  %s [空欄なら設定しない]: ' "$prompt" >&2
  fi
  if ! read -r -u "${TTY_FD:-0}" -s reply; then
    reply=""
  fi
  printf '\n' >&2
  if [[ -z "$reply" ]]; then
    reply="$def"
  fi
  printf '%s' "$reply"
}

# 端末からの Enter 待ち。待機表示を必ず出してから 1 行読む。
# 入力が尽きた (EOF) ときは 1 を返す (呼び出し側はそのまま終了してよい)。
wait_enter() {  # wait_enter "表示文"
  local msg="${1:-続行するには Enter キーを押してください...}" reply=""
  printf '  %s\n' "$msg" >&2
  if ! read -r -u "${TTY_FD:-0}" reply; then
    return 1
  fi
  return 0
}

# ---------- 検証 ----------
valid_public_url() {
  local u="$1"
  [[ "$u" == *'"'* || "$u" == *$'\\'* || "$u" == *$'\r'* || "$u" == *$'\n'* ]] && return 1
  [[ "$u" =~ ^https://[^[:space:]]+$ ]] && return 0
  [[ "$u" =~ ^http://(127\.0\.0\.1|localhost)(:[0-9]+)?(/[^[:space:]]*)?$ ]] && return 0
  return 1
}

valid_listen() {
  [[ "$1" =~ ^127(\.[0-9]{1,3}){3}:[0-9]{1,5}$ ]]
}

valid_data_dir() {
  local d="$1"
  [[ "$d" == /* ]] || return 1
  [[ "$d" != "/" ]] || return 1
  [[ "$d" =~ ^/[A-Za-z0-9._/-]+$ ]] || return 1
  return 0
}

valid_model() {
  [[ "$1" =~ ^[A-Za-z0-9._-]+$ ]]
}

valid_api_key() {
  [[ "$1" =~ ^[A-Za-z0-9._-]+$ ]]
}

# ---------- 質問(検証つき) ----------
prompt_public_url() {
  local def val
  def="${SMCPHUB_PUBLIC_URL:-$DEFAULT_PUBLIC_URL}"
  while true; do
    val=$(ask "Hub の公開URL (例: https://mcp.example.com)" "$def")
    val="${val%/}"
    if valid_public_url "$val"; then
      printf '%s' "$val"
      return 0
    fi
    if [[ "$NON_INTERACTIVE" -eq 1 || "$INTERACTIVE" -eq 0 ]]; then
      die "public_url が不正です: '${val}'。https:// で始まる URL (テスト用は http://127.0.0.1 のみ可) を SMCPHUB_PUBLIC_URL に設定してください。"
    fi
    warn "URL が正しくありません。https:// で始まる URL (テスト用は http://127.0.0.1 だけ) を入れてください。"
  done
}

prompt_web_client_url() {
  local def val
  def="${SMCPHUB_WEB_CLIENT_URL:-$1}"
  while true; do
    val=$(ask "Web クライアントの URL (OAuth の許可画面と CORS で使います。WebUI を使うまで不要)" "$def")
    val="${val%/}"
    if valid_public_url "$val"; then
      printf '%s' "$val"
      return 0
    fi
    if [[ "$NON_INTERACTIVE" -eq 1 || "$INTERACTIVE" -eq 0 ]]; then
      die "web_client_url が不正です: '${val}'。SMCPHUB_WEB_CLIENT_URL を確認してください。"
    fi
    warn "URL が正しくありません。Hub の公開URL と同じか、https:// の URL を入れてください。"
  done
}

prompt_listen() {
  local def val
  def="${SMCPHUB_LISTEN:-$1}"
  while true; do
    val=$(ask "Hub の待受アドレス (127.0.0.1 などのループバックのみ)" "$def")
    if valid_listen "$val"; then
      printf '%s' "$val"
      return 0
    fi
    if [[ "$NON_INTERACTIVE" -eq 1 || "$INTERACTIVE" -eq 0 ]]; then
      die "listen が不正です: '${val}'。127.0.0.1:8797 の形で SMCPHUB_LISTEN に設定してください。"
    fi
    warn "listen は 127.0.0.1:8797 のようなループバックのアドレスにしてください。"
  done
}

prompt_data_dir() {
  local def val
  def="${SMCPHUB_DATA_DIR:-$1}"
  while true; do
    val=$(ask "データ置き場 (SQLite と共有ファイル)" "$def")
    if valid_data_dir "$val"; then
      printf '%s' "$val"
      return 0
    fi
    if [[ "$NON_INTERACTIVE" -eq 1 || "$INTERACTIVE" -eq 0 ]]; then
      die "data_dir が不正です: '${val}'。絶対パス (例: /var/lib/smcphub) を SMCPHUB_DATA_DIR に設定してください。"
    fi
    warn "/ で始まる絶対パス (空白なし) にしてください。例: /var/lib/smcphub"
  done
}

prompt_gemini_model() {
  local def val
  def="${SMCPHUB_GEMINI_MODEL:-$1}"
  while true; do
    val=$(ask "外部AI(Gemini)の既定モデル" "$def")
    if valid_model "$val"; then
      printf '%s' "$val"
      return 0
    fi
    if [[ "$NON_INTERACTIVE" -eq 1 || "$INTERACTIVE" -eq 0 ]]; then
      die "gemini_model が不正です: '${val}'。SMCPHUB_GEMINI_MODEL を確認してください。"
    fi
    warn "英数字と . _ - だけの名前を入れてください。"
  done
}

prompt_api_key() {
  local def val
  def="${GEMINI_API_KEY:-}"
  while true; do
    val=$(ask_secret "Gemini API キー (外部AIを使う場合だけ)" "$def")
    if [[ -z "$val" ]] || valid_api_key "$val"; then
      printf '%s' "$val"
      return 0
    fi
    if [[ "$NON_INTERACTIVE" -eq 1 || "$INTERACTIVE" -eq 0 ]]; then
      die "GEMINI_API_KEY の形が不正です (英数字と . _ - のみ)。"
    fi
    warn "キーに使えない文字が入っています。もう一度入力してください。"
  done
}

# ---------- ダウンロード ----------
# リリース署名 (SHA256SUMS.txt.sig) を検証する Ed25519 公開鍵 (hex)。
# internal/selfupdate/selfupdate.go の DefaultPubKey と同じ値をここに固定で持ち、
# ダウンロードしたファイルからは読まない。
RELEASE_PUBKEY_HEX="5b19f10b08534ffc9c626b76e1f9984077efb5ae5e5538cca20dfd44f8594354"
# 署名検証に使う openssl コマンド (テストで差し替えられるように変数にしている)
OPENSSL_BIN="openssl"

sha_cmd() {
  if command -v sha256sum >/dev/null 2>&1; then
    printf 'sha256sum'
  elif command -v shasum >/dev/null 2>&1; then
    printf 'shasum -a 256'
  else
    die "sha256sum も shasum も見つかりません。coreutils を入れてください。"
  fi
}

# hex テキストのファイルをバイナリに変換する (xxd が無くても bash だけで動く)
hex_to_bin() {  # hex_to_bin <hex のファイル> <出力バイナリ>
  local hex out="$2"
  hex=$(tr -d '[:space:]' < "$1" 2>/dev/null || true)
  [[ -n "$hex" && "$hex" =~ ^[0-9a-fA-F]+$ ]] || return 1
  [[ $(( ${#hex} % 2 )) -eq 0 ]] || return 1
  printf '%b' "$(printf '%s' "$hex" | sed 's/../\\x&/g')" > "$out" || return 1
}

# Ed25519 の検証に使える OpenSSL 3.0 以上があるか (無ければ 1)
openssl_ed25519_available() {
  local bin="${OPENSSL_BIN:-openssl}" line name ver major
  command -v "$bin" >/dev/null 2>&1 || return 1
  line=$("$bin" version 2>/dev/null | head -n 1) || return 1
  name=${line%% *}
  ver=${line#* }
  ver=${ver%% *}
  major=${ver%%.*}
  [[ "$name" == "OpenSSL" ]] || return 1
  [[ "$major" =~ ^[0-9]+$ && "$major" -ge 3 ]] || return 1
  return 0
}

# verify_release_signature <対象ファイル> <署名ファイル(hex)> [公開鍵 hex]
# Ed25519 署名 (hex テキスト 128 文字) を OpenSSL 3.0+ の pkeyutl -rawin で検証する。
# 公開鍵は既定で RELEASE_PUBKEY_HEX (固定値) を使う。
verify_release_signature() {
  local file="$1" sigfile="$2" pubhex="${3:-$RELEASE_PUBKEY_HEX}"
  local bin="${OPENSSL_BIN:-openssl}" work sigbin rc=0
  if ! openssl_ed25519_available; then
    err "署名の検証に必要な OpenSSL 3.0 以上が見つかりません (検証手段なし)。ダウンロードしたファイルは使わず中止します。"
    return 1
  fi
  if ! command -v base64 >/dev/null 2>&1; then
    err "署名の検証に必要な base64 コマンドが見つかりません (検証手段なし)。中止します。"
    return 1
  fi
  if [[ ! -f "$file" ]]; then
    err "署名対象のファイルがありません: $file"
    return 1
  fi
  if [[ ! -f "$sigfile" ]]; then
    err "署名ファイルがありません: ${sigfile##*/} (署名なしのため中止します)"
    return 1
  fi
  if [[ ! "$pubhex" =~ ^[0-9a-fA-F]{64}$ ]]; then
    err "固定している署名公開鍵の形式が不正です。"
    return 1
  fi
  pubhex="${pubhex,,}"
  work=$(mktemp -d "${TMPDIR:-/tmp}/smcphub-sig.XXXXXX") || return 1
  sigbin="$work/sig.bin"
  if ! hex_to_bin "$sigfile" "$sigbin"; then
    rm -rf "$work"
    err "署名ファイル ${sigfile##*/} の形式が不正です (hex の署名ではありません)。中止します。"
    return 1
  fi
  if [[ "$(wc -c < "$sigbin" | tr -d '[:space:]')" != "64" ]]; then
    rm -rf "$work"
    err "署名ファイル ${sigfile##*/} の長さが不正です (64 バイトの Ed25519 署名ではありません)。中止します。"
    return 1
  fi
  # Ed25519 の SubjectPublicKeyInfo (DER 前置 12 バイト + 32 バイトの公開鍵) を PEM にする
  printf '%s' "302a300506032b6570032100${pubhex}" > "$work/pubder.hex"
  if ! hex_to_bin "$work/pubder.hex" "$work/pub.der"; then
    rm -rf "$work"
    err "署名公開鍵の組み立てに失敗しました。"
    return 1
  fi
  {
    printf '%s\n' '-----BEGIN PUBLIC KEY-----'
    base64 < "$work/pub.der" | tr -d '\n'
    printf '\n%s\n' '-----END PUBLIC KEY-----'
  } > "$work/pub.pem"
  if ! "$bin" pkeyutl -verify -pubin -inkey "$work/pub.pem" -rawin -in "$file" -sigfile "$sigbin" >/dev/null 2>&1; then
    err "署名の検証に失敗しました: ${sigfile##*/} が ${file##*/} と一致しません (改ざん・破損の可能性)。中止します。"
    rc=1
  fi
  rm -rf "$work"
  return "$rc"
}

# リリースのダウンロード元。VERSION は呼ぶ前に resolve_latest_tag などでタグに決めておく
# (GitHub の「最新リリース」エンドポイントは Pre-Release を除外して旧 mcphub の安定版を
#  返すため使わない)。
release_base() {
  if [[ -z "$VERSION" || "$VERSION" == "latest" ]]; then
    err "使うリリースのタグが決まっていません (VERSION=$VERSION)"
    return 1
  fi
  printf 'https://github.com/%s/releases/download/%s' "$REPO" "$VERSION"
}

# GitHub API の Releases 一覧から、最新の公開済み Suzume リリース (draft でない
# v*-Suzume.* タグ。例: v0.3.0-Suzume.1) を返す。取れなければ失敗 (err に理由を出す)。
# /releases の latest エンドポイントは Pre-Release を除外して旧 mcphub の安定版 (v0.2.2) を指すため使わない。
resolve_latest_tag() {
  local api="https://api.github.com/repos/$REPO/releases?per_page=30"
  local json tokens line tag draft
  local candidates=()
  if ! json=$(curl -fsSL --proto '=https' --proto-redir '=https' --connect-timeout 20 --max-time 60 \
      -H 'Accept: application/vnd.github+json' -H 'User-Agent: smcphub-installer' "$api" 2>/dev/null); then
    err "GitHub API からリリース一覧を取得できませんでした: $api"
    err "ネットワーク接続とリポジトリ ($REPO) が公開かどうかを確認してください。"
    return 1
  fi
  # 1 行の JSON でも整形済み JSON でも同じように tag_name と draft を順に取り出す
  tokens=$(printf '%s' "$json" | grep -oE '"tag_name"[[:space:]]*:[[:space:]]*"[^"]*"|"draft"[[:space:]]*:[[:space:]]*(true|false)' || true)
  tag=""
  draft=""
  while IFS= read -r line; do
    case "$line" in
      '"tag_name"'*)
        tag=$(printf '%s' "$line" | sed -E 's/^"tag_name"[[:space:]]*:[[:space:]]*"([^"]*)"$/\1/')
        ;;
      '"draft"'*)
        draft=$(printf '%s' "$line" | sed -E 's/^"draft"[[:space:]]*:[[:space:]]*(true|false)$/\1/')
        if [[ "$draft" == "false" && "$tag" == v*-Suzume.* ]]; then
          candidates+=("$tag")
        fi
        tag=""
        draft=""
        ;;
    esac
  done <<< "$tokens"
  if [[ ${#candidates[@]} -eq 0 ]]; then
    err "公開済みの Suzume リリース (v*-Suzume.*) が $REPO に見つかりませんでした: $api"
    return 1
  fi
  # API の並び順 (作成日順) ではなくバージョンとして最大のものを選ぶ。
  # 例: v0.3.0-Suzume.9 と v0.3.0-Suzume.10 が並んでいても 10 を返す (sort -V)。
  # -V が使えない sort では文字列順にフォールバックする。
  local sorted
  if ! sorted=$(printf '%s\n' "${candidates[@]}" | sort -V 2>/dev/null); then
    sorted=$(printf '%s\n' "${candidates[@]}" | sort)
  fi
  printf '%s\n' "$sorted" | tail -n 1
  return 0
}

# いま入っている版を /etc/smcphub/VERSION に控える (update が使う)
write_version_marker() {
  local ver="$1"
  [[ -n "$ver" ]] || ver="latest"
  install -d -m 755 "$ETC_DIR"
  printf '%s\n' "$ver" > "$ETC_DIR/.VERSION.new.$$"
  chmod 644 "$ETC_DIR/.VERSION.new.$$"
  mv -f "$ETC_DIR/.VERSION.new.$$" "$VERSION_FILE"
}

download_file() {  # download_file <url> <保存先>
  local url="$1" dest="$2" code
  if ! code=$(curl -sS -L --proto '=https' --proto-redir '=https' --retry 2 --retry-delay 2 --connect-timeout 20 --max-time 300 -o "$dest" -w '%{http_code}' "$url"); then
    rm -f "$dest"
    die "ダウンロードに失敗しました(通信できません): $url"
  fi
  if [[ "$code" == "200" ]]; then
    return 0
  fi
  rm -f "$dest"
  case "$code" in
    404)
      err "リリースのファイルが見つかりません (HTTP 404): $url"
      cat >&2 <<EOF
  確認してください:
    ・リポジトリ $REPO が公開 (Public) になっていますか?
      非公開 (Private) のままだと、認証なしでは Release からダウンロードできません。
    ・その Version ($VERSION) の Release が公開済みですか?
    ・別のリポジトリなら --repo owner/name を指定してください。
EOF
      ;;
    401|403)
      err "ダウンロードが拒否されました (HTTP $code): $url"
      cat >&2 <<EOF
  確認してください:
    ・リポジトリ $REPO が公開 (Public) のままか (非公開だと認証が必要です)。
    ・その Version ($VERSION) の Release が公開済みか。
EOF
      ;;
    *)
      err "ダウンロードに失敗しました (HTTP $code): $url"
      ;;
  esac
  exit 1
}

# リリースから SHA256SUMS.txt と署名を取ってきて署名を検証し、それからバイナリを
# 取ってきてハッシュを照合する。$1 = 保存先ディレクトリ
fetch_release_binaries() {
  local dest="$1" base sha name expected actual
  base=$(release_base)
  sha=$(sha_cmd)
  info "リリース $VERSION ($REPO) から取得します: $base"
  mkdir -p "$dest"

  # 1) ハッシュ一覧と署名を取得し、固定した公開鍵で署名を検証する (署名 → ハッシュの順)
  download_file "$base/SHA256SUMS.txt" "$dest/SHA256SUMS.txt"
  download_file "$base/SHA256SUMS.txt.sig" "$dest/SHA256SUMS.txt.sig"
  if ! verify_release_signature "$dest/SHA256SUMS.txt" "$dest/SHA256SUMS.txt.sig" "$RELEASE_PUBKEY_HEX"; then
    die "リリースの署名を確認できなかったため、ダウンロードしたファイルは使わず中止します。"
  fi
  ok "SHA256SUMS.txt の Ed25519 署名を確認しました"

  # 2) バイナリを取得し、署名済みのハッシュ一覧と照合する
  download_file "$base/smcphub" "$dest/smcphub"
  download_file "$base/shubctl" "$dest/shubctl"
  chmod 755 "$dest/smcphub" "$dest/shubctl"
  for name in smcphub shubctl; do
    expected=$(awk -v n="$name" '{f=$2; sub(/^\*/,"",f); if (f==n) {print $1; exit}}' "$dest/SHA256SUMS.txt")
    if [[ -z "$expected" ]]; then
      die "SHA256SUMS.txt に $name がありません (ハッシュ一覧に無いファイルは検証できないため中止します)。"
    fi
    if [[ ! "$expected" =~ ^[0-9a-fA-F]{64}$ ]]; then
      die "SHA256SUMS.txt の $name のハッシュ形式が不正です。リリースの内容を確認してください。"
    fi
    expected="${expected,,}"
    # shellcheck disable=SC2086
    actual=$($sha "$dest/$name" | awk '{print $1}')
    if [[ "$actual" != "$expected" ]]; then
      die "SHA-256 が一致しません: $name (期待値 $expected / 実際 $actual)。ダウンロードされたファイルを信用できないため中止します。"
    fi
    ok "$name の SHA-256 を確認しました ($actual)"
  done
}

# ---------- 設定ファイル ----------
toml_get() {  # toml_get <file> <key>
  local file="$1" key="$2"
  sed -n "s/^[[:space:]]*${key}[[:space:]]*=[[:space:]]*\"\([^\"]*\)\".*/\1/p" "$file" | head -n 1
}

write_config() {  # write_config <public_url> <web_client_url> <listen> <data_dir> <gemini_model>
  local public_url="$1" web_client_url="$2" listen="$3" data_dir="$4" gemini_model="$5"
  local tmp bak
  install -d -m 755 "$ETC_DIR"
  if [[ -f "$CONF_FILE" ]]; then
    bak="${CONF_FILE}.bak.$(date +%Y%m%d-%H%M%S)"
    cp -p "$CONF_FILE" "$bak"
    info "既存の設定をバックアップしました: $bak"
  fi
  tmp=$(mktemp "$ETC_DIR/.hub.toml.XXXXXX")
  cat > "$tmp" <<EOF
# MCP Hub 起動設定 (shub.sh が生成。変更したら: sudo systemctl restart smcphub)
listen = "$listen"
public_url = "$public_url"
data_dir = "$data_dir"
web_client_url = "$web_client_url"
gemini_model = "$gemini_model"
board_id = ""                                # 空なら初回起動時に自動生成
# Gemini APIキーは /etc/smcphub/env の GEMINI_API_KEY で渡す(ここに書かない)
EOF
  chmod 644 "$tmp"
  mv -f "$tmp" "$CONF_FILE"
  ok "設定を書きました: $CONF_FILE"
}

write_env() {  # write_env <gemini_api_key or "">
  local key="$1" tmp
  install -d -m 755 "$ETC_DIR"
  if [[ -z "$key" ]]; then
    if [[ -f "$ENV_FILE" ]]; then
      chmod 600 "$ENV_FILE"
      if grep -q '^GEMINI_API_KEY=.' "$ENV_FILE"; then
        info "GEMINI_API_KEY は空欄なので、いまの値をそのまま使います"
      fi
    else
      tmp=$(mktemp "$ETC_DIR/.env.XXXXXX")
      chmod 600 "$tmp"
      : > "$tmp"
      mv -f "$tmp" "$ENV_FILE"
    fi
    return 0
  fi
  tmp=$(mktemp "$ETC_DIR/.env.XXXXXX")
  chmod 600 "$tmp"
  printf 'GEMINI_API_KEY=%s\n' "$key" > "$tmp"
  mv -f "$tmp" "$ENV_FILE"
  chmod 600 "$ENV_FILE"
  ok "GEMINI_API_KEY を $ENV_FILE に保存しました (権限 600)"
}

write_unit() {
  local tmp
  tmp=$(mktemp)
  cat > "$tmp" <<'UNIT'
[Unit]
Description=MCP Hub
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/usr/local/bin/smcphub -config /etc/smcphub/hub.toml
EnvironmentFile=-/etc/smcphub/env
User=smcphub
StateDirectory=smcphub
StateDirectoryMode=0700
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
Restart=always

[Install]
WantedBy=multi-user.target
UNIT
  install -m 644 "$tmp" "$UNIT_FILE"
  rm -f "$tmp"
  ok "systemd ユニットを書きました: $UNIT_FILE"
}

# ---------- ユーザー・データ ----------
ensure_user() {
  if id -u "$SERVICE_USER" >/dev/null 2>&1; then
    return 0
  fi
  if command -v useradd >/dev/null 2>&1; then
    local nologin="/usr/sbin/nologin"
    if ! command -v nologin >/dev/null 2>&1; then
      nologin="/sbin/nologin"
    fi
    if useradd --system --no-create-home --shell "$nologin" "$SERVICE_USER" 2>/dev/null \
      || useradd --system --no-create-home "$SERVICE_USER" 2>/dev/null; then
      ok "システムユーザー $SERVICE_USER を作成しました"
      return 0
    fi
    warn "useradd で $SERVICE_USER を作れませんでした。既存の同名ユーザーがあるか確認してください"
    return 0
  fi
  warn "useradd が見つかりません。$SERVICE_USER ユーザーを用意できないため、サービスが起動しない場合があります"
}

ensure_data_dir() {
  local dir="$1"
  mkdir -p "$dir"
  if id -u "$SERVICE_USER" >/dev/null 2>&1; then
    chown -R "$SERVICE_USER:$SERVICE_USER" "$dir" 2>/dev/null || true
  fi
  chmod 700 "$dir" 2>/dev/null || true
}

run_as_service_user() {
  if command -v runuser >/dev/null 2>&1; then
    runuser -u "$SERVICE_USER" -- "$@"
  elif command -v sudo >/dev/null 2>&1; then
    sudo -u "$SERVICE_USER" -- "$@"
  else
    su -s /bin/sh -c "$(printf '%q ' "$@")" "$SERVICE_USER"
  fi
}

systemd_available() {
  command -v systemctl >/dev/null 2>&1 && [[ -d /run/systemd/system ]]
}

start_service() {
  if ! systemd_available; then
    warn "systemd が見つからない環境のため、サービスの自動起動はスキップしました。手動で 'smcphub -config $CONF_FILE' を起動してください。"
    return 0
  fi
  systemctl daemon-reload || true
  systemctl enable smcphub >/dev/null 2>&1 || true
  systemctl restart smcphub || true
  local _
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    if systemctl is-active --quiet smcphub; then
      ok "smcphub サービスは起動しています (systemctl is-active: active)"
      return 0
    fi
    sleep 1
  done
  err "smcphub サービスが起動しませんでした。ログを確認してください: journalctl -u smcphub -n 50 --no-pager"
  systemctl status smcphub --no-pager -l 2>&1 | head -n 15 || true
  return 1
}

# サービスを止めて、止まったことを確認する (systemd が無い環境では何もせず成功)
stop_service() {
  if ! systemd_available; then
    return 0
  fi
  systemctl stop smcphub >/dev/null 2>&1 || true
  local _
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    if ! systemctl is-active --quiet smcphub; then
      ok "smcphub サービスを停止しました"
      return 0
    fi
    sleep 1
  done
  err "smcphub サービスを停止できませんでした (まだ動いています)。"
  return 1
}

# ---------- 端末の登録案内 (英数字 8 文字コード) ----------
print_register_guide() {  # print_register_guide <public_url>
  local public_url="$1"
  cat <<EOF

  ${C_BOLD}== 端末の登録（英数字 8 文字コード） ==${C_RESET}
    1) 登録する端末で、WebUI の「登録」を押すか、次のコマンドを実行します:
           shubctl pair $public_url 端末名
       端末の画面に英数字 8 文字のコード（例: ABCD-2345 / 10分間有効・1回限り）が表示されます。
    2) このサーバーで次のコマンドを実行して承認します:
           sudo -u $SERVICE_USER smcphub -config $CONF_FILE pair XXXX-XXXX
       2台目以降は、既存の WebUI か「shubctl approve XXXX-XXXX」でも承認できます。
EOF
}

# ---------- インストール ----------
do_install() {
  if is_installed && [[ "$FORCE" -eq 0 ]]; then
    die "MCP Hub はもう入っています。更新は \`sudo bash supdate.sh\`、削除は \`sudo bash sremove.sh\` です。"
  fi

  echo
  echo "${C_BOLD}== MCP Hub セットアップ ==${C_RESET}"
  echo
  info "このスクリプトは MCP Hub (smcphub / shubctl) をこのサーバーにインストールして起動します。"
  info "まずリリースを取得して署名・SHA-256 を確認し、そのあと設定を 6 項目聞きます。"
  info "質問が出たら、回答を入力して Enter キーを押してください (Enter だけ押すと [ ] の中の既定値になります)。"

  local stamp
  stamp=$(date +%Y%m%d-%H%M%S)
  TMP_ROOT=$(mktemp -d "/tmp/smcphub-install-$stamp.XXXXXX")

  if [[ -z "$VERSION" || "$VERSION" == "latest" ]]; then
    info "最新の Suzume リリースを確認しています: https://api.github.com/repos/$REPO/releases?per_page=30"
    if ! VERSION=$(resolve_latest_tag); then
      die "最新の Suzume リリース (v*-Suzume.*) のタグを確認できませんでした。ネットワーク接続とリポジトリ($REPO)が公開かどうかを確認してください。"
    fi
  fi

  fetch_release_binaries "$TMP_ROOT"

  echo
  info "設定を決めます (6 項目。各質問は Enter だけ押すと [ ] の中の既定値になります)"
  local public_url web_client_url listen data_dir gemini_model api_key
  info "[1/6] Hub の公開URL (例: https://mcp.example.com)"
  public_url=$(prompt_public_url)
  info "[2/6] Web クライアントの URL (OAuth の許可画面と CORS で使います。WebUI を使うまで不要)"
  web_client_url=$(prompt_web_client_url "$public_url")
  info "[3/6] Hub の待受アドレス (127.0.0.1 などのループバックのみ)"
  listen=$(prompt_listen "$DEFAULT_LISTEN")
  info "[4/6] データ置き場 (SQLite と共有ファイル)"
  data_dir=$(prompt_data_dir "$DEFAULT_DATA_DIR")
  info "[5/6] 外部AI(Gemini)の既定モデル"
  gemini_model=$(prompt_gemini_model "$DEFAULT_GEMINI_MODEL")
  info "[6/6] Gemini API キー (外部AIを使う場合だけ。空欄なら設定しません)"
  api_key=$(prompt_api_key)
  info "設定の入力が終わりました。次にバイナリを配置してサービスを起動します。"

  echo
  info "バイナリを配置します"
  ensure_user
  install -d -m 755 "$BIN_DIR"
  install -m 755 "$TMP_ROOT/smcphub" "$BIN_DIR/smcphub"
  install -m 755 "$TMP_ROOT/shubctl" "$BIN_DIR/shubctl"
  ok "$BIN_DIR/smcphub と $BIN_DIR/shubctl を配置しました"

  install -d -m 755 "$ETC_DIR"
  write_config "$public_url" "$web_client_url" "$listen" "$data_dir" "$gemini_model"
  write_env "$api_key"
  ensure_data_dir "$data_dir"
  write_unit
  start_service || die "サービスの起動に失敗しました。設定とログを確認してください。"

  local installed_version="$VERSION"
  write_version_marker "$installed_version"

  echo
  cat <<EOF
${C_BOLD}== インストール完了 ==${C_RESET}
  設定ファイル : $CONF_FILE
  環境変数     : $ENV_FILE (GEMINI_API_KEY / 権限 600)
  データ       : $data_dir
  公開 URL     : $public_url
  待受         : $listen
  版           : $installed_version
  サービス     : systemctl status smcphub
EOF

  print_register_guide "$public_url"

  cat <<EOF

  役立つコマンド:
      sudo bash supdate.sh      # 更新
      sudo bash sremove.sh      # 削除 (設定とデータも消すなら --purge)
      sudo bash shub.sh         # 緊急修復・レスキューメニュー
      sudo bash shub.sh status  # 状態表示 (キーは非表示)
EOF
}

# ---------- 設定の変更 ----------
do_configure() {
  if [[ ! -f "$CONF_FILE" ]]; then
    die "$CONF_FILE がありません。先に 'sudo bash shub.sh install' を実行してください。"
  fi
  echo
  echo "${C_BOLD}== MCP Hub 設定の変更 ==${C_RESET}"
  info "いまの設定を表示するので、変更したい項目に入力してください。Enter だけ押すと [ ] の中 (いまの値) のままになります。"
  local cur_public cur_web cur_listen cur_data cur_model
  cur_public=$(toml_get "$CONF_FILE" public_url)
  cur_web=$(toml_get "$CONF_FILE" web_client_url)
  cur_listen=$(toml_get "$CONF_FILE" listen)
  cur_data=$(toml_get "$CONF_FILE" data_dir)
  cur_model=$(toml_get "$CONF_FILE" gemini_model)
  [[ -n "$cur_listen" ]] || cur_listen="$DEFAULT_LISTEN"
  [[ -n "$cur_data" ]] || cur_data="$DEFAULT_DATA_DIR"
  [[ -n "$cur_model" ]] || cur_model="$DEFAULT_GEMINI_MODEL"

  DEFAULT_PUBLIC_URL="$cur_public"
  local public_url web_client_url listen data_dir gemini_model api_key web_default
  info "[1/6] Hub の公開URL"
  public_url=$(prompt_public_url)
  web_default="$cur_web"
  if [[ -z "$web_default" || "$web_default" == "$cur_public" || "$web_default" == "${cur_public%/}" ]]; then
    web_default="$public_url"
  fi
  info "[2/6] Web クライアントの URL"
  web_client_url=$(prompt_web_client_url "$web_default")
  info "[3/6] Hub の待受アドレス"
  listen=$(prompt_listen "$cur_listen")
  info "[4/6] データ置き場"
  data_dir=$(prompt_data_dir "$cur_data")
  info "[5/6] 外部AI(Gemini)の既定モデル"
  gemini_model=$(prompt_gemini_model "$cur_model")
  info "[6/6] Gemini API キー (空欄なら既存を保持)"
  api_key=$(prompt_api_key)

  if [[ "$public_url" == "$cur_public" && "$web_client_url" == "$cur_web" && \
        "$listen" == "$cur_listen" && "$data_dir" == "$cur_data" && \
        "$gemini_model" == "$cur_model" && -z "$api_key" ]]; then
    info "変更はありません。設定はそのままです。"
    return 0
  fi

  info "続行するには y を入力して Enter、中止するには n を入力して Enter を押してください。"
  if ! confirm "この内容で設定を書き換えて smcphub を再起動しますか?" y; then
    info "中止しました (変更していません)。"
    return 0
  fi

  write_config "$public_url" "$web_client_url" "$listen" "$data_dir" "$gemini_model"
  write_env "$api_key"
  ensure_data_dir "$data_dir"
  start_service || die "再起動に失敗しました。ログ: journalctl -u smcphub -n 50 --no-pager"
  echo
  ok "設定を反映しました。公開 URL: $public_url"
}

# ---------- 更新前のバックアップと復元 ----------
# data_dir は設定ファイル (/etc/smcphub/hub.toml) から読む (無ければ既定値)
config_data_dir() {
  local dd=""
  if [[ -f "$CONF_FILE" ]]; then
    dd=$(toml_get "$CONF_FILE" data_dir)
  fi
  if [[ -z "$dd" ]]; then
    dd="$DEFAULT_DATA_DIR"
  fi
  printf '%s' "$dd"
}

# 更新で入れ替えるファイルの種類 (バックアップ先のファイル名 = この名前)
# mcphub.db* は v0.3.0-Suzume.1 までの旧 DB 名。.2 への更新で smcphub.db へ移す前にここで退避し、
# 起動に失敗したときは旧名のまま戻せるようにする (サービス停止中にだけ見る)。
UPDATE_BACKUP_KEYS=(smcphub shubctl smcphub.db smcphub.db-wal smcphub.db-shm mcphub.db mcphub.db-wal mcphub.db-shm hub.toml env)

# バックアップ名 (キー) から実際のパスを返す。$1=キー $2=data_dir
update_target_path() {
  case "$1" in
    smcphub|shubctl)                         printf '%s/%s' "$BIN_DIR" "$1" ;;
    smcphub.db|smcphub.db-wal|smcphub.db-shm|mcphub.db|mcphub.db-wal|mcphub.db-shm) printf '%s/%s' "$2" "$1" ;;
    hub.toml)                              printf '%s' "$CONF_FILE" ;;
    env)                                   printf '%s' "$ENV_FILE" ;;
    *) return 1 ;;
  esac
}

# v0.3.0-Suzume.1 は DB を data_dir/mcphub.db に作っていた (.2 から smcphub.db)。
# 更新でサービスを止めている間に限り、旧名があって新名が無いときだけ smcphub.db へ移す。
# 権限は 600・所有者はサービスユーザーに揃える (同じフォルダの中なので mv で中身はそのまま)。
# 見るのは $1 (data_dir) の中だけ。移したときは info を出して 0、不要なときも 0、失敗は 1。
migrate_legacy_db_name() {
  local data_dir="$1" old new ext src dst moved=0
  old="$data_dir/mcphub.db"
  new="$data_dir/smcphub.db"
  if [[ ! -f "$old" ]]; then
    return 0
  fi
  if [[ -e "$new" ]]; then
    warn "旧 DB ($old) と新しい DB ($new) の両方があるため、旧 DB は移しません (使うのは smcphub.db)。"
    return 0
  fi
  for ext in "" "-wal" "-shm"; do
    src="$old$ext"
    dst="$new$ext"
    [[ -f "$src" ]] || continue
    if [[ -e "$dst" ]]; then
      err "移行先にファイルが既にあります: $dst"
      return 1
    fi
    if ! mv -f "$src" "$dst"; then
      err "旧 DB を移せませんでした: $src -> $dst"
      return 1
    fi
    chmod 600 "$dst" 2>/dev/null || true
    if [[ -n "${SERVICE_USER:-}" ]]; then
      chown "$SERVICE_USER:$SERVICE_USER" "$dst" 2>/dev/null || true
    fi
    moved=1
  done
  if [[ "$moved" -eq 1 ]]; then
    info "旧 DB 名 (mcphub.db) を smcphub.db へ自動移行しました"
  fi
  return 0
}

# 更新前の状態 (バイナリ・DB (-wal/-shm 含む)・設定・env) を $1 に退避する。$2=data_dir。
# バックアップ先 (/var/backups/smcphub/<日時>) は root のみ読める 700。
# 1つでも失敗したら 1 を返す (呼び出し側は何も入れ替えずにサービスを再開して exit 1)。
# 成功時の実際のバックアップ先は LAST_BACKUP_DIR に入る。
backup_update_state() {
  local bdir="$1" data_dir="$2" k src st uid gid mode
  if ! mkdir -p "$BACKUP_ROOT" 2>/dev/null; then
    err "バックアップ先を作れません: $BACKUP_ROOT"
    return 1
  fi
  chmod 700 "$BACKUP_ROOT" 2>/dev/null || { err "バックアップ先の権限を 700 にできません: $BACKUP_ROOT"; return 1; }
  if [[ -e "$bdir" ]]; then
    bdir="${bdir}.$$"
  fi
  if ! mkdir -m 700 "$bdir" 2>/dev/null; then
    err "バックアップ用のディレクトリを作れません: $bdir"
    return 1
  fi
  chmod 700 "$bdir" 2>/dev/null || { err "バックアップ用のディレクトリの権限を 700 にできません: $bdir"; return 1; }
  if ! : > "$bdir/backup.meta"; then
    err "バックアップの情報を書けません: $bdir/backup.meta"
    return 1
  fi
  chmod 600 "$bdir/backup.meta" 2>/dev/null || true
  for k in "${UPDATE_BACKUP_KEYS[@]}"; do
    src=$(update_target_path "$k" "$data_dir") || { err "バックアップ対象のパスが不正です: $k"; return 1; }
    if [[ -f "$src" ]]; then
      if ! cp -p "$src" "$bdir/$k"; then
        err "バックアップに失敗しました: $src -> $bdir/$k"
        return 1
      fi
      if ! st=$(stat -c '%u %g %a' "$src" 2>/dev/null); then
        err "所有者・権限を読めません: $src"
        return 1
      fi
      uid=${st%% *}; st=${st#* }
      gid=${st%% *}; mode=${st##* }
      if ! printf '%s|1|%s|%s|%s\n' "$k" "$uid" "$gid" "$mode" >> "$bdir/backup.meta"; then
        err "バックアップの情報を書けません: $bdir/backup.meta"
        return 1
      fi
    else
      if ! printf '%s|0|-|-|-\n' "$k" >> "$bdir/backup.meta"; then
        err "バックアップの情報を書けません: $bdir/backup.meta"
        return 1
      fi
    fi
  done
  LAST_BACKUP_DIR="$bdir"
  return 0
}

# backup_update_state で退避した内容に戻す。$1=バックアップ先 $2=data_dir
# ファイルごとに元の所有者と権限も戻す。もともと無かったファイルは消す。
restore_update_state() {
  local bdir="$1" data_dir="$2" k exists uid gid mode src rc=0
  if [[ ! -f "$bdir/backup.meta" ]]; then
    err "バックアップの情報がありません: $bdir/backup.meta"
    return 1
  fi
  while IFS='|' read -r k exists uid gid mode; do
    [[ -n "$k" ]] || continue
    src=$(update_target_path "$k" "$data_dir") || { rc=1; continue; }
    if [[ "$exists" == "1" ]]; then
      if [[ ! -f "$bdir/$k" ]]; then
        err "バックアップに $k がありません: $bdir"
        rc=1
        continue
      fi
      if cp -p "$bdir/$k" "$src.smcphub-restore.$$" && mv -f "$src.smcphub-restore.$$" "$src"; then
        chown "$uid:$gid" "$src" 2>/dev/null || true
        chmod "$mode" "$src" 2>/dev/null || true
      else
        rm -f "$src.smcphub-restore.$$"
        err "復元に失敗しました: $src"
        rc=1
      fi
    else
      if ! rm -f "$src"; then
        err "もともと無かったファイルを消せません: $src"
        rc=1
      fi
    fi
  done < "$bdir/backup.meta"
  return "$rc"
}

# ---------- 更新 ----------
do_update() {
  if ! is_installed; then
    die "まだ入っていません。導入は \`sudo bash sinstall.sh\` です。"
  fi

  local cur
  cur=$(read_version_file)

  if [[ -z "$VERSION" || "$VERSION" == "latest" ]]; then
    info "最新の Suzume リリースを確認しています: https://api.github.com/repos/$REPO/releases?per_page=30"
    if ! VERSION=$(resolve_latest_tag); then
      die "最新の Suzume リリース (v*-Suzume.*) のタグを確認できませんでした。ネットワーク接続とリポジトリ($REPO)が公開かどうかを確認してください。"
    fi
  fi

  echo
  echo "${C_BOLD}== MCP Hub の更新確認 ==${C_RESET}"
  echo "  いまの版 : ${cur:-未記録}"
  echo "  入れ先   : $VERSION ($REPO)"

  if [[ "$CHECK_ONLY" -eq 1 ]]; then
    if [[ -n "$cur" && "$cur" == "$VERSION" ]]; then
      ok "すでに最新です ($cur)"
    else
      info "更新があります: ${cur:-未記録} -> $VERSION"
    fi
    return 0
  fi

  if [[ -n "$cur" && "$cur" == "$VERSION" && "$FORCE" -eq 0 ]]; then
    ok "すでに最新です ($cur)。入れ直すには --force を付けてください。"
    return 0
  fi

  if [[ ! -x "$BIN_DIR/smcphub" ]]; then
    die "$BIN_DIR/smcphub がありません。導入は \`sudo bash sinstall.sh\` です。"
  fi

  info "このスクリプトは MCP Hub を $VERSION に更新して smcphub サービスを再起動します。"
  info "更新の前に、いまのバイナリ・DB・設定をバックアップします (起動に失敗したら自動で元に戻します)。"
  info "続行するには y を入力して Enter、中止するには n を入力して Enter を押してください。"
  if ! confirm "いまの版 (${cur:-未記録}) を $VERSION に更新して smcphub を再起動しますか?" y; then
    info "中止しました (何も変更していません)。"
    return 0
  fi

  # ---- 取得と署名・SHA-256 照合 ----
  TMP_ROOT=$(mktemp -d "/tmp/smcphub-update.XXXXXX")
  fetch_release_binaries "$TMP_ROOT"

  # ---- データ置き場を設定ファイルから読む ----
  local data_dir
  data_dir=$(config_data_dir)
  if ! valid_data_dir "$data_dir"; then
    die "設定ファイルの data_dir が不正です: $data_dir ($CONF_FILE)"
  fi

  # ---- サービスを止めて、止まったことを確認してから退避する (#54) ----
  info "サービスを停止してから、バイナリ・DB・設定をバックアップします"
  if ! stop_service; then
    die "サービスが止まったことを確認できなかったため、何も入れ替えずに中止しました。"
  fi

  local stamp backup_dir
  stamp=$(date +%Y%m%d-%H%M%S)
  backup_dir="$BACKUP_ROOT/$stamp"
  if ! backup_update_state "$backup_dir" "$data_dir"; then
    err "バックアップに失敗しました。ファイルは何も入れ替えていません。"
    if start_service; then
      warn "元のサービスを再開しました。"
    else
      warn "サービスの再開に失敗しました。ログ: journalctl -u smcphub -n 50 --no-pager"
    fi
    die "更新を中止しました (バックアップ失敗)。"
  fi
  backup_dir="$LAST_BACKUP_DIR"
  ok "今のバイナリ・DB・設定をバックアップしました: $backup_dir"

  # ---- 旧 DB 名 (v0.3.0-Suzume.1 の mcphub.db) を smcphub.db へ移す ----
  # サービス停止中・新バイナリを起動する前に、data_dir の中だけを見て移す。
  if ! migrate_legacy_db_name "$data_dir"; then
    err "旧 DB 名 (mcphub.db) から smcphub.db への移行に失敗しました。"
    stop_service || true
    if restore_update_state "$backup_dir" "$data_dir" && start_service; then
      die "更新を中止し、元の DB とサービスに戻しました。バックアップ: $backup_dir"
    fi
    die "移行に失敗し、元に戻せませんでした。バックアップ: $backup_dir"
  fi

  # ---- バイナリを入れ替える ----
  local replace_ok=1 name
  for name in smcphub shubctl; do
    if install -m 755 "$TMP_ROOT/$name" "$BIN_DIR/.$name.new" && mv -f "$BIN_DIR/.$name.new" "$BIN_DIR/$name"; then
      ok "$BIN_DIR/$name を入れ替えました"
    else
      err "バイナリの入れ替えに失敗しました: $name"
      replace_ok=0
      break
    fi
  done
  if [[ "$replace_ok" -ne 1 ]]; then
    rm -f "$BIN_DIR/.smcphub.new" "$BIN_DIR/.shubctl.new"
    stop_service || true
    if restore_update_state "$backup_dir" "$data_dir" && start_service; then
      die "更新に失敗したため、元のバイナリとデータに戻しました。バックアップ: $backup_dir"
    fi
    die "元に戻しましたが、サービスが起動しません。バックアップ: $backup_dir / ログ: journalctl -u smcphub -n 80 --no-pager"
  fi

  if systemd_available; then
    write_unit
  fi

  if start_service; then
    write_version_marker "$VERSION"
    echo
    ok "更新が完了しました: ${cur:-未記録} -> $VERSION"
    echo "  バックアップ (前のバイナリ・DB・設定): $backup_dir"
    echo "  戻す手順: README の「更新のバックアップと復元」"
    return 0
  fi

  # ---- 起動しなかったら、サービスを止めてバイナリと DB・設定を元に戻す ----
  warn "起動しなかったため、サービスを止めて前のバイナリとデータに戻します..."
  stop_service || true
  if restore_update_state "$backup_dir" "$data_dir" && start_service; then
    die "更新に失敗したため、前の版 (${cur:-未記録}) のバイナリと元の DB・設定に戻しました。バックアップ: $backup_dir"
  fi
  die "元に戻しましたが、サービスが起動しません。バックアップ: $backup_dir / ログ: journalctl -u smcphub -n 80 --no-pager"
}

# ---------- 状態 ----------
do_status() {
  echo
  echo "${C_BOLD}== MCP Hub の状態 ==${C_RESET}"
  if ! is_installed; then
    echo "  状態 : 未インストール ($BIN_DIR/smcphub も $CONF_FILE もありません)"
    echo "  入れるには: sudo bash shub.sh install"
    return 0
  fi
  echo "  版     : $(read_version_file || true)"
  if systemd_available; then
    local state
    state=$(systemctl is-active smcphub 2>/dev/null || true)
    echo "  サービス : ${state:-unknown}"
    systemctl status smcphub --no-pager -l 2>&1 | head -n 12 || true
  else
    echo "  サービス : systemd が見つかりません"
  fi
  echo
  if [[ -f "$CONF_FILE" ]]; then
    echo "設定 ($CONF_FILE):"
    local k v
    for k in public_url web_client_url listen data_dir gemini_model; do
      v=$(toml_get "$CONF_FILE" "$k")
      echo "  $k = $v"
    done
    if [[ -f "$ENV_FILE" ]] && grep -q '^GEMINI_API_KEY=.' "$ENV_FILE"; then
      echo "  GEMINI_API_KEY = (設定済み / $ENV_FILE)"
    else
      echo "  GEMINI_API_KEY = (未設定)"
    fi
    local listen port
    listen=$(toml_get "$CONF_FILE" listen)
    port="${listen##*:}"
    echo
    echo "待受ポート $port の確認:"
    if command -v ss >/dev/null 2>&1; then
      ss -ltn 2>/dev/null | awk -v p=":$port" 'NR==1 || index($4, p) {print "  " $0}' || true
    else
      echo "  (ss コマンドがありません)"
    fi
  else
    echo "設定ファイルがありません: $CONF_FILE"
  fi
  echo
  echo "バイナリ:"
  local b
  for b in "$BIN_DIR/smcphub" "$BIN_DIR/shubctl"; do
    if [[ -x "$b" ]]; then
      echo "  $b (あり)"
    else
      echo "  $b (なし)"
    fi
  done
  if [[ -f "$VERSION_FILE" ]]; then
    local ver
    ver=$(read_version_file || true)
    if [[ -n "$ver" ]]; then
      echo
      echo "版 (VERSION): $ver"
    fi
  fi
}

# ---------- アンインストール ----------
do_uninstall() {
  echo
  echo "${C_BOLD}== MCP Hub アンインストール ==${C_RESET}"
  if ! is_installed; then
    info "まだ入っていません。導入は \`sudo bash sinstall.sh\` です。"
    return 0
  fi
  info "このスクリプトは smcphub のサービス・systemd ユニット・バイナリ (smcphub / shubctl) を削除します。"
  info "設定とデータは残します。消すかどうかは、このあと質問します (y を入力して Enter で消す / Enter だけなら残す)。"
  local data_dir="/var/lib/smcphub"
  if [[ -f "$CONF_FILE" ]]; then
    local cur
    cur=$(toml_get "$CONF_FILE" data_dir)
    if [[ -n "$cur" ]]; then
      data_dir="$cur"
    fi
  fi

  if systemd_available; then
    systemctl disable --now smcphub >/dev/null 2>&1 || true
    systemctl stop smcphub >/dev/null 2>&1 || true
    ok "smcphub サービスを停止しました"
  fi
  if [[ -f "$UNIT_FILE" ]]; then
    rm -f "$UNIT_FILE"
    if systemd_available; then
      systemctl daemon-reload || true
    fi
    ok "systemd ユニットを削除しました: $UNIT_FILE"
  fi
  local b
  for b in "$BIN_DIR/smcphub" "$BIN_DIR/shubctl"; do
    if [[ -f "$b" ]]; then
      rm -f "$b"
      ok "削除しました: $b"
    fi
  done

  local purge="$PURGE"
  if [[ "$purge" -eq 0 && "$NON_INTERACTIVE" -eq 0 && "$INTERACTIVE" -eq 1 && "$ASSUME_YES" -eq 0 ]]; then
    echo
    warn "設定 ($ETC_DIR) とデータ ($data_dir) はまだ残っています。"
    info "設定とデータも削除するなら y を入力して Enter、残すなら Enter だけ押してください (元に戻せません)。"
    if confirm "設定とデータ(smcphub の DB・トークン・共有ファイル)も削除しますか? 元に戻せません" n; then
      purge=1
    fi
  fi

  if [[ "$purge" -eq 1 ]]; then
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
    echo "  消す場合は: sudo bash sremove.sh --purge"
  fi
  echo
  ok "アンインストールが完了しました。"
}

# ---------- 緊急修復・レスキュー ----------
do_diagnose() {
  echo
  echo "${C_BOLD}== 状態診断 ==${C_RESET}"
  do_status
  echo
  echo "権限・所有者のチェック:"
  local p owner
  for p in "$BIN_DIR/smcphub" "$BIN_DIR/shubctl" "$CONF_FILE" "$ENV_FILE" "$UNIT_FILE" "$VERSION_FILE"; do
    if [[ -e "$p" ]]; then
      owner=$(stat -c '%U:%G %a' "$p" 2>/dev/null || true)
      echo "  $p : ${owner:-不明}"
    else
      echo "  $p : ありません"
    fi
  done
  local dd
  dd=$(toml_get "$CONF_FILE" data_dir 2>/dev/null || true)
  [[ -n "$dd" ]] || dd="$DEFAULT_DATA_DIR"
  if [[ -e "$dd" ]]; then
    owner=$(stat -c '%U:%G %a' "$dd" 2>/dev/null || true)
    echo "  $dd : ${owner:-不明}"
  else
    echo "  $dd : ありません"
  fi
  echo
  echo "直すには: メニューの 4) 権限・所有者の修復 / 6) systemd ユニット再生成"
}

do_restart_service() {
  echo
  echo "${C_BOLD}== サービス再起動 ==${C_RESET}"
  if ! is_installed; then
    info "まだ入っていません。導入は \`sudo bash sinstall.sh\` です。"
    return 0
  fi
  if ! systemd_available; then
    warn "systemd が見つかりません。手動で起動してください: smcphub -config $CONF_FILE"
    return 1
  fi
  start_service
}

# いちばん新しいバックアップ (/var/backups/smcphub/<日時>) のパスを返す
latest_backup_dir() {
  local d=""
  if [[ -d "$BACKUP_ROOT" ]]; then
    d=$(find "$BACKUP_ROOT" -mindepth 1 -maxdepth 1 -type d 2>/dev/null | sort -r | head -n 1 || true)
  fi
  [[ -n "$d" ]] || return 1
  printf '%s' "$d"
}

do_redeploy_binaries() {
  echo
  echo "${C_BOLD}== バイナリ再配置 ==${C_RESET}"
  if ! is_installed; then
    info "まだ入っていません。導入は \`sudo bash sinstall.sh\` です。"
    return 0
  fi
  local choice=""
  choice=$(ask "どこから戻しますか? 1=最新リリースから取り直す 2=バックアップから戻す" "1")
  case "$choice" in
    2)
      local bdir name
      if ! bdir=$(latest_backup_dir); then
        warn "バックアップがありません: $BACKUP_ROOT"
        return 1
      fi
      info "バックアップから戻します: $bdir"
      for name in smcphub shubctl; do
        if [[ -f "$bdir/$name" ]]; then
          install -m 755 "$bdir/$name" "$BIN_DIR/.$name.new"
          mv -f "$BIN_DIR/.$name.new" "$BIN_DIR/$name"
          ok "$BIN_DIR/$name を戻しました"
        else
          warn "バックアップに $name がありません: $bdir"
        fi
      done
      if start_service; then
        ok "バックアップのバイナリで起動しました ($bdir)。VERSION は変更していません。"
        return 0
      fi
      err "戻したバイナリで起動しませんでした。ログ: journalctl -u smcphub -n 80 --no-pager"
      return 1
      ;;
    *)
      # 最新リリースから取り直す (do_update の --force と同じ流れ)
      local saved_force="$FORCE" rc=0
      FORCE=1
      do_update || rc=$?
      FORCE="$saved_force"
      return "$rc"
      ;;
  esac
}

do_fix_permissions() {
  echo
  echo "${C_BOLD}== 権限・所有者の修復 ==${C_RESET}"
  if ! is_installed; then
    info "まだ入っていません。導入は \`sudo bash sinstall.sh\` です。"
    return 0
  fi
  ensure_user
  install -d -m 755 "$ETC_DIR"
  chown root:root "$ETC_DIR" 2>/dev/null || true
  chmod 755 "$ETC_DIR" 2>/dev/null || true
  local f
  for f in "$CONF_FILE" "$VERSION_FILE"; do
    if [[ -f "$f" ]]; then
      chown root:root "$f" 2>/dev/null || true
      chmod 644 "$f" 2>/dev/null || true
      ok "直しました: $f (root:root 644)"
    fi
  done
  if [[ -f "$ENV_FILE" ]]; then
    chown root:root "$ENV_FILE" 2>/dev/null || true
    chmod 600 "$ENV_FILE" 2>/dev/null || true
    ok "直しました: $ENV_FILE (root:root 600)"
  fi
  if [[ -f "$UNIT_FILE" ]]; then
    chown root:root "$UNIT_FILE" 2>/dev/null || true
    chmod 644 "$UNIT_FILE" 2>/dev/null || true
    ok "直しました: $UNIT_FILE (root:root 644)"
  fi
  local b
  for b in "$BIN_DIR/smcphub" "$BIN_DIR/shubctl"; do
    if [[ -f "$b" ]]; then
      chown root:root "$b" 2>/dev/null || true
      chmod 755 "$b" 2>/dev/null || true
      ok "直しました: $b (root:root 755)"
    fi
  done
  local dd
  dd=$(toml_get "$CONF_FILE" data_dir 2>/dev/null || true)
  [[ -n "$dd" ]] || dd="$DEFAULT_DATA_DIR"
  if valid_data_dir "$dd"; then
    ensure_data_dir "$dd"
    ok "直しました: $dd ($SERVICE_USER:$SERVICE_USER 700)"
  else
    warn "データ置き場のパスが不正なので触りませんでした: $dd"
  fi
  echo
  info "権限を直したあと、サービスを再起動するときはメニューの 2) を選んでください。"
}

do_regen_unit() {
  echo
  echo "${C_BOLD}== systemd ユニット再生成 ==${C_RESET}"
  write_unit
  if systemd_available; then
    systemctl daemon-reload || true
    systemctl enable smcphub >/dev/null 2>&1 || true
    ok "systemd に反映しました (変更を反映するにはメニューの 2) サービス再起動)"
  else
    warn "systemd が見つからないため反映はスキップしました"
  fi
}

# ---------- メニュー (導入済みのとき) ----------
show_overview() {
  local ver service_state
  ver=$(read_version_file)
  echo
  echo "${C_BOLD}== MCP Hub 緊急修復・レスキューメニュー ==${C_RESET}"
  echo "  いまの版 : ${ver:-未記録}"
  if [[ -n "$VERSION" && "$VERSION" != "latest" ]]; then
    echo "  指定の版 : $VERSION"
  fi
  echo "  設定     : $CONF_FILE"
  echo "  バイナリ : $BIN_DIR/smcphub"
  if systemd_available; then
    service_state=$(systemctl is-active smcphub 2>/dev/null || true)
    echo "  サービス : ${service_state:-unknown}"
  fi
}

run_menu() {
  show_overview
  if [[ "$NON_INTERACTIVE" -eq 1 || "$INTERACTIVE" -eq 0 ]]; then
    info "非対話モードのため何もせずに終了します。"
    echo "  状態診断: sudo bash shub.sh status / 更新: sudo bash supdate.sh / 削除: sudo bash sremove.sh"
    return 0
  fi
  while true; do
    echo
    echo "  やることを番号で選んでください:"
    echo "    1) 状態診断（設定・サービス・権限・所有者のチェック）"
    echo "    2) サービス再起動"
    echo "    3) バイナリ再配置（最新リリースから取り直す / バックアップから戻す）"
    echo "    4) 権限・所有者の修復（/etc/smcphub, データ置き場, /usr/local/bin）"
    echo "    5) 設定の作り直し（URL・待受・データ置き場・Gemini キー）"
    echo "    6) systemd ユニット再生成"
    echo "    7) インストール（sinstall.sh と同じ）"
    echo "    8) 最新へ更新（supdate.sh と同じ）"
    echo "    9) アンインストール（sremove.sh と同じ）"
    echo "    0) 何もしない（終了）  ※ q でも終了できます"
    echo ""
    echo "  管理コマンド案内:"
    echo "    shubctl status                  # 接続・登録状態を確認"
    echo "    shubctl approve <コード>        # 新規PCのペアリング承認"
    echo "    shubctl clients                 # 登録済みクライアント一覧"
    echo "    sudo -u $SERVICE_USER smcphub -config $CONF_FILE recover"
    echo "      ※注意: recover は全クライアント・全端末・全セッションを無効化します (再登録は端末の登録 → smcphub pair XXXX-XXXX)"
    echo ""
    echo "  【入力待ち】上の番号を 1 つ入力して Enter キーを押してください (0 または q で終了):"
    local choice=""
    printf '  番号 [0-9] (q で終了)> ' >&2
    if ! read -r -u "${TTY_FD:-0}" choice; then
      printf '\n' >&2
      echo
      info "入力が終了しました (EOF)。終了します。"
      return 0
    fi
    # 空白と CR (Windows の CRLF など) を取り除き、大文字小文字をそろえる
    choice="${choice//[[:space:]]/}"
    # 全角数字・英字 (IME 入力) を半角に寄せる
    choice="${choice//０/0}"
    choice="${choice//１/1}"
    choice="${choice//２/2}"
    choice="${choice//３/3}"
    choice="${choice//４/4}"
    choice="${choice//５/5}"
    choice="${choice//６/6}"
    choice="${choice//７/7}"
    choice="${choice//８/8}"
    choice="${choice//９/9}"
    choice="${choice//ｑ/q}"
    choice="${choice//Ｑ/Q}"
    echo
    case "${choice,,}" in
      1) ( do_diagnose ) || true ;;
      2) ( do_restart_service ) || true ;;
      3) ( do_redeploy_binaries ) || true ;;
      4) ( do_fix_permissions ) || true ;;
      5) ( do_configure ) || true ;;
      6) ( do_regen_unit ) || true ;;
      7) ( do_install ) || true ;;
      8) ( do_update ) || true ;;
      9) ( do_uninstall ) || true; return 0 ;;
      0|q|exit|quit|"")
        info "何もせずに終了します。"
        return 0
        ;;
      *)
        warn "0〜9 の番号 (または q) を入れてください。"
        continue
        ;;
    esac
    if ! is_installed; then
      return 0
    fi
    echo
    if ! wait_enter "Enter キーを押すとメニューに戻ります..."; then
      return 0
    fi
  done
}

# ---------- コマンドの振り分け ----------
resolve_mode() {
  if [[ -z "$MODE" && "$CHECK_ONLY" -eq 1 ]]; then
    MODE="update"
  fi
  if [[ "$PURGE" -eq 1 && ( -z "$MODE" || "$MODE" == "uninstall" ) ]]; then
    MODE="uninstall"
  fi
  if [[ -z "$MODE" ]]; then
    if is_installed; then
      MODE="menu"
    else
      MODE="install"
    fi
  fi
}

main() {
  parse_args "$@"
  setup_stdin
  resolve_mode
  if [[ "$MODE" != "status" ]]; then
    need_root
  fi
  case "$MODE" in
    menu)      run_menu ;;
    install)   do_install ;;
    update)    do_update ;;
    configure) do_configure ;;
    status)    do_status ;;
    uninstall) do_uninstall ;;
    *) usage; exit 1 ;;
  esac
}

# 直接実行されたときだけ main を呼ぶ (テストから source して関数を確かめられるように)。
# curl ... | bash のように標準入力から実行されたときは BASH_SOURCE[0] が未定義になるので、
# その場合も直接実行として扱う。
if [[ -z "${BASH_SOURCE[0]:-}" || "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
