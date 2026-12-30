#!/usr/bin/env bash
# =============================================================================
# MCP Hub 更新スクリプト (Linux / Ubuntu などの VPS) — root 必須
#
# 使い方:
#   sudo bash supdate.sh
#   curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/suzume/v0.3-snp/scripts/supdate.sh | sudo bash
#
# 導入済みの MCP Hub を最新リリース (または --version の版) に更新します。
# 未導入のときは「まだ入っていません。導入は `sudo bash sinstall.sh` です。」と
# 案内して exit 1 で終わります。
# 流れ: 両バイナリ (smcphub / shubctl) を取得 → SHA-256 検証 → バックアップ → 置換 →
#       ユニット再生成 → systemctl restart smcphub → 起動確認 (失敗時は自動で元に戻す)
#       → VERSION 更新
#
# 主なオプション (詳しくは shub.sh --help):
#   --version vX.Y.Z    使うリリースを指定 (既定: latest / v は省略可。0.2.1 でも可)
#   --repo owner/name   リポジトリを指定 (既定: DTT-JP/mcphub)
#   --check             更新があるか確認だけして終わる
#   --force             同じ版でも入れ直す
#   --non-interactive   質問せず進める
#   -y, --yes           確認を省く
#
# 中身の処理は shub.sh の共通関数 (update) に集約されています。
# =============================================================================
set -euo pipefail

MODE="update"
REPO="${SMCPHUB_REPO:-DTT-JP/mcphub}"
# 共通処理 shub.sh を取るブランチ (Suzume チャンネル。main の shub.sh は使わない)
REF="${SMCPHUB_REF:-suzume/v0.3-snp}"

# --repo owner/name が渡されていれば shub.sh の取得先にも使う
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
  echo "無効な SMCPHUB_REPO です: $REPO" >&2
  exit 1
fi
if [[ ! "$REF" =~ ^[A-Za-z0-9._/-]+$ ]]; then
  echo "無効な SMCPHUB_REF です: $REF" >&2
  exit 1
fi

self="${BASH_SOURCE[0]:-}"
dir=""
if [[ -n "$self" && "$self" != "bash" && -f "$self" ]]; then
  dir="$(cd "$(dirname "$self")" && pwd)"
fi

# 同じ場所に shub.sh があればそれを使う (リポジトリやリリース一式を展開したとき)
echo "==> MCP Hub 更新スクリプト (supdate.sh) を実行します。"
if [[ -n "$dir" && -f "$dir/shub.sh" ]]; then
  echo "==> 同じフォルダの shub.sh に処理をまわします (案内と質問は画面に表示されます)。"
  exec bash "$dir/shub.sh" "$MODE" "$@"
fi

# 無ければリポジトリの shub.sh を取ってきて実行する (実装は shub.sh に集約)
HUB_URL="https://raw.githubusercontent.com/$REPO/$REF/scripts/shub.sh"
echo "==> 共通処理 (shub.sh) を取得しています: $HUB_URL"
tmp="$(mktemp)"
cleanup() { rm -f "$tmp"; }
trap cleanup EXIT
if ! curl -fsSL --proto '=https' --proto-redir '=https' --max-time 60 "$HUB_URL" -o "$tmp"; then
  echo "[エラー] 共通処理 (shub.sh) を取得できませんでした。ネットワーク接続を確認してください: $HUB_URL" >&2
  exit 1
fi
bash "$tmp" "$MODE" "$@"
