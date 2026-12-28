#!/usr/bin/env bash
# =============================================================================
# [互換用ラッパー] MCP Hub の管理スクリプトは scripts/hub.sh 1本に統合されました。
# このファイルは古いリンクのままでも動くように hub.sh へ取り次ぐだけです。
#
# ふつうはこちらを使ってください:
#   curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/hub.sh | sudo bash
#   (未導入ならインストール / 導入済みならメニューが出ます)
# =============================================================================
set -euo pipefail

REPO="${MCPHUB_REPO:-DTT-JP/mcphub}"
if [[ ! "$REPO" =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]]; then
  echo "無効な MCPHUB_REPO です: $REPO" >&2
  exit 1
fi
HUB_URL="https://raw.githubusercontent.com/$REPO/main/scripts/hub.sh"
DEFAULT_MODE="install"

# コマンドが無ければ既定のコマンドを補う (オプションだけ渡された場合も含む)
has_cmd=0
for a in "$@"; do
  case "$a" in
    install|update|upgrade|configure|status|bootstrap|uninstall|help|-h|--help) has_cmd=1 ;;
  esac
done
if [[ "$has_cmd" -eq 0 ]]; then
  set -- "$DEFAULT_MODE" "$@"
fi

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
curl -fsSL --proto '=https' --proto-redir '=https' --max-time 60 "$HUB_URL" -o "$tmp"
bash "$tmp" "$@"
