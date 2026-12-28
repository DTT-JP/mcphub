#!/usr/bin/env bash
# hub.sh のメニュー入力 (空白・CR・q 終了) と bootstrap エラー処理のテスト。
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

# ---- run_menu のテスト用スタブ ----
# shellcheck disable=SC2034 # hub.sh の関数が読む変数
NON_INTERACTIVE=0
# shellcheck disable=SC2034
INTERACTIVE=1
show_overview() { :; }
is_installed() { return 0; }
do_status() { echo "STATUS_CALLED"; }
do_update() { echo "UPDATE_CALLED"; }
do_configure() { echo "CONFIGURE_CALLED"; }
do_uninstall() { echo "UNINSTALL_CALLED"; }

# 0 / 空白付き 0 / CR 付き 0 / q / Q / exit / quit のどれでも終了する
for input in '0' ' 0 ' $' 0\r' 'q' 'Q' '  q  ' $'q\r' 'exit' 'EXIT' 'quit'; do
  out=$(printf '%s\n' "$input" | run_menu 2>&1)
  rc=$?
  check "run_menu は ${input@Q} で終了する (rc=$rc)" "$([[ $rc -eq 0 ]] && echo 0 || echo 1)"
  check "run_menu ${input@Q} で「何もせずに終了」" "$(contains "$out" '何もせずに終了します' && echo 0 || echo 1)"
  check "run_menu ${input@Q} で update/configure/uninstall を呼ばない" \
    "$(not_contains "$out" 'UPDATE_CALLED' && not_contains "$out" 'CONFIGURE_CALLED' && not_contains "$out" 'UNINSTALL_CALLED' && echo 0 || echo 1)"
done

# 入力が尽きた (EOF) ら終了する
out=$(run_menu < /dev/null 2>&1)
rc=$?
check "run_menu は EOF で終了する (rc=$rc)" "$([[ $rc -eq 0 ]] && echo 0 || echo 1)"

# 知らない番号は注意を出してメニューに戻り、次の 3 で status を呼び 0 で終了
out=$(printf '9\n3\n0\n' | run_menu 2>&1)
check "run_menu は 9 で注意を出す" "$(contains "$out" '注意' && echo 0 || echo 1)"
status_calls=$(printf '%s\n' "$out" | grep -c 'STATUS_CALLED')
check "run_menu は 9 のあと 3 → status を 1 回呼ぶ ($status_calls)" "$([[ $status_calls -eq 1 ]] && echo 0 || echo 1)"
check "run_menu は status のあと 0 で終了する" "$(contains "$out" '何もせずに終了します' && echo 0 || echo 1)"

# 非対話モードでは何も読まずに終了
NON_INTERACTIVE=1
out=$(printf '3\n' | run_menu 2>&1)
check "run_menu は非対話モードで status を呼ばない" "$(not_contains "$out" 'STATUS_CALLED' && echo 0 || echo 1)"
# shellcheck disable=SC2034 # hub.sh の run_menu が読む
NON_INTERACTIVE=0

# ---- do_bootstrap のテスト ----
# 1) 失敗 (終了コード 1) + 時刻付きログ行 → コードとして表示しない
# shellcheck disable=SC2317,SC2329 # hub.sh 内から間接的に呼ばれる
run_as_service_user() {
  echo '2026/12/26 09:06:58 クライアントは登録済みです(全部なくした場合は mcphub recover)'
  return 1
}
out=$(do_bootstrap 'https://hub.example.com' 2>&1)
rc=$?
check "do_bootstrap は失敗で rc=1" "$([[ $rc -eq 1 ]] && echo 0 || echo 1)"
check "do_bootstrap は時刻付きログ行を登録コードとして出さない" \
  "$(not_contains "$out" '登録コード: 2026/12/26' && not_contains "$out" '10分間有効' && echo 0 || echo 1)"
check "do_bootstrap は初回専用と説明する" "$(contains "$out" '初回専用' && echo 0 || echo 1)"
check "do_bootstrap は 2台目以降の手順 (hubctl approve) を出す" "$(contains "$out" 'hubctl approve' && echo 0 || echo 1)"
check "do_bootstrap は recover を案内する" "$(contains "$out" 'recover' && echo 0 || echo 1)"

# 2) 終了コード 0 でも時刻付きログ行だけならコードとみなさない
# shellcheck disable=SC2317,SC2329 # hub.sh 内から間接的に呼ばれる
run_as_service_user() {
  echo '2026/12/26 09:06:58 something odd'
  return 0
}
out=$(do_bootstrap 'https://hub.example.com' 2>&1)
rc=$?
check "do_bootstrap はログ行をコードとみなさない (rc=$rc)" "$([[ $rc -eq 1 ]] && echo 0 || echo 1)"
check "do_bootstrap はその場合も登録コードを出さない" "$(not_contains "$out" '10分間有効' && echo 0 || echo 1)"

