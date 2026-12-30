#!/usr/bin/env bash
# hub.sh（緊急修復・レスキューメニュー／共通関数）と install.sh / update.sh / remove.sh のテスト。
#   bash scripts/hub_test.sh
# run_as_service_user などは hub.sh 内から間接的に呼ばれるため、未使用警告を止める。
# NON_INTERACTIVE / INTERACTIVE / TTY_FD / TTY_DEV も hub.sh の関数が読む。
# shellcheck disable=SC1091,SC2317,SC2329,SC2034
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

# メニュー入力待ちの案内とプロンプトが画面に出る (#64)
out=$(menu_run $'0\n')
check "run_menu は【入力待ち】の案内を出す" "$(contains "$out" '【入力待ち】' && echo 0 || echo 1)"
check "run_menu は番号のプロンプトを出す" "$(contains "$out" '番号 [0-9] (q で終了)>' && echo 0 || echo 1)"

# 知らない番号は注意を出してメニューに戻り、次の 1 で状態診断を呼び 0 で終了
out=$(menu_run $'99\n1\n\n0\n')
check "run_menu は 99 で注意を出す" "$(contains "$out" '注意' && echo 0 || echo 1)"
diag_calls=$(printf '%s\n' "$out" | grep -c 'DIAGNOSE_CALLED')
check "run_menu は 99 のあと 1 → 状態診断を 1 回呼ぶ ($diag_calls)" "$([[ $diag_calls -eq 1 ]] && echo 0 || echo 1)"
check "run_menu は操作のあと Enter 待機の案内を出す" "$(contains "$out" 'Enter キーを押すとメニューに戻ります' && echo 0 || echo 1)"
check "run_menu は状態診断のあと Enter → 0 で終了する" "$(contains "$out" '何もせずに終了します' && echo 0 || echo 1)"

# 操作後の Enter 待機で入力が尽きたら、ハングせず終了する
out=$(menu_run $'1\n')
rc=$?
check "run_menu は操作後の Enter 待機で EOF でも終了する (rc=$rc)" "$([[ $rc -eq 0 ]] && echo 0 || echo 1)"

diag_eof=$(printf '%s\n' "$out" | grep -c 'DIAGNOSE_CALLED')
check "run_menu は操作後の Enter 待機で EOF でも操作は 1 回実行 ($diag_eof)" "$([[ $diag_eof -eq 1 ]] && echo 0 || echo 1)"

# メニュー 1〜9 の割り当て (1 状態診断 / 2 再起動 / 3 バイナリ再配置 / 4 権限修復 /
#   5 設定 / 6 ユニット再生成 / 7 インストール / 8 更新 / 9 アンインストール)
#   操作のあと Enter 待機が 1 回入るので、番号 → Enter → 0 の順に送る
for pair in '1:DIAGNOSE_CALLED' '2:RESTART_CALLED' '3:REDEPLOY_CALLED' '4:FIXPERM_CALLED' \
            '5:CONFIGURE_CALLED' '6:REGEN_CALLED' '7:INSTALL_CALLED' '8:UPDATE_CALLED' '9:UNINSTALL_CALLED'; do
  num="${pair%%:*}"
  mark="${pair#*:}"
  out=$(menu_run "${num}"$'\n\n0\n')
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

# ---- Suzume: shub-install.sh / shub-update.sh / shub-uninstall.sh は sinstall.sh 等へ取り次ぐ ----
for pair in 'shub-install.sh:sinstall.sh' 'shub-update.sh:supdate.sh' 'shub-uninstall.sh:sremove.sh'; do
  w="${pair%%:*}"
  t="${pair#*:}"
  body="$(< "$HERE/$w")"
  check "$w は $t へ取り次ぐ薄いラッパー" "$(contains "$body" "TARGET=\"$t\"" && echo 0 || echo 1)"
  check "$w は SMCPHUB_REF の既定が suzume/v0.3-snp" "$(contains "$body" 'SMCPHUB_REF:-suzume/v0.3-snp' && echo 0 || echo 1)"
  check "$w に main/scripts への参照が無い" "$(not_contains "$body" 'main/scripts' && echo 0 || echo 1)"
done

# ---- Suzume: sinstall.sh / supdate.sh / sremove.sh / shub.sh は Suzume ブランチの shub.sh を使う ----
for s in sinstall.sh supdate.sh sremove.sh; do
  body="$(< "$HERE/$s")"
  check "$s は SMCPHUB_REF の既定が suzume/v0.3-snp" "$(contains "$body" 'SMCPHUB_REF:-suzume/v0.3-snp' && echo 0 || echo 1)"
  check "$s に main/scripts への参照が無い" "$(not_contains "$body" 'main/scripts' && echo 0 || echo 1)"
  check "$s の HUB_URL は \$REPO/\$REF/scripts/shub.sh" "$(contains "$body" "raw.githubusercontent.com/\$REPO/\$REF/scripts/shub.sh" && echo 0 || echo 1)"
done
check "shub.sh に main/scripts への参照が無い" "$(not_contains "$(< "$HERE/shub.sh")" 'main/scripts' && echo 0 || echo 1)"
check "shub.sh に releases/latest への参照が無い" "$(not_contains "$(< "$HERE/shub.sh")" 'releases/latest' && echo 0 || echo 1)"
check "shub.sh の使い方の URL は suzume/v0.3-snp を指す" \
  "$(contains "$(< "$HERE/shub.sh")" 'raw.githubusercontent.com/DTT-JP/mcphub/suzume/v0.3-snp/scripts/shub.sh' && echo 0 || echo 1)"

# ---- Suzume: resolve_latest_tag は GitHub API の一覧から draft でない v*-Suzume.* を選ぶ ----
stub_releases_json() {
  cat <<'JSON'
[
  {
    "url": "https://api.github.com/repos/DTT-JP/mcphub/releases/2",
    "tag_name": "v0.2.2",
    "name": "v0.2.2",
    "draft": false,
    "prerelease": false
  },
  {
    "url": "https://api.github.com/repos/DTT-JP/mcphub/releases/3",
    "tag_name": "v0.3.1-Suzume.9",
    "name": "v0.3.1-Suzume.9",
    "draft": true,
    "prerelease": true
  },
  {
    "url": "https://api.github.com/repos/DTT-JP/mcphub/releases/1",
    "tag_name": "v0.3.0-Suzume.0",
    "name": "v0.3.0-Suzume.0",
    "draft": false,
    "prerelease": true
  }
]
JSON
}

out=$( ( source "$HERE/shub.sh"; set +euo pipefail; trap - EXIT
  curl() { stub_releases_json; }
  resolve_latest_tag
) 2>&1 )
check "resolve_latest_tag は draft を除いて最新の v*-Suzume.* を返す (got: $out)" \
  "$([[ "$out" == 'v0.3.0-Suzume.0' ]] && echo 0 || echo 1)"

