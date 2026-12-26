# openapi.yaml で type: object としている本文の定義 (?は省略可)

## リクエスト
- auth/bootstrap {code, name, client_key, user_key} → {client_id}
- auth/challenge {client_id} → {challenge}
- auth/login {client_id} → {token, expires_at}
- auth/reauth (本文なし) → {valid_until}
- pairing {name, kind: device} または {name, kind: client, client_key, user_key} → {id, code, poll_secret}
- pairing/approve {code}
- admin/principals/{id} PUT {disabled: true|false}
- admin/principals/{id} DELETE (本文なし) → 204。主体を完全に削除(端末の抹消。トークン・権限・表札・登録情報も消す。管理者は 403)
- principals {name, kind: ai|device}
- tokens {label, expires_in_sec?} → {id, token}
- approvals/{id} {decision: allow|deny, valid_for_sec?}
- stops {scope: all|principal|device|permission, target?, reason?}
- oauth/requests/{id} {decision: allow|deny}
- calls/{id}/{action} claim {} / renew {claim_id} / done,failed {claim_id, result_ref?} / snooze {claim_id, not_before} / cancel {}
- mail {to: [id], subject, body, attachment_ids?, reply_to?, urgency?}
- sign {state: free|in_use|forbidden, reason?, ttl_sec?}
- window state {action: focus|minimize|maximize|restore|move|resize|close, x?, y?, width?, height?}
- window input {capture_id, action: move|click|double_click|drag|scroll|keys|text|paste|type_keys, button?, at?, to?, delta_x?, delta_y?, keys?, text?, delay_ms?, restore_clipboard?} (paste=クリップボード経由の Ctrl+V、type_keys=ASCII を仮想キー+Shift で 1 文字ずつ)
- uploads {name, size, sha256} → {upload_id, part_size}
- uploads/complete {sha256}
- ai/tasks {prompt, file_ids?, model?}
- heartbeat {version, stopped, cpu, mem_used, mem_total} → {stopped, settings}
- jobs events {seq, state?, stream?: stdout|stderr, data?, exit_code?}
- poll → {jobs: [{id, kind, args}], cancel: [job_id]}
- admin/settings PUT {キー: 値}(変えるキーだけ)
- devices/{id}/file-push {path, name?} → 202 {job_id, state, approval_id?}
- devices/{id}/file-pull {file_id, path, if_match?} → 202 {job_id, state, approval_id?}
- MCP subscriptions/listen {params: {_meta: {io.modelcontextprotocol/protocolVersion: "2026-07-28", ...}, notifications: {toolsListChanged?, resourceSubscriptions?: ["mcphub://calls"|"mcphub://mail"|"mcphub://files"|"mcphub://jobs/{id}"]}}} → SSE(text/event-stream)。最初の data は notifications/subscriptions/acknowledged、以後 notifications/resources/updated {uri}。サーバー主導の終了は notifications/cancelled + result {resultType: complete}
- OAuth /authorize の client_id は登録済み ID のほか、HTTPS の URL(Client ID Metadata Document)も可。`client_id_metadata_document_supported: true` を /.well-known/oauth-authorization-server で告知

## 一覧の応答
{items: [...], next_after: 123}