# 3) 失敗で出力なし
# shellcheck disable=SC2317,SC2329 # hub.sh 内から間接的に呼ばれる
run_as_service_user() { return 1; }
out=$(do_bootstrap 'https://hub.example.com' 2>&1)
rc=$?
check "do_bootstrap は出力なしの失敗で rc=1" "$([[ $rc -eq 1 ]] && echo 0 || echo 1)"
check "do_bootstrap は出力なしでも説明を出す" "$(contains "$out" '初回専用' && echo 0 || echo 1)"

# 4) 正しいコード (base64url 1 行) なら成功して登録コードを表示
# shellcheck disable=SC2317,SC2329 # hub.sh 内から間接的に呼ばれる
run_as_service_user() {
  echo 'AbCd1234_-XyZaBcD'
  return 0
}
out=$(do_bootstrap 'https://hub.example.com' 2>&1)
rc=$?
check "do_bootstrap は正しいコードで成功 (rc=$rc)" "$([[ $rc -eq 0 ]] && echo 0 || echo 1)"
check "do_bootstrap は登録コードを表示する" "$(contains "$out" '登録コード: AbCd1234_-XyZaBcD' && echo 0 || echo 1)"
check "do_bootstrap は有効期限と手順を表示する" \
  "$(contains "$out" '10分間有効' && contains "$out" 'hubctl register' && echo 0 || echo 1)"

# 5) 前後に空行があっても最後の非空行 (コード) を取る
# shellcheck disable=SC2317,SC2329 # hub.sh 内から間接的に呼ばれる
run_as_service_user() {
  printf '\nAbCd1234_-XyZaBcD\n\n'
  return 0
}
out=$(do_bootstrap 'https://hub.example.com' 2>&1)
check "do_bootstrap は空行を除いたコードを表示する" "$(contains "$out" '登録コード: AbCd1234_-XyZaBcD' && echo 0 || echo 1)"

# 6) do_bootstrap_cmd は設定ファイルが無いときエラーで止まる (die → サブシェル終了)
# shellcheck disable=SC2034 # CONF_FILE は hub.sh の do_bootstrap_cmd が読む
out=$( ( CONF_FILE=/nonexistent/hub.toml; do_bootstrap_cmd ) 2>&1 )
rc=$?
check "do_bootstrap_cmd は設定ファイル無しで rc=1 (rc=$rc)" "$([[ $rc -eq 1 ]] && echo 0 || echo 1)"
check "do_bootstrap_cmd は設定ファイルが無いと伝える" "$(contains "$out" 'がありません' && echo 0 || echo 1)"

# ---- 直接実行 / 標準入力からの実行 (curl ... | bash) では main が動く ----
out=$(bash "$HERE/hub.sh" --help 2>&1)
rc=$?
check "hub.sh --help は直接実行で usage を出す (rc=$rc)" "$([[ $rc -eq 0 ]] && contains "$out" 'MCP Hub 管理ツール' && echo 0 || echo 1)"
out=$(bash -s -- --help < "$HERE/hub.sh" 2>&1)
rc=$?
check "curl | bash 相当 (標準入力) でも usage を出す (rc=$rc)" "$([[ $rc -eq 0 ]] && contains "$out" 'MCP Hub 管理ツール' && echo 0 || echo 1)"

# ---- 全角 ０ / ｑ / Ｑ でも run_menu が終了する (#15) ----
for input in '０' 'ｑ' 'Ｑ'; do
  out=$(printf '%s\n' "$input" | run_menu 2>&1)
  rc=$?
  check "run_menu は全角 ${input} で終了する (rc=$rc)" "$([[ $rc -eq 0 ]] && contains "$out" '何もせずに終了します' && echo 0 || echo 1)"
done

# ---- 非 root でも hub.sh status が動く (#16) ----
out=$(bash "$HERE/hub.sh" status 2>&1)
rc=$?
check "hub.sh status は非 root でも root エラーにならない (rc=$rc)" "$([[ $rc -eq 0 ]] && not_contains "$out" 'root 権限が必要です' && echo 0 || echo 1)"

if [[ "$FAILS" -ne 0 ]]; then
  echo "FAILED: $FAILS 件" >&2
  exit 1
fi
echo "ALL OK: hub.sh tests"