# 未認証の GitHub API は 1 行の JSON を返すので、整形されていなくても選べること
out=$( ( source "$HERE/shub.sh"; set +euo pipefail; trap - EXIT
  curl() { printf '%s\n' '[{"tag_name":"v0.2.2","draft":false},{"tag_name":"v0.3.0-Suzume.1","draft":true},{"tag_name":"v0.3.0-Suzume.0","draft":false}]'; }
  resolve_latest_tag
) 2>&1 )
check "resolve_latest_tag は 1 行の JSON でも draft を除いて選ぶ (got: $out)" \
  "$([[ "$out" == 'v0.3.0-Suzume.0' ]] && echo 0 || echo 1)"

# API の並び順が古い→新しいでなくても、バージョンとして最大の v*-Suzume.* を選ぶ
out=$( ( source "$HERE/shub.sh"; set +euo pipefail; trap - EXIT
  curl() { printf '%s\n' '[{"tag_name":"v0.3.0-Suzume.9","draft":false},{"tag_name":"v0.3.0-Suzume.6","draft":false},{"tag_name":"v0.3.0-Suzume.10","draft":false}]'; }
  resolve_latest_tag
) 2>&1 )
check "resolve_latest_tag は API 順でなくバージョン最大を選ぶ (got: $out)" \
  "$([[ "$out" == 'v0.3.0-Suzume.10' ]] && echo 0 || echo 1)"

out=$( ( source "$HERE/shub.sh"; set +euo pipefail; trap - EXIT
  curl() { printf '[]\n'; }
  resolve_latest_tag
) 2>&1 ); rc=$?
check "resolve_latest_tag は Suzume リリースが無ければ失敗し理由を出す (rc=$rc)" \
  "$([[ $rc -ne 0 ]] && contains "$out" 'v*-Suzume.*' && echo 0 || echo 1)"

out=$( ( source "$HERE/shub.sh"; set +euo pipefail; trap - EXIT
  curl() { return 22; }
  resolve_latest_tag
) 2>&1 ); rc=$?
check "resolve_latest_tag は API に届かなければ失敗し理由を出す (rc=$rc)" \
  "$([[ $rc -ne 0 ]] && contains "$out" 'GitHub API' && echo 0 || echo 1)"

# latest のまま release_base を呼ぶと失敗する (安定版の latest へ黙って落ちない)
out=$( ( source "$HERE/shub.sh"; set +euo pipefail; trap - EXIT
  REPO="DTT-JP/mcphub"; VERSION="latest"
  release_base
) 2>&1 ); rc=$?
check "release_base は VERSION=latest のままなら失敗する (rc=$rc)" \
  "$([[ $rc -ne 0 ]] && contains "$out" 'latest' && echo 0 || echo 1)"


# ---- valid_public_url: https とループバック http だけを通し、改行・CR・バックスラッシュ・引用符・空白を弾く ----
for url_case in 'https://smcp.dttjp.com' 'https://mcp.example.com:8443/sub' 'http://127.0.0.1:8797' 'http://localhost:8797'; do
  if valid_public_url "$url_case"; then rc=0; else rc=1; fi
  check "valid_public_url は '$url_case' を許可 (rc=$rc)" "$([[ $rc -eq 0 ]] && echo 0 || echo 1)"
done
for url_case in 'http://smcp.dttjp.com' 'https://smcp.dttjp.com"bad' 'https://smcp.dttjp.com\bad' \
                'https://smcp.dttjp.com bad' '' \
                $'https://smcp.dttjp.com\n' $'https://smcp.dttjp.com\r' $'https://smcp.dttjp.com\r\nbad'; do
  if valid_public_url "$url_case"; then rc=0; else rc=1; fi
  check "valid_public_url は ${url_case@Q} を拒否 (rc=$rc)" "$([[ $rc -eq 1 ]] && echo 0 || echo 1)"
done

# shub.sh 側の valid_public_url も同じ判定 (改行/CR/バックスラッシュ/引用符/空白を弾く)
out=$( ( source "$HERE/shub.sh"; set +euo pipefail; trap - EXIT
  bad=0
  for url_case in 'https://smcp.dttjp.com' 'https://mcp.example.com:8443/sub' 'http://127.0.0.1:8797' 'http://localhost:8797'; do
    valid_public_url "$url_case" || bad=1
  done
  for url_case in 'http://smcp.dttjp.com' 'https://smcp.dttjp.com"bad' 'https://smcp.dttjp.com\bad' \
                  'https://smcp.dttjp.com bad' '' \
                  $'https://smcp.dttjp.com\n' $'https://smcp.dttjp.com\r' $'https://smcp.dttjp.com\r\nbad'; do
    if valid_public_url "$url_case"; then bad=1; fi
  done
  echo "$bad"
) 2>&1 )
check "shub.sh の valid_public_url も同じ許可/拒否 (bad=$out)" "$([[ "$out" == '0' ]] && echo 0 || echo 1)"

# 修正後の条件が 1 行で書かれている (壊れた *''* や $'...' の中の生改行が無い)
expected_url_line=$(cat <<'EOF'
  [[ "$u" == *'"'* || "$u" == *$'\\'* || "$u" == *$'\r'* || "$u" == *$'\n'* ]] && return 1
EOF
)
for s in hub.sh shub.sh; do
  check "$s の valid_public_url は引用符・バックスラッシュ・CR・LF を 1 行の条件で弾く" \
    "$(grep -qxF -- "$expected_url_line" "$HERE/$s" && echo 0 || echo 1)"
  check "$s に壊れた *''* が残っていない" \
    "$(grep -qF -- "*''*" "$HERE/$s" && echo 1 || echo 0)"
done

# ---- 非 root でも hub.sh status が動く ----
out=$(bash "$HERE/hub.sh" status 2>&1)
rc=$?
check "hub.sh status は非 root でも root エラーにならない (rc=$rc)" \
  "$([[ $rc -eq 0 ]] && not_contains "$out" 'root 権限が必要です' && echo 0 || echo 1)"

