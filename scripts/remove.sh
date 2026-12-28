#!/usr/bin/env bash
# =============================================================================
# MCP Hub 削除スクリプト (Linux / Ubuntu などの VPS) — root 必須
#
# 使い方:
#   sudo bash remove.sh           # サービス・ユニット・バイナリを削除 (設定とデータは残す)
#   sudo bash remove.sh --purge   # /etc/mcphub とデータ置き場・mcphub ユーザーも削除
#   curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/remove.sh | sudo bash
#
# 導入済みの MCP Hub を削除します (導入済み→削除)。
# 未導入のときは「まだ入っていません。導入は `sudo bash install.sh` です。」と
# 案内して exit 0 で終わります (何も変更しません)。
# 既定では設定 (/etc/mcphub) とデータ置き場は残します (消すかどうか確認します)。
#
# 主なオプション (詳しくは hub.sh --help):
#   --purge             /etc/mcphub・データ置き場・mcphub ユーザーも削除
#   --repo owner/name   リポジトリを指定 (既定: DTT-JP/mcphub)
#   --non-interactive   質問せず進める
#   -y, --yes           確認を省く
#
# 中身の処理は hub.sh の共通関数 (uninstall) に集約されています。
# =============================================================================
set -euo pipefail

MODE="uninstall"
REPO="${MCPHUB_REPO:-DTT-JP/mcphub}"

# --repo owner/name が渡されていれば hub.sh の取得先にも使う
want_repo=0
for a in "$@"; do
  if [[ "$want_repo" -eq 1 ]]; then
    REPO="$a"
    want_repo=0
    continue
  fi
  case "$a" in
    --repo)   want_repo=1 ;;
    --repo=*) REPO="${a#*=}" ;;
  esac
done

if [[ ! "$REPO" =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]]; then
  echo "無効な MCPHUB_REPO です: $REPO" >&2
  exit 1
fi

self="${BASH_SOURCE[0]:-}"
dir=""
if [[ -n "$self" && "$self" != "bash" && -f "$self" ]]; then
  dir="$(cd "$(dirname "$self")" && pwd)"
fi

# 同じ場所に hub.sh があればそれを使う (リポジトリやリリース一式を展開したとき)
if [[ -n "$dir" && -f "$dir/hub.sh" ]]; then
  exec bash "$dir/hub.sh" "$MODE" "$@"
fi

# 無ければリポジトリの hub.sh を取ってきて実行する (実装は hub.sh に集約)
HUB_URL="https://raw.githubusercontent.com/$REPO/main/scripts/hub.sh"
tmp="$(mktemp)"
cleanup() { rm -f "$tmp"; }
trap cleanup EXIT
curl -fsSL --proto '=https' --proto-redir '=https' --max-time 60 "$HUB_URL" -o "$tmp"
bash "$tmp" "$MODE" "$@"
