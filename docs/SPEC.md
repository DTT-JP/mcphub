# MCP Hub 仕様書 v0.1 (2026-12-26)

## 1. 方針
- Hubは画面なし。管理操作も含めすべてHTTP API。MCPは入口の一つで、同じ権限チェックを通る。
- Go + SQLite。Oracle Cloud E2.Micro(Ubuntu)、Cloudflare Tunnel経由。127.0.0.1のみで待ち受ける。
- 旧エージェントとの互換性なし。アンインストールしてexeインストーラー版を入れ直す。
- Gemini CLIはPC側。HubはGemini APIを呼ぶだけ(APIキーは環境変数 GEMINI_API_KEY)。

## 2. 主体と鍵
| 主体 | 鍵 | 入口 |
|---|---|---|
| 持ち主(1人) | クライアント鍵 + 本人鍵 + セッション | /agent 以外すべて |
| AI | AIトークン、OAuth | /api/v1、/mcp |
| PC | 端末トークン | /agent のみ |

AIの鍵では /api/admin を呼べない(固定)。
持ち主はパスワードを使わない。クライアントごとに2本の ECDSA P-256 鍵を1組で登録し、Hubは公開鍵だけを持つ。
- クライアント鍵: 正規のクライアントであることを示す。全リクエストに署名が必要。
- 本人鍵: 指紋・PINなどを通して使う。ログイン、ロック解除、変更(GET以外)のたびに署名が必要。
- 閲覧(GET)は本人確認から reauth_valid_sec(初期5分)だけ有効。
- 署名はHubが出す一回限りのチャレンジと操作内容を含む。手順は docs/CLIENT.md。
- Hubは指紋やPINの確認そのものは検証できない。本人鍵の保護はクライアントの責任。

トークンは32バイトの乱数(base64url)。DBにはSHA-256だけを保存し、平文は発行時に一度だけ返す。

## 3. 権限
判定順: (1)緊急停止・無効化・表札の禁止なら拒否 (2)条件(PC、フォルダ、期限)に合う付与のうち、パスがより深い(子の)指定を採用。同じ深さなら 拒否 > 承認必須 > 許可 (3)指定のパス "/" と指定なしは全体 (4)該当なしは初期値、初期値になければ拒否。
例: "/" を拒否、"/temp" を許可なら、temp の中は許可。
AIが別のAIに依頼した場合は、依頼元と実行役の両方に権限がある操作だけ実行できる。

| 権限 | 内容 | 人間の初期値 | AIの初期値 |
|---|---|---|---|
| device.view | PC一覧、表札 | 許可 | 拒否 |
| screen.view | ウィンドウ一覧、撮影 | 拒否 | 拒否 |
| input.control | マウス、キー、ウィンドウ操作 | 拒否 | 拒否 |
| file.read | 一覧、読取、検索 | 拒否 | 拒否 |
| file.write | 作成、編集 | 拒否 | 拒否 |
| file.delete | 削除(指定がない範囲は file.write に従い、AIは承認必須) | 拒否 | 拒否 |
| cmd.run | 通常権限で実行 | 拒否 | 拒否 |
| cmd.admin | 管理者権限で実行 | 拒否 | 拒否(許可しても承認必須) |
| call.create | 呼び出し作成 | 許可 | 拒否 |
| mail.use | 自分宛の閲覧、送信 | 許可 | 許可 |
| ai.invoke | 外部AI呼び出し | 拒否 | 拒否 |

注意: cmd.run や input.control を許可すると、フォルダ制限は回り込める。

## 4. Windowsエージェント
- 本体は管理者権限。ログオン時にタスクスケジューラ「最上位の特権」で起動し、トレイに常駐。停止ボタンあり。
- 本体は Program Files、設定は管理者のみ読める。端末トークンはDPAPIで暗号化。
- コマンドは通常権限が既定(サインイン中のシェルのトークンで起動)。通常権限で起動できなければ昇格せず失敗。elevated=true は cmd.admin が必要。
- 画面操作は管理者権限なので、input.control を持つAIは実質そのPCの管理者。
- ウィンドウ一覧: ID、タイトル、プロセス、位置とサイズ、前面/最小化、昇格、モニタ、DPI。
- 撮影: Windows.Graphics.Capture、縮小なし。最小化中は先に戻す。
- 座標: ウィンドウの見た目の左上が(0,0)の物理ピクセル(Per-Monitor DPI Aware v2)。
- 撮影は capture_id を返す。移動・リサイズ・終了後の操作は 409 stale_capture。別ウィンドウが重なる点は 409 obscured。
- SendInputでクリック、ダブル/右/中クリック、移動、ドラッグ、スクロール、同時押し、文字入力。
- UAC確認画面とロック画面は操作しない(423 secure_desktop)。SYSTEMサービスでの対応はv1で不採用。将来追加する場合は、被害がOS全体に及ぶため、署名済み更新・API最小化・プロセス分離とセットで検討する。

## 5. 状態
呼び出し: pending→claimed(宛先) / claimed→done,failed(claim者) / claimed→pending(延期かlease切れ) / pending,claimed→cancelled(作成者、管理者) / pending,claimed→expired(Hub)。
公開ボードは seq、呼び出しID、宛先ID、緊急度、状態、時刻のみ。
ジョブ: awaiting_approval→queued→running→succeeded / failed / cancelled / unknown。unknownは自動再実行しない。

## 6. 安全対策
- 緊急停止は全体・AI別・PC別・権限別。PCの手元でも停止できる。
- Hubと一定時間つながらなければ画面操作を停止。バックグラウンドコマンドは継続。
- 持ち主の変更操作は毎回本人鍵の署名が必要。
- ログにファイル内容、入力文字、トークンを残さない。
- 端末の登録は1台目も2台目以降も英数字8文字コード (表示 XXXX-XXXX) で統一。端末が POST /api/v1/pairing でコードを発行し、1台目はサーバー上の `mcphub pair XXXX-XXXX`、2台目以降は登録済みクライアント (`hubctl approve` / WebUI) が承認する。1台目の承認では name="owner" の admin 主体を自動作成し Owner 権限を付与する。全部なくしたら `mcphub recover` (全クライアントを失効させ、pair で再登録)。
- OAuthの許可画面は外部Webクライアント。Hubは承認APIを持つ。

## 7. 実装の決めごと
- 作る順番と完成条件は AGENTS.md。
- 一覧の after は前回返した next_after(整数の連番)。
- 出力は超過分を古い方から捨て truncated=true。レート超過は429。
- 日時はAPIではRFC 3339(UTC)、DBではUnix秒。
- 共有ファイルの実体は data/files/ にIDで保存し、利用者の指定名をパスに使わない。

## 8. 設定値
- 時間・上限・回数は config/settings.json が初期値と変更範囲の定義。
- 管理者は GET/PUT /api/admin/settings で再起動なしに変更(再認証必須、監査対象)。範囲外は400。
- 待受アドレス、DB、公開URLなど起動に必要な値は config/hub.toml(変更後は再起動)。
- エージェントに関わる値は heartbeat の応答で配る。
- AIは変更不可。「AIは管理APIを呼べない」「既定は拒否」は設定にしない。