# ---- #54: 更新前のバックアップと失敗時の復元 ----
setup_update_env() { # setup_update_env <一時ディレクトリ>
  local t="$1"
  # shellcheck disable=SC2034 # 以下は hub.sh の関数が読むグローバル変数
  BIN_DIR="$t/bin" ETC_DIR="$t/etc" CONF_FILE="$t/etc/hub.toml" ENV_FILE="$t/etc/env"
  # shellcheck disable=SC2034
  VERSION_FILE="$t/etc/VERSION" BACKUP_ROOT="$t/backups" UNIT_FILE="$t/mcphub.service"
  mkdir -p "$BIN_DIR" "$ETC_DIR" "$t/data"
  printf 'old-mcphub\n' > "$BIN_DIR/mcphub"; chmod 755 "$BIN_DIR/mcphub"
  printf 'old-hubctl\n' > "$BIN_DIR/hubctl"; chmod 750 "$BIN_DIR/hubctl"
  printf 'old-db\n' > "$t/data/mcphub.db"; chmod 600 "$t/data/mcphub.db"
  printf 'old-wal\n' > "$t/data/mcphub.db-wal"; chmod 600 "$t/data/mcphub.db-wal"
  printf 'listen = "127.0.0.1:8080"\ndata_dir = "%s"\n' "$t/data" > "$CONF_FILE"; chmod 644 "$CONF_FILE"
  printf 'GEMINI_API_KEY=dummy\n' > "$ENV_FILE"; chmod 600 "$ENV_FILE"
  printf 'v0.1.0\n' > "$VERSION_FILE"
}

stub_update_fetch() { # 署名検証の代わりに新しいバイナリを置くスタブ
  mkdir -p "$1"
  printf 'new-mcphub\n' > "$1/mcphub"; chmod 755 "$1/mcphub"
  printf 'new-hubctl\n' > "$1/hubctl"; chmod 755 "$1/hubctl"
}

file_mode() { stat -c '%a' "$1" 2>/dev/null || printf '?' ; }
file_text() { tr -d '\r\n' < "$1" 2>/dev/null || true ; }

# 1) 更新成功: 停止 → バックアップ (700・DB/設定/env 含む) → 入れ替え
ud1=$(mktemp -d)
out=$( ( set -euo pipefail
  setup_update_env "$ud1"
  INSTALLED=1; VERSION="v0.2.9"; ASSUME_YES=1; NON_INTERACTIVE=1
  fetch_release_binaries() { stub_update_fetch "$1"; }
  systemd_available() { return 1; }
  stop_service() { echo stop >> "$ud1/calls"; return 0; }
  start_service() { echo start >> "$ud1/calls"; return 0; }
  do_update
) 2>&1 )
rc=$?
check "do_update 成功時は rc=0 (rc=$rc)" "$([[ $rc -eq 0 ]] && echo 0 || echo 1)"
check "do_update 成功時は新しいバイナリに入れ替わる" \
  "$([[ "$(file_text "$ud1/bin/mcphub")" == 'new-mcphub' && "$(file_text "$ud1/bin/hubctl")" == 'new-hubctl' ]] && echo 0 || echo 1)"
bdir=$(find "$ud1/backups" -mindepth 1 -maxdepth 1 -type d | head -n 1)
check "バックアップ先 (/var/backups/mcphub/<日時>) が作られる" "$([[ -n "$bdir" && -d "$bdir" ]] && echo 0 || echo 1)"
check "バックアップ元ディレクトリは 700 (実際: $(file_mode "$ud1/backups"))" "$([[ "$(file_mode "$ud1/backups")" == '700' ]] && echo 0 || echo 1)"
check "バックアップのディレクトリは 700 (実際: $(file_mode "$bdir"))" "$([[ "$(file_mode "$bdir")" == '700' ]] && echo 0 || echo 1)"
check "バックアップに前のバイナリがある" \
  "$([[ "$(file_text "$bdir/mcphub")" == 'old-mcphub' && "$(file_text "$bdir/hubctl")" == 'old-hubctl' ]] && echo 0 || echo 1)"
check "バックアップに DB と -wal がある" \
  "$([[ "$(file_text "$bdir/mcphub.db")" == 'old-db' && "$(file_text "$bdir/mcphub.db-wal")" == 'old-wal' ]] && echo 0 || echo 1)"
check "バックアップに設定と env がある" \
  "$([[ -f "$bdir/hub.toml" && -f "$bdir/env" ]] && echo 0 || echo 1)"
check "バックアップに backup.meta (600) がある" \
  "$([[ -f "$bdir/backup.meta" && "$(file_mode "$bdir/backup.meta")" == '600' ]] && echo 0 || echo 1)"
check "backup.meta に DB の所有者・権限が控えられている" \
  "$(grep -q '^mcphub.db|1|' "$bdir/backup.meta" && echo 0 || echo 1)"
check "成功時はサービス停止→再開の順に呼ばれる" \
  "$([[ "$(head -n 1 "$ud1/calls")" == 'stop' && "$(tail -n 1 "$ud1/calls")" == 'start' ]] && echo 0 || echo 1)"
check "成功時は VERSION が新しい版になる" "$([[ "$(file_text "$ud1/etc/VERSION")" == 'v0.2.9' ]] && echo 0 || echo 1)"
rm -rf "$ud1"

# 2) バックアップ失敗: 何も入れ替えずサービスを再開して exit 1
ud2=$(mktemp -d)
out=$( ( set -euo pipefail
  setup_update_env "$ud2"
  INSTALLED=1; VERSION="v0.2.9"; ASSUME_YES=1; NON_INTERACTIVE=1
  fetch_release_binaries() { stub_update_fetch "$1"; }
  : > "$ud2/not-a-dir"
  BACKUP_ROOT="$ud2/not-a-dir"
  systemd_available() { return 1; }
  stop_service() { echo stop >> "$ud2/calls"; return 0; }
  start_service() { echo start >> "$ud2/calls"; return 0; }
  do_update
) 2>&1 )
rc=$?
check "バックアップ失敗時は exit 1 (rc=$rc)" "$([[ $rc -eq 1 ]] && echo 0 || echo 1)"
check "バックアップ失敗時はバイナリを入れ替えない" \
  "$([[ "$(file_text "$ud2/bin/mcphub")" == 'old-mcphub' && "$(file_text "$ud2/bin/hubctl")" == 'old-hubctl' ]] && echo 0 || echo 1)"
check "バックアップ失敗時は DB も変わらない" \
  "$([[ "$(file_text "$ud2/data/mcphub.db")" == 'old-db' ]] && echo 0 || echo 1)"
check "バックアップ失敗時はサービスを再開する" "$(grep -q '^start$' "$ud2/calls" && echo 0 || echo 1)"
check "バックアップ失敗のメッセージを出す" "$(contains "$out" 'バックアップに失敗' && echo 0 || echo 1)"
rm -rf "$ud2"

