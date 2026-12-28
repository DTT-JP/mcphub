#!/usr/bin/env bash
# hub.sh（緊急修復・レスキューメニュー／共通関数）と install.sh / update.sh / remove.sh のテスト。
#   bash scripts/hub_test.sh
# run_as_service_user などは hub.sh 内から間接的に呼ばれるため、未使用警告を止める。
# shellcheck disable=SC1091,SC2317,SC2329
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# hub.sh は source 用の関数を定義する。set -euo pipefail / trap はここではやめる。
source "$HERE/hub.sh"
set +euo pipefail
trap - EXIT

FAILS=0
check() { # check <説明> <合否 (0=成功)>
  local name="$1" rc="$2"
  if [[ "$rc" -ne 0 ]]; then
    echo "FAIL: $name" >&2
    FAILS=$((FAILS + 1))
  else
    echo "ok:   $name"
  fi
}
contains() { [[ "$1" == *"$2"* ]]; }
not_contains() { [[ "$1" != *"$2"* ]]; }

# ---- インストール状態はテストで切り替える (INSTALLED=1 で導入済み) ----
INSTALLED=1
is_installed() { [[ "$INSTALLED" -eq 1 ]]; }

# ---- run_menu のテスト用スタブ (サブシェルの中でだけ使う) ----
stub_menu_actions() {
  show_overview() { :; }
  do_diagnose() { echo "DIAGNOSE_CALLED"; }
  do_restart_service() { echo "RESTART_CALLED"; }
  do_redeploy_binaries() { echo "REDEPLOY_CALLED"; }
  do_fix_permissions() { echo "FIXPERM_CALLED"; }
  do_configure() { echo "CONFIGURE_CALLED"; }
  do_regen_unit() { echo "REGEN_CALLED"; }
  do_install() { echo "INSTALL_CALLED"; }
  do_update() { echo "UPDATE_CALLED"; }
  do_uninstall() { echo "UNINSTALL_CALLED"; }
}

menu_run() { # menu_run <標準入力に流す文字列>
  local input="$1"
  ( stub_menu_actions; NON_INTERACTIVE=0; INTERACTIVE=1; printf '%s' "$input" | run_menu ) 2>&1
}

# 0 / 空白付き 0 / CR 付き 0 / q / Q / exit / quit / 全角 ０ / ｑ / Ｑ のどれでも終了する
for input in $'0\n' $' 0 \n' $' 0\r\n' $'q\n' $'Q\n' $'  q  \n' $'q\r\n' $'exit\n' $'EXIT\n' $'quit\n' $'０\n' $'ｑ\n' $'Ｑ\n'; do
  out=$(menu_run "$input")
  rc=$?
  check "run_menu は ${input@Q} で終了する (rc=$rc)" "$([[ $rc -eq 0 ]] && echo 0 || echo 1)"
  check "run_menu ${input@Q} で「何もせずに終了」" "$(contains "$out" '何もせずに終了します' && echo 0 || echo 1)"
  check "run_menu ${input@Q} でどの操作も呼ばない" "$(not_contains "$out" '_CALLED' && echo 0 || echo 1)"
done

# 入力が尽きた (EOF) ら終了する
out=$(menu_run '')
rc=$?
check "run_menu は EOF で終了する (rc=$rc)" "$([[ $rc -eq 0 ]] && echo 0 || echo 1)"

# 知らない番号は注意を出してメニューに戻り、次の 1 で状態診断を呼び 0 で終了
out=$(menu_run $'99\n1\n0\n')
check "run_menu は 99 で注意を出す" "$(contains "$out" '注意' && echo 0 || echo 1)"
diag_calls=$(printf '%s\n' "$out" | grep -c 'DIAGNOSE_CALLED')
check "run_menu は 99 のあと 1 → 状態診断を 1 回呼ぶ ($diag_calls)" "$([[ $diag_calls -eq 1 ]] && echo 0 || echo 1)"
check "run_menu は状態診断のあと 0 で終了する" "$(contains "$out" '何もせずに終了します' && echo 0 || echo 1)"

# メニュー 1〜9 の割り当て (1 状態診断 / 2 再起動 / 3 バイナリ再配置 / 4 権限修復 /
#   5 設定 / 6 ユニット再生成 / 7 インストール / 8 更新 / 9 アンインストール)
for pair in '1:DIAGNOSE_CALLED' '2:RESTART_CALLED' '3:REDEPLOY_CALLED' '4:FIXPERM_CALLED' \
            '5:CONFIGURE_CALLED' '6:REGEN_CALLED' '7:INSTALL_CALLED' '8:UPDATE_CALLED' '9:UNINSTALL_CALLED'; do
  num="${pair%%:*}"
  mark="${pair#*:}"
  out=$(menu_run "${num}"$'\n0\n')
  calls=$(printf '%s\n' "$out" | grep -c "$mark")
  check "run_menu の ${num} は ${mark} を 1 回呼ぶ ($calls)" "$([[ $calls -eq 1 ]] && echo 0 || echo 1)"
