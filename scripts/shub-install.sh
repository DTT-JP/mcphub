#!/usr/bin/env bash
# =============================================================================
# [ラッパー] shub-install.sh — MCP Hub (Suzume チャンネル) の sinstall.sh へ取り次ぎます。
# 古いリンクや Release の shub-install.sh から、同じ sinstall.sh を呼ぶだけの薄い入口です。
#
# ふつうはこちらを使ってください:
#   curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/suzume/v0.3-snp/scripts/sinstall.sh | sudo bash
#   (または Release の sinstall.sh を sudo bash sinstall.sh)
#
# 取り次ぎ先: 同じフォルダの sinstall.sh → 無ければ
#   https://raw.githubusercontent.com/${SMCPHUB_REPO:-DTT-JP/mcphub}/${SMCPHUB_REF:-suzume/v0.3-snp}/scripts/sinstall.sh
# =============================================================================
set -euo pipefail

REPO="${SMCPHUB_REPO:-DTT-JP/mcphub}"
REF="${SMCPHUB_REF:-suzume/v0.3-snp}"
if [[ ! "$REPO" =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]]; then
  echo "無効な SMCPHUB_REPO です: $REPO" >&2
  exit 1
fi
if [[ ! "$REF" =~ ^[A-Za-z0-9._/-]+$ ]]; then
  echo "無効な SMCPHUB_REF です: $REF" >&2
  exit 1
fi
TARGET="sinstall.sh"
SCRIPT_URL="https://raw.githubusercontent.com/$REPO/$REF/scripts/$TARGET"

self="${BASH_SOURCE[0]:-}"
dir=""
if [[ -n "$self" && "$self" != "bash" && -f "$self" ]]; then
  dir="$(cd "$(dirname "$self")" && pwd)"
fi

if [[ -n "$dir" && -f "$dir/$TARGET" ]]; then
  exec bash "$dir/$TARGET" "$@"
fi

tmp="$(mktemp)"
cleanup() { rm -f "$tmp"; }
trap cleanup EXIT
if ! curl -fsSL --proto '=https' --proto-redir '=https' --max-time 60 "$SCRIPT_URL" -o "$tmp"; then
  echo "[エラー] 取り次ぎ先 ($TARGET) を取得できませんでした。ネットワーク接続を確認してください: $SCRIPT_URL" >&2
  exit 1
fi
bash "$tmp" "$@"
