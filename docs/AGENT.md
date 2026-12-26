# Hubとエージェントの取り決め

認証は端末トークン(Authorization: Bearer)。登録は POST /api/v1/pairing {kind: device} → 持ち主が承認 → poll_secret でトークンを受け取る。
エージェント本体は `cmd/mcphub-agent`(windows/amd64 exe。Windows 用の実装は `*_windows.go`)。

## 流れ
1. heartbeat を agent_offline_stop_sec より短い間隔で送る。途切れるとHubはそのPCへの依頼を断る。
   応答の `stopped: true` を受けたら、即座に画面操作を止める(実行中の画面系ジョブは cancel で止まる)。
2. poll を繰り返す。応答は {jobs: [{id, kind, args, timeout_sec}], cancel: [job_id]} か 204。
3. 仕事ごとに events を送る: {seq, state?, stream?: stdout|stderr, data?(base64), exit_code?}。seq は1から。
   終わりは state = succeeded / failed / cancelled / unknown。
4. 直接転送(file_push / file_pull)は、ジョブに紐づいた本文のエンドポイントで生のバイト列を流す(下記)。

## 画面全体の撮影
`screenshot` の `window_id` には、ウィンドウの ID のほかに画面全体の指定が使える。

| window_id | 撮る範囲 |
|---|---|
| `screen` | 主モニタ全体 (GetDC(0) + BitBlt) |
| `screen:all` | 全モニタをあわせた仮想デスクトップ (SM_XVIRTUALSCREEN ほか) |
| `monitor:<n>` | n 番目のモニタ (0 から。範囲外は `not_found`、番号でなければ `bad_args`) |

- 返す Capture (`capture_id`, `rect`, `mime_type`, PNG/JPEG) はウィンドウ撮影と同じ。`rect` は仮想デスクトップ座標 (主モニタの左上が 0,0。左・上のモニタは負の座標)。上限は 16384x16384 かつ 64M 画素。
- `secure_desktop` (UAC の確認画面・ロック画面) のときは、どの撮影指定でも拒否する。
- 画面全体の撮影は見るだけ。入力 (`input` / `window_state`) には使えない (`bad_args`)。

## kind と args、成功時の stdout
| kind | args | stdout(JSON) |
|---|---|---|
| windows | なし | Window の配列 |
| screenshot | window_id (ウィンドウID、または画面全体: screen / screen:all / monitor:0) | Capture |
| input | window_id, capture_id と Input の各項目 | {} |
| window_state | window_id, action, x?, y?, width?, height? | {} |
| command | command, cwd, elevated | 生の出力(JSONでなくてよい) |
| file_read | path, max_bytes | {type:"dir", entries:[{name,dir,size,modified}]} か {type:"file", size, sha256, data_base64} |
| file_write | path, data(base64), if_match | {sha256, size} |
| file_delete | path | {} |
| file_push | path, max_bytes | {sha256, size}(Hub が最終的な stdout を {file_id, name, size, sha256} に置き換える) |
| file_pull | path, if_match, size, sha256, max_bytes | {sha256, size} |

失敗時は stderr に {code, message}。code:
stale_capture, obscured, secure_desktop, not_found, conflict, too_large, path_mismatch,
bad_args(引数・座標・キー名が不正), stopped(PC側で停止中), offline(Hubと一定時間つながらない),
permission_denied, elevation_failed(通常権限で起動できず、昇格はしない), timeout, cancelled, unsupported。

## 共有ファイルとPCの直接転送
JSON に base64 で載せず、生のバイト列をストリームで流す。どちらも端末トークン + ジョブの紐付け
(そのジョブの device_id と running 状態)+ 権限の再確認 + サイズ上限 + SHA-256 照合で守る。

### PC → Hub (file_push)
1. 依頼側(AI/持ち主): `POST /api/v1/devices/{id}/file-push` `{path, name?}` → 202 `{job_id, state, approval_id?}`。
   権限: device.view + file.write(共有ファイル) + file.read(PCのそのパス)。
