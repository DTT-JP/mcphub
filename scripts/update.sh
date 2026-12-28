#!/usr/bin/env bash
# =============================================================================
# MCP Hub 更新スクリプト (Linux / Ubuntu などの VPS) — root 必須
#
# 使い方:
#   sudo bash update.sh
#   curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/update.sh | sudo bash
#
# 導入済みの MCP Hub を最新リリース (または --version の版) に更新します。
# 未導入のときは「まだ入っていません。導入は `sudo bash install.sh` です。」と
# 案内して exit 1 で終わります。
# 流れ: 両バイナリ (mcphub / hubctl) を取得 → SHA-256 検証 → バックアップ → 置換 →
#       ユニット再生成 → systemctl restart mcphub → 起動確認 (失敗時は自動で元に戻す)
#       → VERSION 更新
#
# 主なオプション (詳しくは hub.sh --help):
#   --version vX.Y.Z    使うリリースを指定 (既定: latest / v は省略可。0.2.1 でも可)
#   --repo owner/name   リポジトリを指定 (既定: DTT-JP/mcphub)
#   --check             更新があるか確認だけして終わる
#   --force             同じ版でも入れ直す
#   --non-interactive   質問せず進める
#   -y, --yes           確認を省く
#
# 中身の処理は hub.sh の共通関数 (update) に集約されています。
# =============================================================================
set -euo pipefail

MODE="update"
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