# 3) 起動失敗: 止めてバイナリと DB を元に戻し、所有者・権限も戻す
ud3=$(mktemp -d)
out=$( ( set -euo pipefail
  setup_update_env "$ud3"
  INSTALLED=1; VERSION="v0.2.9"; ASSUME_YES=1; NON_INTERACTIVE=1
  fetch_release_binaries() { stub_update_fetch "$1"; }
  systemd_available() { return 1; }
  stop_service() { echo stop >> "$ud3/calls"; return 0; }
  start_count=0
  start_service() {
    start_count=$((start_count + 1))
    echo "start$start_count" >> "$ud3/calls"
    if [[ "$start_count" -eq 1 ]]; then
      # 新しいバイナリが起動時に DB を書き換えた (まだ起動失敗) 状況をまねる
      printf 'new-db\n' > "$ud3/data/mcphub.db"
      printf 'new-shm\n' > "$ud3/data/mcphub.db-shm"
      chmod 644 "$ud3/data/mcphub.db"
      return 1
    fi
    return 0
  }
  do_update
) 2>&1 )
rc=$?
check "起動失敗時は exit 1 (rc=$rc)" "$([[ $rc -eq 1 ]] && echo 0 || echo 1)"
check "起動失敗時は元のバイナリに戻る" \
  "$([[ "$(file_text "$ud3/bin/mcphub")" == 'old-mcphub' && "$(file_text "$ud3/bin/hubctl")" == 'old-hubctl' ]] && echo 0 || echo 1)"
check "起動失敗時は元の DB に戻る" "$([[ "$(file_text "$ud3/data/mcphub.db")" == 'old-db' ]] && echo 0 || echo 1)"
check "起動失敗時は元の -wal に戻り、新しくできた -shm は消える" \
  "$([[ "$(file_text "$ud3/data/mcphub.db-wal")" == 'old-wal' && ! -e "$ud3/data/mcphub.db-shm" ]] && echo 0 || echo 1)"
check "起動失敗時は DB の権限も 600 に戻る (実際: $(file_mode "$ud3/data/mcphub.db"))" \
  "$([[ "$(file_mode "$ud3/data/mcphub.db")" == '600' ]] && echo 0 || echo 1)"
check "起動失敗時はバイナリの権限も戻る (hubctl: $(file_mode "$ud3/bin/hubctl"))" \
  "$([[ "$(file_mode "$ud3/bin/hubctl")" == '750' ]] && echo 0 || echo 1)"
check "起動失敗時は設定と env の権限も戻る" \
  "$([[ "$(file_mode "$ud3/etc/hub.toml")" == '644' && "$(file_mode "$ud3/etc/env")" == '600' ]] && echo 0 || echo 1)"
check "起動失敗時は復元の前にサービスを止める (stop が 2 回以上: $(grep -c '^stop$' "$ud3/calls"))" \
  "$([[ "$(grep -c '^stop$' "$ud3/calls")" -ge 2 ]] && echo 0 || echo 1)"
check "起動失敗時は前の版で起動し直す (start が 2 回: $(grep -c '^start' "$ud3/calls"))" \
  "$([[ "$(grep -c '^start' "$ud3/calls")" -eq 2 ]] && echo 0 || echo 1)"
check "起動失敗のロールバックをメッセージで伝える" \
  "$(contains "$out" '元の DB・設定に戻しました' && echo 0 || echo 1)"
check "ロールバック時も VERSION は古いまま" "$([[ "$(file_text "$ud3/etc/VERSION")" == 'v0.1.0' ]] && echo 0 || echo 1)"
rm -rf "$ud3"

# 4) stop_service: 止まったことを確認して成功 / 止まらなければ失敗
ud4=$(mktemp -d)
mkdir -p "$ud4/bin"
cat > "$ud4/bin/systemctl" <<'EOS'
#!/usr/bin/env bash
state="$FAKE_SYSTEMD_STATE"
case "$1" in
  stop) printf 'inactive\n' > "$state" ;;
  is-active) [[ "$(cat "$state" 2>/dev/null)" == active ]] ;;
  *) exit 0 ;;
esac
EOS
chmod +x "$ud4/bin/systemctl"
out=$( ( systemd_available() { return 0; }; PATH="$ud4/bin:$PATH"; FAKE_SYSTEMD_STATE="$ud4/state"; export FAKE_SYSTEMD_STATE; printf 'active\n' > "$ud4/state"; stop_service ) 2>&1 )
rc=$?
check "stop_service は止まって inactive を確認できたら rc=0 (rc=$rc)" "$([[ $rc -eq 0 && "$(cat "$ud4/state")" == 'inactive' ]] && echo 0 || echo 1)"
out=$( ( systemd_available() { return 0; }; sleep() { :; }; systemctl() { [[ "$1" == 'is-active' ]]; }; stop_service ) 2>&1 )
rc=$?
check "stop_service は止まらないと rc=1 (rc=$rc)" "$([[ $rc -eq 1 ]] && echo 0 || echo 1)"
check "stop_service は止まらないときエラーを出す" "$(contains "$out" '停止できませんでした' && echo 0 || echo 1)"
rm -rf "$ud4"

# ---- #53: リリース署名 (Ed25519) の検証 ----
# 固定公開鍵が internal/selfupdate/selfupdate.go の DefaultPubKey と update.ps1 の両方で同じこと
src_key=$(grep -o 'DefaultPubKey = "[0-9a-f]*"' "$HERE/../internal/selfupdate/selfupdate.go" | grep -o '[0-9a-f]\{64\}' | head -n 1)
check "RELEASE_PUBKEY_HEX は selfupdate.go の DefaultPubKey と同じ ($src_key)" \
  "$([[ -n "$src_key" && "$RELEASE_PUBKEY_HEX" == "$src_key" ]] && echo 0 || echo 1)"
check "update.ps1 の固定公開鍵も DefaultPubKey と同じ" \
  "$(grep -q "$src_key" "$HERE/../deploy/windows/update.ps1" && echo 0 || echo 1)"

sign_sums_file() { # sign_sums_file <リリースディレクトリ> <鍵 pem>
  local r="$1" key="$2"
  openssl pkeyutl -sign -rawin -inkey "$key" -in "$r/SHA256SUMS.txt" -out "$r/sig.bin" 2>/dev/null
  od -An -tx1 -v "$r/sig.bin" | tr -d ' \n' > "$r/SHA256SUMS.txt.sig"
  rm -f "$r/sig.bin"
}

make_signed_release() { # make_signed_release <リリースディレクトリ> -> 公開鍵 hex を <dir>.pub に書く
  local r="$1" key="$1.key"
  mkdir -p "$r"
  printf 'new-mcphub\n' > "$r/mcphub"
  printf 'new-hubctl\n' > "$r/hubctl"
  (cd "$r" && sha256sum mcphub hubctl > SHA256SUMS.txt)
  openssl genpkey -algorithm ed25519 -out "$key" 2>/dev/null
  sign_sums_file "$r" "$key"
  openssl pkey -in "$key" -pubout -outform DER 2>/dev/null | tail -c 32 | od -An -tx1 -v | tr -d ' \n' > "$r.pub"
}