2. エージェント: `PUT /agent/v1/jobs/{job_id}/content` にファイルのバイト列をそのまま流す(Content-Length はファイルのサイズ)。
   Hub は `data/files/xfer-<job_id>` に一時保存し、SHA-256 とサイズを記録する。二度目は 409。
3. エージェント: 最終イベントで `state: succeeded` と stdout `{sha256, size}` を送る。
   Hub は受信した本文の SHA-256・サイズと突き合わせ、一致したら共有ファイルとして確定する(不一致なら failed)。
   確定後の `GET /api/v1/jobs/{id}` の stdout は `{"file_id","name","size","sha256"}`。
4. 上限は settings の `transfer_max_bytes`。エージェントは転送前にサイズを確認し、超えたら `too_large`。

### Hub → PC (file_pull)
1. 依頼側: `POST /api/v1/devices/{id}/file-pull` `{file_id, path, if_match?}` → 202 `{job_id, state, approval_id?}`。
   権限: device.view + file.write(PCのそのパス)。共有ファイルは file.read で読めるもの
   (メールの添付として受け取った相手は file.read がなくても読める。明示の拒否・緊急停止・無効化は効く)。
2. エージェント: `GET /agent/v1/jobs/{job_id}/content` で本文を取る(200 / 404 / 409 / 403)。
   保存先の実パス確認と if_match の事前確認をしてから取得し、一時ファイルに書いて SHA-256 とサイズを照合、
   一致したら作成(if_match が空なら新規作成のみ)またはアトミックに置き換える。
3. エージェント: 最終イベントで `state: succeeded` と stdout `{sha256, size}` を送る。Hub は記録と突き合わせる。
4. 緊急停止・権限変更は、dispatcher が running のジョブに cancel を送るのと同じく、本文の取得時にも再確認される(403)。

`cmd/hubctl` からは `hubctl push <PCのID> <PCのパス> [共有名]`、`hubctl pull <PCのID> <ファイルID> <PCのパス> [上書き前のsha256]` で使える。

## エージェントが必ず守ること
- ファイル操作は、実パス(リンク、ジャンクション、8.3形式を解決)が指定のパスと大文字小文字を除いて一致しなければ path_mismatch。
  Windows では開いたハンドルに `GetFinalPathNameByHandleW` を使う。予約名(CON/PRN/AUX/NUL/COM1..9/LPT1..9)、
  末尾のドット・空白、代替データストリーム(`:`)、ワイルドカード、制御文字、`.`/`..` は最初から拒否する。
- file_write の if_match が空なら新規作成だけ。あれば今の sha256 と一致するときだけ上書き(一時ファイル + 置換)。
- file_delete は空でないフォルダを削除しない(子に拒否があり得る)。
- elevated=false は通常権限。エージェント自身が通常権限で動いているときは、そのまま同じトークンで起動する。
  エージェントが管理者権限で動いているときだけ、サインイン中のシェル(explorer.exe)のトークンを複製して
  通常権限で起動する(CreateProcessWithTokenW)。取れなければ失敗にし(elevation_failed)、絶対に昇格しない。
  elevated=true はエージェント自身の管理者トークンで起動する(エージェントが通常権限なら elevation_failed)。
- コマンドは Job Object に入れ、タイムアウト・中止で子プロセスごと止める。
- 手元で停止されたら heartbeat の stopped を true にする。heartbeat の応答が stopped なら画面操作をやめる。
- 撮影は縮小せず、capture_id を返す。移動・リサイズ・終了後の input は 409 stale_capture。
  別ウィンドウが重なる点は 409 obscured、UAC確認画面・ロック画面は 423 secure_desktop。
  obscured は、その点を含む一番上の「見える」トップレベルウィンドウが対象と同じトップレベルかどうかで決める。
  透明・クリック透過・クローク済みの補助ウィンドウ(TextInputHost.exe やデスクトップ)は重なりとみなさない。
- 端末トークンは DPAPI(CRYPTPROTECT_LOCAL_MACHINE)で暗号化して保存し、ログにもエラーにも出さない。
