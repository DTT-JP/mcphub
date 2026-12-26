# 実装ルール
- 言語はGo。Hubは linux/amd64、CGOなし(SQLiteは modernc.org/sqlite)。メモリ1GBを前提にする。
- エージェントは windows/amd64 の exe とインストーラー。
- 仕様の優先順位: SPEC.md > openapi.yaml / API_BODIES.md > schema.sql > design-memo.md。矛盾や不足を見つけたら、推測で進めず人に質問する。
- 数値は直書きせず、config/settings.json の定義を読み込む。
- 権限チェックは1か所にまとめ、/api と /mcp の両方が必ず通る。
- 各手順はテストが通ってから次へ進む。

## 手順と完成条件
1. 認証・権限・監査・設定API: 権限表、AI鍵で /api/admin が403、設定の範囲外が400、をテスト
2. エージェント: exeで導入、ウィンドウ撮影と座標クリック、通常権限と昇格の分離を実機で確認
3. 呼び出し・メール・表札: 同時claimで成功が1件だけ
4. 共有ファイル: 100MB超の分割、再開、SHA-256照合
5. MCPと外部AI: RESTと同じ拒否結果