# リリースのフィクスチャを固定 URL (スタブの download_file) から取るようにして fetch_release_binaries を呼ぶ
run_fetch() { # run_fetch <リリースディレクトリ> <出力先> [OPENSSL_BIN]
  local rel="$1" outdir="$2" ossl="${3:-openssl}"
  # shellcheck disable=SC2034 # 以下は hub.sh の関数が読むグローバル変数
  ( set -euo pipefail
    RELEASE_FIXTURE="$rel"; RELEASE_PUBKEY_HEX="$(cat "$rel.pub")"; OPENSSL_BIN="$ossl"
    : "$OPENSSL_BIN"
    release_base() { printf '%s' "$RELEASE_FIXTURE"; }
    download_file() {
      local name="${1##*/}"
      if [[ ! -f "$RELEASE_FIXTURE/$name" ]]; then
        err "ダウンロードに失敗しました (HTTP 404): $1"
        exit 1
      fi
      cp "$RELEASE_FIXTURE/$name" "$2"
    }
    mkdir -p "$outdir"
    fetch_release_binaries "$outdir"
  ) 2>&1
}

sd=$(mktemp -d)
make_signed_release "$sd/rel"
out=$(run_fetch "$sd/rel" "$sd/ok"); rc=$?
check "正しい署名なら fetch_release_binaries は成功 (rc=$rc)" "$([[ $rc -eq 0 ]] && echo 0 || echo 1)"
check "署名検証 OK のメッセージを出す" "$(contains "$out" 'Ed25519 署名を確認' && echo 0 || echo 1)"
check "正しい署名ならバイナリを取得できる" \
  "$([[ "$(file_text "$sd/ok/mcphub")" == 'new-mcphub' && "$(file_text "$sd/ok/hubctl")" == 'new-hubctl' ]] && echo 0 || echo 1)"

# 署名なし
cp -r "$sd/rel" "$sd/nosig" && cp "$sd/rel.pub" "$sd/nosig.pub" && rm -f "$sd/nosig/SHA256SUMS.txt.sig"
out=$(run_fetch "$sd/nosig" "$sd/nosig-out"); rc=$?
check "署名なしは失敗 (rc=$rc)" "$([[ $rc -ne 0 ]] && echo 0 || echo 1)"
check "署名なしは署名ファイル (SHA256SUMS.txt.sig) が取れないと伝える" \
  "$(contains "$out" 'SHA256SUMS.txt.sig' && echo 0 || echo 1)"
check "署名なしではバイナリを置かない" "$([[ ! -e "$sd/nosig-out/hubctl" ]] && echo 0 || echo 1)"

# 署名なし (validate 単体: 署名ファイルが存在しなければ明確に失敗)
out=$( ( verify_release_signature "$sd/rel/SHA256SUMS.txt" "$sd/no-sig-file" "$(cat "$sd/rel.pub")" ) 2>&1 ); rc=$?
check "verify_release_signature は署名ファイル無しで失敗 (rc=$rc)" "$([[ $rc -ne 0 ]] && echo 0 || echo 1)"
check "verify_release_signature は署名ファイルが無いと伝える" "$(contains "$out" '署名ファイルがありません' && echo 0 || echo 1)"

# 署名の改ざん
cp -r "$sd/rel" "$sd/badsig" && cp "$sd/rel.pub" "$sd/badsig.pub"
printf '%0128d\n' 0 > "$sd/badsig/SHA256SUMS.txt.sig"
out=$(run_fetch "$sd/badsig" "$sd/badsig-out"); rc=$?
check "署名の改ざんは失敗 (rc=$rc)" "$([[ $rc -ne 0 ]] && echo 0 || echo 1)"
check "署名の改ざんは署名検証の失敗と伝える" "$(contains "$out" '署名の検証に失敗' && echo 0 || echo 1)"

# 一覧の改ざん (署名後に SHA256SUMS.txt を書き換え)
cp -r "$sd/rel" "$sd/badlist" && cp "$sd/rel.pub" "$sd/badlist.pub"
printf '\n' >> "$sd/badlist/SHA256SUMS.txt"
out=$(run_fetch "$sd/badlist" "$sd/badlist-out"); rc=$?
check "一覧の改ざんは失敗 (rc=$rc)" "$([[ $rc -ne 0 ]] && echo 0 || echo 1)"
check "一覧の改ざんは署名検証の失敗と伝える" "$(contains "$out" '署名の検証に失敗' && echo 0 || echo 1)"

# バイナリの改ざん (署名済み一覧と中身が違う)
cp -r "$sd/rel" "$sd/badbin" && cp "$sd/rel.pub" "$sd/badbin.pub"
printf 'evil\n' > "$sd/badbin/mcphub"
out=$(run_fetch "$sd/badbin" "$sd/badbin-out"); rc=$?
check "バイナリの改ざんは失敗 (rc=$rc)" "$([[ $rc -ne 0 ]] && echo 0 || echo 1)"
check "バイナリの改ざんは SHA-256 不一致と伝える" "$(contains "$out" 'SHA-256 が一致しません' && echo 0 || echo 1)"

# ハッシュ一覧に無いファイル (hubctl を一覧から消して署名し直す)
cp -r "$sd/rel" "$sd/missing" && cp "$sd/rel.pub" "$sd/missing.pub"
(cd "$sd/missing" && sha256sum mcphub > SHA256SUMS.txt)
sign_sums_file "$sd/missing" "$sd/rel.key"
out=$(run_fetch "$sd/missing" "$sd/missing-out"); rc=$?
check "一覧に無いファイルは失敗 (rc=$rc)" "$([[ $rc -ne 0 ]] && echo 0 || echo 1)"
check "一覧に無いファイルはハッシュ一覧に無いと伝える" "$(contains "$out" 'ありません' && contains "$out" 'ハッシュ一覧' && echo 0 || echo 1)"

# 検証手段なし (openssl が無い / 3.0 未満)
out=$(run_fetch "$sd/rel" "$sd/nossl-out" "$sd/no-such-openssl"); rc=$?
check "openssl が無ければ失敗 (rc=$rc)" "$([[ $rc -ne 0 ]] && echo 0 || echo 1)"
check "openssl が無いとき検証手段なしと伝える" "$(contains "$out" '検証手段なし' && echo 0 || echo 1)"
cat > "$sd/old-openssl" <<'EOS'
#!/usr/bin/env bash
if [[ "$1" == 'version' ]]; then echo 'OpenSSL 1.1.1f  31 Mar 2020'; exit 0; fi
exit 1
EOS
chmod +x "$sd/old-openssl"
out=$(run_fetch "$sd/rel" "$sd/oldssl-out" "$sd/old-openssl"); rc=$?
check "OpenSSL 1.1 しかなければ失敗 (rc=$rc)" "$([[ $rc -ne 0 ]] && echo 0 || echo 1)"
check "OpenSSL 1.1 のとき検証手段なしと伝える" "$(contains "$out" '検証手段なし' && echo 0 || echo 1)"

