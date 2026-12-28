# クライアントの作り方

参照実装は cmd/hubctl。

## 鍵
- ECDSA P-256 を2本(クライアント鍵、本人鍵)。クライアントごとに作り、使い回さない。
- 公開鍵は SPKI(DER)、署名は DER か r||s の64バイト。どちらも base64url(パディングなし)。
- クライアント鍵はOSの安全な保管場所へ。本人鍵は使うたびに指紋・PINが必要な場所へ
  (Windows Hello、Android Keystore の user authentication required、Secure Enclave、パスキー対応の鍵など)。
- 本人鍵をただのファイルに置くと、ファイルが盗まれた時にPINを総当たりされる。
  WebAuthn は署名の形式が違うため、そのままは使えない。

## 署名する内容
改行(\n)で連結する。末尾の改行はなし。署名のハッシュは SHA-256。

    mcphub-v1
    client または user
    チャレンジ
    HTTPメソッド
    パスとクエリ(例 /api/admin/audit?after=10)
    本文のSHA-256(16進小文字。本文なしは空文字列のハッシュ)

ヘッダー: X-Challenge、X-Client-Signature、X-User-Signature

## 流れ
1. 登録: POST /api/v1/pairing (kind=client)。チャレンジは固定文字列 `register`、両方の鍵で署名。
   応答の code は英数字8文字（表示 `XXXX-XXXX`）。コード入力はハイフン・空白・全角英数字・小文字を正規化して受け付ける。
2. 承認: 1台目はサーバーで `mcphub pair XXXX-XXXX`（kind='admin' が居なければ name="owner" の admin 主体を自動作成し Owner 権限を付与）、
   2台目以降は既存の端末で `hubctl approve XXXX-XXXX` または WebUI。
   承認後 GET /api/v1/pairing/{id} で client_id を受け取る。旧 POST /api/v1/auth/bootstrap は 410 Gone (bootstrap_removed)。
3. チャレンジ: POST /api/v1/auth/challenge。1回だけ使え、challenge_sec で失効する。
4. ログイン: POST /api/v1/auth/login。両方の鍵で署名。
5. 以後は毎回チャレンジを取り、Authorization: Bearer とクライアント鍵の署名を付ける。
   GET以外は本人鍵の署名も付ける(logout は不要)。
6. 403 reauth_required が返ったら POST /api/v1/auth/reauth(両方の鍵)。
