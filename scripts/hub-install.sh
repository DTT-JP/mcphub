#!/usr/bin/env bash
# =============================================================================
# [互換用ラッパー] これまでの hub-install.sh です。中身は install.sh に移りました。
# このファイルは古いリンクのままでも動くように install.sh へ取り次ぐだけです。
#
# ふつうはこちらを使ってください:
#   curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/install.sh | sudo bash
#   (または Release の install.sh を sudo bash install.sh)
# =============================================================================
set -euo pipefail

REPO="${MCPHUB_REPO:-DTT-JP/mcphub}"
if [[ ! "$REPO" =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]]; then
  echo "無効な MCPHUB_REPO です: $REPO" >&2
  exit 1
fi
TARGET="install.sh"
SCRIPT_URL="https://raw.githubusercontent.com/$REPO/main/scripts/$TARGET"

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
curl -fsSL --proto '=https' --proto-redir '=https' --max-time 60 "$SCRIPT_URL" -o "$tmp"
bash "$tmp" "$@"