# 署名が悪いときは do_update も do_install も何も入れ替えず exit 1
du5=$(mktemp -d)
out=$( ( set -euo pipefail
  setup_update_env "$du5"
  INSTALLED=1; VERSION="v0.2.9"; ASSUME_YES=1; NON_INTERACTIVE=1
  : "$ASSUME_YES" "$NON_INTERACTIVE"
  RELEASE_FIXTURE="$sd/badsig"; RELEASE_PUBKEY_HEX="$(cat "$sd/rel.pub")"
  release_base() { printf '%s' "$RELEASE_FIXTURE"; }
  download_file() { local name="${1##*/}"; cp "$RELEASE_FIXTURE/$name" "$2"; }
  systemd_available() { return 1; }
  stop_service() { echo stop >> "$du5/calls"; return 0; }
  start_service() { echo start >> "$du5/calls"; return 0; }
  do_update
) 2>&1 )
rc=$?
check "改ざんされたリリースでは do_update は exit 1 (rc=$rc)" "$([[ $rc -eq 1 ]] && echo 0 || echo 1)"
check "改ざんされたリリースではバイナリを入れ替えない" \
  "$([[ "$(file_text "$du5/bin/mcphub")" == 'old-mcphub' ]] && echo 0 || echo 1)"
check "改ざんされたリリースでは DB も変わらない" \
  "$([[ "$(file_text "$du5/data/mcphub.db")" == 'old-db' ]] && echo 0 || echo 1)"
check "署名で止まったときはサービスを止めていない" "$([[ ! -e "$du5/calls" ]] && echo 0 || echo 1)"
rm -rf "$du5"

du6=$(mktemp -d)
out=$( ( set -euo pipefail
  INSTALLED=0
  BIN_DIR="$du6/bin"; ETC_DIR="$du6/etc"; CONF_FILE="$du6/etc/hub.toml"; ENV_FILE="$du6/etc/env"; VERSION_FILE="$du6/etc/VERSION"; UNIT_FILE="$du6/mcphub.service"
  VERSION="v0.2.9"; NON_INTERACTIVE=1
  : "$UNIT_FILE" "$NON_INTERACTIVE"
  RELEASE_FIXTURE="$sd/badsig"; RELEASE_PUBKEY_HEX="$(cat "$sd/rel.pub")"
  release_base() { printf '%s' "$RELEASE_FIXTURE"; }
  download_file() { local name="${1##*/}"; cp "$RELEASE_FIXTURE/$name" "$2"; }
  do_install
) 2>&1 )
rc=$?
check "改ざんされたリリースでは do_install は exit 1 (rc=$rc)" "$([[ $rc -eq 1 ]] && echo 0 || echo 1)"
check "改ざんされたリリースでは install はバイナリを置かない" "$([[ ! -e "$du6/bin/mcphub" ]] && echo 0 || echo 1)"
rm -rf "$du6" "$sd"

# ---- #63: パイプ stdin (curl | bash) でも stderr が消えない・質問に案内文が出る ----
# 旧 setup_stdin は `exec 3</dev/tty 2>/dev/null` で stderr をシェル全体で /dev/null に
# 固定してしまい、プロンプト・案内文・注意が出なくなっていた。
tty_ask=$(mktemp)
printf 'https://hub.example.com\n' > "$tty_ask"
out=$( ( set +e
  NON_INTERACTIVE=0; INTERACTIVE=1; TTY_FD=0; TTY_DEV="$tty_ask"
  setup_stdin </dev/null
  ans=$(ask "テストURL" "https://default.example.com")
  printf 'ANS=[%s]\n' "$ans" >&2
  warn "注意テスト"
) 2>&1 )
rc=$?
check "setup_stdin は fd 3 を開いても stderr を消さない" "$([[ $rc -eq 0 ]] && contains "$out" '注意テスト' && echo 0 || echo 1)"
check "setup_stdin はパイプ stdin でも fd 3 (TTY) から回答を読める" "$(contains "$out" 'ANS=[https://hub.example.com]' && echo 0 || echo 1)"
check "setup_stdin のあと ask の案内文 (プロンプト) が出る" "$(contains "$out" 'テストURL' && contains "$out" 'Enter だけ押すと既定値' && echo 0 || echo 1)"

# Enter だけ押すと既定値が使われる
tty_def=$(mktemp)
printf '\n' > "$tty_def"
out=$( ( set +e
  NON_INTERACTIVE=0; INTERACTIVE=1; TTY_FD=0; TTY_DEV="$tty_def"
  setup_stdin </dev/null
  ans=$(ask "URL" "https://def.example.com")
  printf 'DEF=[%s]\n' "$ans" >&2
) 2>&1 )
check "ask は Enter だけで [ ] の既定値を返す" "$(contains "$out" 'DEF=[https://def.example.com]' && echo 0 || echo 1)"

# confirm の案内文と [Y/n] / [y/N] の表示
tty_yes=$(mktemp)
printf 'y\n' > "$tty_yes"
out=$( ( set +e
  NON_INTERACTIVE=0; INTERACTIVE=1; ASSUME_YES=0; TTY_FD=0; TTY_DEV="$tty_yes"
  setup_stdin </dev/null
  if confirm "続行テスト" y; then printf 'CONFIRMED=yes\n' >&2; fi
) 2>&1 )
check "confirm は案内文と [Y/n] を表示する" "$(contains "$out" '続行テスト' && contains "$out" '[Y/n]' && contains "$out" 'Enter' && echo 0 || echo 1)"
check "confirm は y で成功する" "$(contains "$out" 'CONFIRMED=yes' && echo 0 || echo 1)"

tty_no=$(mktemp)
printf '\n' > "$tty_no"
out=$( ( set +e
  NON_INTERACTIVE=0; INTERACTIVE=1; ASSUME_YES=0; TTY_FD=0; TTY_DEV="$tty_no"
  setup_stdin </dev/null
  if confirm "元に戻せません" n; then printf 'PURGED=yes\n' >&2; else printf 'PURGED=no\n' >&2; fi
) 2>&1 )
check "confirm n 既定は Enter だけで中止 (PURGED=no)" "$(contains "$out" 'PURGED=no' && contains "$out" '[y/N]' && echo 0 || echo 1)"

