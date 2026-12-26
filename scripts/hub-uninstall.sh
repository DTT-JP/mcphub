#!/usr/bin/env bash
# =============================================================================
# [互換用ラッパー] MCP Hub の管理スクリプトは scripts/hub.sh 1本に統合されました。
# このファイルは古いリンクのままでも動くように hub.sh へ取り次ぐだけです。
#
# ふつうはこちらを使ってください:
#   curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/hub.sh | sudo bash
#   (導入済みなら 5) アンインストール を選ぶだけ)
# =============================================================================
set -euo pipefail

REPO="${MCPHUB_REPO:-DTT-JP/mcphub}"
HUB_URL="https://raw.githubusercontent.com/$REPO/main/scripts/hub.sh"
DEFAULT_MODE="uninstall"

# コマンドが無ければ uninstall を補う (--purge などのオプションだけの場合も含む)
first="${1:-}"
case "$first" in
  ""|-*) set -- "$DEFAULT_MODE" "$@" ;;
esac

self="${BASH_SOURCE[0]:-}"
dir=""
if [[ -n "$self" && "$self" != "bash" && -f "$self" ]]; then
  dir="$(cd "$(dirname "$self")" && pwd)"
fi

if [[ -n "$dir" && -f "$dir/hub.sh" ]]; then
  exec bash "$dir/hub.sh" "$@"
fi

tmp="$(mktemp)"
cleanup() { rm -f "$tmp"; }
trap cleanup EXIT
curl -fsSL "$HUB_URL" -o "$tmp"
bash "$tmp" "$@"
