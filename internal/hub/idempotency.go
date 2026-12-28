package hub

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"hash/fnv"
	"io"
	"net/http"
	"strings"
	"time"
)

// isLiveFrameRequest はライブ画面の撮影要求かを返す。
// 毎フレーム最新の画像を返すものなので冪等キャッシュの対象外とし、
// 同じ Idempotency-Key でも Accept (JSON / 生バイナリ) の違いを取り違えないようにする。
func isLiveFrameRequest(r *http.Request) bool {
	if !strings.HasSuffix(r.URL.Path, "/screenshot") {
		return false
	}
	q := r.URL.Query()
	if v, present, ok := parseOptionalBool(q.Get("live")); ok && present && v {
		return true
	}
	if v, present, ok := parseOptionalBool(q.Get("binary")); ok && present && v {
		return true
	}
	return acceptsImage(r.Header.Get("Accept"))
}

// 応答にはトークンが含まれることがあるので、暗号化して保存する。
// 鍵は要求者のトークンから作る。DBにはトークンのSHA-256しかないので、DBだけでは復号できない。
func idemCipher(r *http.Request, key string) (cipher.AEAD, error) {
	m := hmac.New(sha256.New, []byte(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")))
	m.Write([]byte("idempotency\x00" + key))
	block, err := aes.NewCipher(m.Sum(nil))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// idempotent は同じキーの再送に、最初の成功応答を返す。
func (h *Hub) idempotent(r *http.Request, s *session, fn handler) (int, any, *apiError) {
	key := r.Header.Get("Idempotency-Key")
	if r.Method != http.MethodPost || s == nil || key == "" || s.Kind == "device" ||
		strings.HasPrefix(r.URL.Path, "/api/v1/auth/") || strings.HasPrefix(r.URL.Path, "/agent/") ||
		isLiveFrameRequest(r) {
		return fn(r, s)
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return 0, nil, errBad
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	// クエリ (?binary / ?format / ?quality / ?max_width / ?live) も操作内容の一部なので指紋に含める。
	// クエリが空のときは旧版の指紋 (path + NUL) のままで、保存済みの冪等記録と互換を保つ。
	idPart := r.URL.Path + "\x00"
	if r.URL.RawQuery != "" {
		idPart = r.URL.Path + "?" + r.URL.RawQuery + "\x00"
	}
	fp := sha256.Sum256(append([]byte(idPart), body...))
	gcm, err := idemCipher(r, key)
	if err != nil {
		return 0, nil, errInternal
	}

	// 同時の再送で二重に作らない。PCの応答待ちがあるので、キーごとに分ける
	f32 := fnv.New32a()
	f32.Write([]byte(s.ID + "\x00" + key))
	lock := &h.idem[f32.Sum32()%uint32(len(h.idem))]
	lock.Lock()
	defer lock.Unlock()
	id := base64.RawURLEncoding.EncodeToString(hashToken(key))
	var status int
	var stored string
	if h.db.QueryRow(`SELECT status,response FROM idempotency WHERE principal_id=? AND key=? AND expires_at>?`,
		s.ID, id, h.now().Unix()).Scan(&status, &stored) == nil {
		raw, err := base64.RawStdEncoding.DecodeString(stored)
		n := gcm.NonceSize()
		if err == nil && len(raw) > n {
			raw, err = gcm.Open(nil, raw[:n], raw[n:], nil)
		}
		if err != nil || len(raw) < len(fp) {
			return 0, nil, fail(409, "idempotency_conflict", "このキーは別のトークンで使われています")
		}
		if !bytes.Equal(raw[:len(fp)], fp[:]) {
			return 0, nil, fail(422, "idempotency_mismatch", "同じキーで内容が違います")
		}
		return status, json.RawMessage(raw[len(fp):]), nil
	}
	status, v, e := fn(r, s)
	if e != nil {
		return status, v, e
	}
	if _, ok := v.(*liveFrame); ok {
		return status, v, nil
	}
	out, err := json.Marshal(v)
	if err != nil {
		return 0, nil, errInternal
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return 0, nil, errInternal
	}
	sealed := gcm.Seal(nonce, nonce, append(fp[:], out...), nil)
	exp := h.now().Add(time.Duration(h.setting("idempotency_hours")) * time.Hour)
	// 作成は済んでいるので、保存に失敗しても応答は返す
	if _, err := h.db.Exec(`INSERT OR REPLACE INTO idempotency(principal_id,key,status,response,expires_at) VALUES(?,?,?,?,?)`,
		s.ID, id, status, base64.RawStdEncoding.EncodeToString(sealed), exp.Unix()); err != nil {
		h.audit(s.ID, "idempotency.save", "", false, "")
	}
	return status, v, nil
}