# wait_enter の待機表示と EOF の扱い
tty_enter=$(mktemp)
printf '\n' > "$tty_enter"
out=$( ( set +e
  NON_INTERACTIVE=0; INTERACTIVE=1; TTY_FD=0; TTY_DEV="$tty_enter"
  setup_stdin </dev/null
  if wait_enter "テスト待機表示..."; then printf 'WAITED=yes\n' >&2; fi
) 2>&1 )
check "wait_enter は待機表示を出して Enter を待つ" "$(contains "$out" 'テスト待機表示...' && contains "$out" 'WAITED=yes' && echo 0 || echo 1)"

tty_eof=$(mktemp)
out=$( ( set +e
  NON_INTERACTIVE=0; INTERACTIVE=1; TTY_FD=0; TTY_DEV="$tty_eof"
  setup_stdin </dev/null
  if wait_enter "待機EOF"; then printf 'WAITED=yes\n' >&2; else printf 'WAITED=no\n' >&2; fi
) 2>&1 )
check "wait_enter は EOF で 1 を返す (WAITED=no)" "$(contains "$out" 'WAITED=no' && echo 0 || echo 1)"
rm -f "$tty_ask" "$tty_def" "$tty_yes" "$tty_no" "$tty_enter" "$tty_eof"

# ソースに stderr をシェル全体で固定する exec リダイレクトが残っていない (コメントを除く)
check "hub.sh に stderr を固定する exec 3<... 2>/dev/null が無い" \
  "$(grep -v '^[[:space:]]*#' "$HERE/hub.sh" | grep -Eq '\]\][[:space:]]*&&[[:space:]]*exec 3<.*2>/dev/null' && echo 1 || echo 0)"

# ---- ステップごとの案内文 (install / update / remove) ----
check "hub.sh にインストール手順の案内 ([1/6]〜[6/6]) がある" \
  "$(contains "$(< "$HERE/hub.sh")" '[1/6]' && contains "$(< "$HERE/hub.sh")" '[6/6]' && echo 0 || echo 1)"
check "hub.sh に更新確認の案内 (y を入力して Enter) がある" \
  "$(contains "$(< "$HERE/hub.sh")" '続行するには y を入力して Enter' && echo 0 || echo 1)"
check "install.sh は開始の案内文を出す" \
  "$(contains "$(bash "$HERE/install.sh" --help 2>&1)" 'MCP Hub インストールスクリプト' && echo 0 || echo 1)"
check "update.sh は開始の案内文を出す" \
  "$(contains "$(bash "$HERE/update.sh" --help 2>&1)" 'MCP Hub 更新スクリプト' && echo 0 || echo 1)"
check "remove.sh は開始の案内文を出す" \
  "$(contains "$(bash "$HERE/remove.sh" --help 2>&1)" 'MCP Hub 削除スクリプト' && echo 0 || echo 1)"


# ---- Suzume: v0.3.0-Suzume.1 の旧 DB 名 (mcphub.db) を v0.3.0-Suzume.2 で smcphub.db へ移す ----
# 1) 直接: mcphub.db (+ -wal / -shm) が smcphub.db へ移り、中身と権限 600 が保たれる。data_dir の外は触らない
mig1=$(mktemp -d)
printf 'legacy-db\n' > "$mig1/mcphub.db"; chmod 600 "$mig1/mcphub.db"
printf 'legacy-wal\n' > "$mig1/mcphub.db-wal"; chmod 600 "$mig1/mcphub.db-wal"
printf 'legacy-shm\n' > "$mig1/mcphub.db-shm"; chmod 600 "$mig1/mcphub.db-shm"
mkdir -p "$mig1/other"
printf 'leave-me\n' > "$mig1/other/mcphub.db"
out=$( ( source "$HERE/shub.sh"; set +euo pipefail; trap - EXIT
  SERVICE_USER=""
  migrate_legacy_db_name "$mig1"
) 2>&1 ); rc=$?
check "migrate_legacy_db_name は旧 DB 名を移して rc=0 (rc=$rc)" "$([[ $rc -eq 0 ]] && echo 0 || echo 1)"
check "mcphub.db は smcphub.db へ移っている" \
  "$([[ ! -e "$mig1/mcphub.db" && "$(file_text "$mig1/smcphub.db")" == 'legacy-db' ]] && echo 0 || echo 1)"
check "mcphub.db-wal は smcphub.db-wal へ移っている" \
  "$([[ ! -e "$mig1/mcphub.db-wal" && "$(file_text "$mig1/smcphub.db-wal")" == 'legacy-wal' ]] && echo 0 || echo 1)"
check "mcphub.db-shm は smcphub.db-shm へ移っている" \
  "$([[ ! -e "$mig1/mcphub.db-shm" && "$(file_text "$mig1/smcphub.db-shm")" == 'legacy-shm' ]] && echo 0 || echo 1)"
check "移した DB の権限は 600 (実際: $(file_mode "$mig1/smcphub.db") / $(file_mode "$mig1/smcphub.db-wal"))" \
  "$([[ "$(file_mode "$mig1/smcphub.db")" == '600' && "$(file_mode "$mig1/smcphub.db-wal")" == '600' ]] && echo 0 || echo 1)"
check "移行したことを info で伝える" "$(contains "$out" '旧 DB 名 (mcphub.db) を smcphub.db へ自動移行しました' && echo 0 || echo 1)"
check "data_dir の外 (other/mcphub.db) には触れない" \
  "$([[ "$(file_text "$mig1/other/mcphub.db")" == 'leave-me' ]] && echo 0 || echo 1)"
rm -rf "$mig1"

# 2) smcphub.db が既にあるときは移さない (上書きしない)
mig2=$(mktemp -d)
printf 'old\n' > "$mig2/mcphub.db"; chmod 600 "$mig2/mcphub.db"
printf 'current\n' > "$mig2/smcphub.db"; chmod 600 "$mig2/smcphub.db"
out=$( ( source "$HERE/shub.sh"; set +euo pipefail; trap - EXIT
  SERVICE_USER=""
  migrate_legacy_db_name "$mig2"
) 2>&1 ); rc=$?
check "smcphub.db があるときは移さない (rc=$rc)" "$([[ $rc -eq 0 ]] && echo 0 || echo 1)"
check "smcphub.db の中身はそのまま" "$([[ "$(file_text "$mig2/smcphub.db")" == 'current' ]] && echo 0 || echo 1)"
check "mcphub.db もそのまま残る" "$([[ "$(file_text "$mig2/mcphub.db")" == 'old' ]] && echo 0 || echo 1)"
rm -rf "$mig2"