done

# 非対話モードでは何も読まずに終了
# shellcheck disable=SC2034 # NON_INTERACTIVE / INTERACTIVE は run_menu が読む
out=$( ( stub_menu_actions; NON_INTERACTIVE=1; INTERACTIVE=0; printf '1\n' | run_menu ) 2>&1 )
check "run_menu は非対話モードで操作を呼ばない" "$(not_contains "$out" '_CALLED' && echo 0 || echo 1)"

# ---- 誤操作ガード (install.sh / update.sh / remove.sh と共通の関数) ----
# do_install: 導入済みなら --force なしで何も書き換えず exit 1
# shellcheck disable=SC2034 # FORCE は do_install が読む
out=$( ( INSTALLED=1; FORCE=0; do_install ) 2>&1 )
rc=$?
check "do_install は導入済みで rc=1 (rc=$rc)" "$([[ $rc -eq 1 ]] && echo 0 || echo 1)"
check "do_install は導入済みで update.sh / remove.sh を案内する" \
  "$(contains "$out" "MCP Hub はもう入っています。更新は \`sudo bash update.sh\`、削除は \`sudo bash remove.sh\` です。" && echo 0 || echo 1)"
check "do_install は導入済みでセットアップを始めない" "$(not_contains "$out" 'セットアップ' && echo 0 || echo 1)"

# do_update: 未導入なら install.sh を案内して exit 1
out=$( ( INSTALLED=0; do_update ) 2>&1 )
rc=$?
check "do_update は未導入で rc=1 (rc=$rc)" "$([[ $rc -eq 1 ]] && echo 0 || echo 1)"
check "do_update は未導入で install.sh を案内する" \
  "$(contains "$out" "まだ入っていません。導入は \`sudo bash install.sh\` です。" && echo 0 || echo 1)"

# do_uninstall (remove.sh): 未導入なら install.sh を案内して exit 0 (何も変更しない)
out=$( ( INSTALLED=0; do_uninstall ) 2>&1 )
rc=$?
check "do_uninstall は未導入で rc=0 (rc=$rc)" "$([[ $rc -eq 0 ]] && echo 0 || echo 1)"
check "do_uninstall は未導入で install.sh を案内する" \
  "$(contains "$out" "まだ入っていません。導入は \`sudo bash install.sh\` です。" && echo 0 || echo 1)"

# ---- --version の v 補完 ----
# shellcheck disable=SC2034 # CHECK_ONLY / PURGE は parse_args が読む
out=$( ( MODE=""; VERSION="latest"; CHECK_ONLY=0; PURGE=0; parse_args --version 0.2.1; printf '%s|%s' "$VERSION" "$(release_base)" ) 2>&1 )
check "parse_args は --version 0.2.1 に v を補って URL を作る" \
  "$(contains "$out" 'v0.2.1|https://github.com/DTT-JP/mcphub/releases/download/v0.2.1' && echo 0 || echo 1)"
check "normalize_version 0.2.1 -> v0.2.1" "$([[ "$(normalize_version 0.2.1)" == 'v0.2.1' ]] && echo 0 || echo 1)"
check "normalize_version v0.2.1 -> v0.2.1" "$([[ "$(normalize_version v0.2.1)" == 'v0.2.1' ]] && echo 0 || echo 1)"
check "normalize_version latest -> latest" "$([[ "$(normalize_version latest)" == 'latest' ]] && echo 0 || echo 1)"

# ---- コマンドの別名 (remove -> uninstall / upgrade -> update) ----
out=$( ( MODE=""; VERSION="latest"; parse_args remove; printf '%s' "$MODE" ) 2>&1 )
check "parse_args は remove を uninstall として受ける" "$([[ "$out" == 'uninstall' ]] && echo 0 || echo 1)"
out=$( ( MODE=""; VERSION="latest"; parse_args upgrade; printf '%s' "$MODE" ) 2>&1 )
check "parse_args は upgrade を update として受ける" "$([[ "$out" == 'update' ]] && echo 0 || echo 1)"

# ---- bootstrap は廃止 ----
out=$(bash "$HERE/hub.sh" bootstrap 2>&1)
rc=$?
check "hub.sh bootstrap は廃止で rc=1 (rc=$rc)" "$([[ $rc -eq 1 ]] && echo 0 || echo 1)"
check "hub.sh bootstrap は廃止されたと伝える" "$(contains "$out" '廃止' && echo 0 || echo 1)"
out=$(bash "$HERE/hub.sh" --bootstrap 2>&1)
rc=$?
check "hub.sh --bootstrap は廃止で rc=1 (rc=$rc)" "$([[ $rc -eq 1 ]] && echo 0 || echo 1)"
out=$(bash "$HERE/hub.sh" install --no-bootstrap 2>&1)
rc=$?
check "hub.sh --no-bootstrap は廃止で rc=1 (rc=$rc)" "$([[ $rc -eq 1 ]] && echo 0 || echo 1)"

# ---- インストール完了メッセージの登録手順 (英数字 8 文字コード) ----
out=$(print_register_guide 'https://hub.example.com' 2>&1)
check "登録案内に端末側の手順 (hubctl pair) がある" \
  "$(contains "$out" 'hubctl pair https://hub.example.com' && echo 0 || echo 1)"
check "登録案内にサーバー側の承認 (mcphub pair) がある" \
  "$(contains "$out" 'mcphub -config' && contains "$out" 'pair XXXX-XXXX' && echo 0 || echo 1)"
check "登録案内が英数字 8 文字コードだと伝える" "$(contains "$out" '英数字 8 文字' && echo 0 || echo 1)"

# ---- バックアップの選択 (バイナリ再配置で使う) ----
tmpd=$(mktemp -d)
mkdir -p "$tmpd/20261228-100000" "$tmpd/20261229-090000"
saved_backup_root="$BACKUP_ROOT"
BACKUP_ROOT="$tmpd"
got=$(latest_backup_dir)
rc=$?
BACKUP_ROOT="$saved_backup_root"
check "latest_backup_dir はいちばん新しいバックアップを返す (rc=$rc)" \
  "$([[ $rc -eq 0 && "$got" == "$tmpd/20261229-090000" ]] && echo 0 || echo 1)"
rm -rf "$tmpd"
BACKUP_ROOT="/nonexistent/mcphub-backups"
got=$(latest_backup_dir)
rc=$?
BACKUP_ROOT="$saved_backup_root"
check "latest_backup_dir はバックアップが無ければ失敗 (rc=$rc)" "$([[ $rc -ne 0 ]] && echo 0 || echo 1)"

# ---- 直接実行 / 標準入力からの実行 (curl ... | bash) では main が動く ----
out=$(bash "$HERE/hub.sh" --help 2>&1)
rc=$?
check "hub.sh --help は直接実行で usage を出す (rc=$rc)" "$([[ $rc -eq 0 ]] && contains "$out" 'MCP Hub' && echo 0 || echo 1)"
check "usage に bootstrap コマンドを載せていない" "$(not_contains "$out" 'bootstrap' && echo 0 || echo 1)"
out=$(bash -s -- --help < "$HERE/hub.sh" 2>&1)
rc=$?
check "curl | bash 相当 (標準入力) でも usage を出す (rc=$rc)" "$([[ $rc -eq 0 ]] && contains "$out" 'MCP Hub' && echo 0 || echo 1)"

# ---- install.sh / update.sh / remove.sh は hub.sh の各コマンドへ取り次ぐ ----
for s in install update remove; do
  out=$(bash "$HERE/$s.sh" --help 2>&1)
  rc=$?
  check "$s.sh --help は usage を出して rc=0 (rc=$rc)" \
    "$([[ $rc -eq 0 ]] && contains "$out" 'MCP Hub' && echo 0 || echo 1)"
done

# ---- 旧ラッパーは新しいスクリプトへ取り次ぐ ----
for pair in 'hub-install.sh:install.sh' 'hub-update.sh:update.sh' 'hub-uninstall.sh:remove.sh'; do
  w="${pair%%:*}"
  t="${pair#*:}"
  check "$w は $t へ取り次ぐ薄いラッパー" "$(contains "$(< "$HERE/$w")" "TARGET=\"$t\"" && echo 0 || echo 1)"
done

# ---- 非 root でも hub.sh status が動く ----
out=$(bash "$HERE/hub.sh" status 2>&1)
rc=$?
check "hub.sh status は非 root でも root エラーにならない (rc=$rc)" \
  "$([[ $rc -eq 0 ]] && not_contains "$out" 'root 権限が必要です' && echo 0 || echo 1)"

if [[ "$FAILS" -ne 0 ]]; then
  echo "FAILED: $FAILS 件" >&2
  exit 1
fi
echo "ALL OK: hub.sh tests"