# 3) do_update (v0.3.0-Suzume.1 -> v0.3.0-Suzume.2): サービス停止中に移行し、バックアップにも旧 DB が残る
udm=$(mktemp -d)
mkdir -p "$udm/bin" "$udm/etc" "$udm/data" "$udm/backups"
printf 'old-smcphub\n' > "$udm/bin/smcphub"; chmod 755 "$udm/bin/smcphub"
printf 'old-shubctl\n' > "$udm/bin/shubctl"; chmod 750 "$udm/bin/shubctl"
printf 'v0.3.0-Suzume.1\n' > "$udm/etc/VERSION"
printf 'listen = "127.0.0.1:8797"\ndata_dir = "%s"\n' "$udm/data" > "$udm/etc/hub.toml"; chmod 644 "$udm/etc/hub.toml"
printf 'LEGACY_DB\n' > "$udm/data/mcphub.db"; chmod 600 "$udm/data/mcphub.db"
printf 'LEGACY_WAL\n' > "$udm/data/mcphub.db-wal"; chmod 600 "$udm/data/mcphub.db-wal"
out=$( ( source "$HERE/shub.sh"; set +euo pipefail; trap - EXIT
  BIN_DIR="$udm/bin"; ETC_DIR="$udm/etc"; CONF_FILE="$udm/etc/hub.toml"; ENV_FILE="$udm/etc/env"
  VERSION_FILE="$udm/etc/VERSION"; BACKUP_ROOT="$udm/backups"; UNIT_FILE="$udm/smcphub.service"; SERVICE_USER=""
  VERSION="v0.3.0-Suzume.2"; NON_INTERACTIVE=1; ASSUME_YES=1
  fetch_release_binaries() { mkdir -p "$1"; printf 'new-smcphub\n' > "$1/smcphub"; chmod 755 "$1/smcphub"; printf 'new-shubctl\n' > "$1/shubctl"; chmod 755 "$1/shubctl"; }
  systemd_available() { return 1; }
  stop_service() { echo stop >> "$udm/calls"; return 0; }
  start_service() { echo start >> "$udm/calls"; return 0; }
  do_update
) 2>&1 ); rc=$?
check "do_update (.1 -> .2) は rc=0 (rc=$rc)" "$([[ $rc -eq 0 ]] && echo 0 || echo 1)"
check "do_update が旧 DB を smcphub.db へ移している" \
  "$([[ ! -e "$udm/data/mcphub.db" && "$(file_text "$udm/data/smcphub.db")" == 'LEGACY_DB' ]] && echo 0 || echo 1)"
check "do_update が -wal も smcphub.db-wal へ移している" \
  "$([[ ! -e "$udm/data/mcphub.db-wal" && "$(file_text "$udm/data/smcphub.db-wal")" == 'LEGACY_WAL' ]] && echo 0 || echo 1)"
check "移行後の smcphub.db は権限 600 (実際: $(file_mode "$udm/data/smcphub.db"))" \
  "$([[ "$(file_mode "$udm/data/smcphub.db")" == '600' ]] && echo 0 || echo 1)"
check "do_update は移行を info で伝える" \
  "$(contains "$out" '旧 DB 名 (mcphub.db) を smcphub.db へ自動移行しました' && echo 0 || echo 1)"
bdir=$(find "$udm/backups" -mindepth 1 -maxdepth 1 -type d | head -n 1)
check "バックアップに移行前の mcphub.db が残る" \
  "$([[ -n "$bdir" && "$(file_text "$bdir/mcphub.db")" == 'LEGACY_DB' ]] && echo 0 || echo 1)"
check "サービスは停止 → 再開の順 (calls: $(tr '\n' ' ' < "$udm/calls" 2>/dev/null))" \
  "$([[ "$(head -n 1 "$udm/calls" 2>/dev/null)" == 'stop' && "$(tail -n 1 "$udm/calls" 2>/dev/null)" == 'start' ]] && echo 0 || echo 1)"
rm -rf "$udm"

# 4) 起動に失敗したら、移した DB を旧名 (mcphub.db) に戻し、smcphub.db を消す
udr=$(mktemp -d)
mkdir -p "$udr/bin" "$udr/etc" "$udr/data" "$udr/backups"
printf 'old-smcphub\n' > "$udr/bin/smcphub"; chmod 755 "$udr/bin/smcphub"
printf 'old-shubctl\n' > "$udr/bin/shubctl"; chmod 750 "$udr/bin/shubctl"
printf 'v0.3.0-Suzume.1\n' > "$udr/etc/VERSION"
printf 'listen = "127.0.0.1:8797"\ndata_dir = "%s"\n' "$udr/data" > "$udr/etc/hub.toml"; chmod 644 "$udr/etc/hub.toml"
printf 'LEGACY_DB\n' > "$udr/data/mcphub.db"; chmod 600 "$udr/data/mcphub.db"
out=$( ( source "$HERE/shub.sh"; set +euo pipefail; trap - EXIT
  BIN_DIR="$udr/bin"; ETC_DIR="$udr/etc"; CONF_FILE="$udr/etc/hub.toml"; ENV_FILE="$udr/etc/env"
  VERSION_FILE="$udr/etc/VERSION"; BACKUP_ROOT="$udr/backups"; UNIT_FILE="$udr/smcphub.service"; SERVICE_USER=""
  VERSION="v0.3.0-Suzume.2"; NON_INTERACTIVE=1; ASSUME_YES=1
  fetch_release_binaries() { mkdir -p "$1"; printf 'new-smcphub\n' > "$1/smcphub"; chmod 755 "$1/smcphub"; printf 'new-shubctl\n' > "$1/shubctl"; chmod 755 "$1/shubctl"; }
  systemd_available() { return 1; }
  stop_service() { return 0; }
  start_n=0
  start_service() {
    start_n=$((start_n + 1))
    if [[ "$start_n" -eq 1 ]]; then return 1; fi
    return 0
  }
  do_update
) 2>&1 ); rc=$?
check "起動失敗時 (旧 DB 移行後) は rc=1 (rc=$rc)" "$([[ $rc -eq 1 ]] && echo 0 || echo 1)"
check "起動失敗時は mcphub.db に戻り smcphub.db は消える" \
  "$([[ "$(file_text "$udr/data/mcphub.db")" == 'LEGACY_DB' && ! -e "$udr/data/smcphub.db" ]] && echo 0 || echo 1)"
check "起動失敗時は旧バイナリに戻る" \
  "$([[ "$(file_text "$udr/bin/smcphub")" == 'old-smcphub' ]] && echo 0 || echo 1)"
rm -rf "$udr"

if [[ "$FAILS" -ne 0 ]]; then
  echo "FAILED: $FAILS 件" >&2
  exit 1
fi
echo "ALL OK: hub.sh tests"
