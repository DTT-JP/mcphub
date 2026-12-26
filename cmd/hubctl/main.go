// hubctl は参照用の最小クライアント。鍵はファイル保存で、本人鍵はPINで暗号化する。
// 指紋などで守るクライアントは docs/CLIENT.md の手順で作る。
package main

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"mcphub/internal/hub"
)

const minPIN, iterations = 6, 600_000

var (
	b64    = base64.RawURLEncoding
	stdin  = bufio.NewReader(os.Stdin)
	cached *ecdsa.PrivateKey // 1回のコマンドではPINを聞くのは1度だけ
)

type state struct {
	URL       string `json:"url"`
	ClientID  string `json:"client_id"`
	ClientKey []byte `json:"client_key"`
	UserKey   []byte `json:"user_key"` // PINで暗号化
	Salt      []byte `json:"salt"`
	Token     string `json:"token,omitempty"`
}

func must[T any](v T, err error) T {
	if err != nil {
		log.Fatal(err)
	}
	return v
}

func file() string {
	return filepath.Join(must(os.UserConfigDir()), "mcphub", "client.json")
}

func (s *state) save() {
	must(0, os.MkdirAll(filepath.Dir(file()), 0o700))
	must(0, os.WriteFile(file(), must(json.Marshal(s)), 0o600))
}

func readPIN() string {
	stty := func(a string) { c := exec.Command("stty", a); c.Stdin = os.Stdin; c.Run() }
	fmt.Fprint(os.Stderr, "PIN: ")
	stty("-echo")
	defer func() { stty("echo"); fmt.Fprintln(os.Stderr) }()
	return strings.TrimSpace(must(stdin.ReadString('\n')))
}

func (s *state) aead(pin string) cipher.AEAD {
	key := must(pbkdf2.Key(sha256.New, pin, s.Salt, iterations, 32))
	return must(cipher.NewGCM(must(aes.NewCipher(key))))
}

func (s *state) userKey() *ecdsa.PrivateKey {
	if cached == nil {
		cached = s.unlock(readPIN())
	}
	return cached
}

func (s *state) unlock(pin string) *ecdsa.PrivateKey {
	g := s.aead(pin)
	n := g.NonceSize()
	der, err := g.Open(nil, s.UserKey[:n], s.UserKey[n:], nil)
	if err != nil {
		log.Fatal("PINが違います")
	}
	return must(x509.ParseECPrivateKey(der))
}

func (s *state) clientKey() *ecdsa.PrivateKey { return must(x509.ParseECPrivateKey(s.ClientKey)) }

func public(k *ecdsa.PrivateKey) string {
	return b64.EncodeToString(must(x509.MarshalPKIXPublicKey(&k.PublicKey)))
}

// send は user が nil でなければ本人鍵の署名も付ける。challenge が空なら署名しない。
func (s *state) send(method, uri string, body []byte, challenge string, client, user *ecdsa.PrivateKey, headers ...string) (int, []byte) {
	for try := 0; ; try++ {
		// 429はチャレンジを使う前に返るので、同じ署名で送り直せる
		code, b := s.sendOnce(method, uri, body, challenge, client, user, headers...)
		if code != 429 || try == 30 {
			return code, b
		}
		time.Sleep(time.Second)
	}
}

func (s *state) sendOnce(method, uri string, body []byte, challenge string, client, user *ecdsa.PrivateKey, headers ...string) (int, []byte) {
	req := must(http.NewRequest(method, s.URL+uri, bytes.NewReader(body)))
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	if s.Token != "" {
		req.Header.Set("Authorization", "Bearer "+s.Token)
	}
	if challenge != "" {
		req.Header.Set("X-Challenge", challenge)
		for role, k := range map[string]*ecdsa.PrivateKey{"client": client, "user": user} {
			if k == nil {
				continue
			}
			sum := sha256.Sum256(hub.SignedMessage(role, challenge, method, req.URL.RequestURI(), body))
			header := map[string]string{"client": "X-Client-Signature", "user": "X-User-Signature"}[role]
			req.Header.Set(header, b64.EncodeToString(must(ecdsa.SignASN1(rand.Reader, k, sum[:]))))
		}
	}
	res := must((&http.Client{Timeout: 10 * time.Minute}).Do(req))
	defer res.Body.Close()
	if tag := res.Header.Get("ETag"); tag != "" && strings.HasPrefix(uri, "/api/admin/") {
		fmt.Fprintln(os.Stderr, "ETag:", tag) // PUTの4番目の引数に渡す
	}
	return res.StatusCode, must(io.ReadAll(res.Body))
}

func (s *state) challenge() string {
	code, b := s.send("POST", "/api/v1/auth/challenge", must(json.Marshal(map[string]string{"client_id": s.ClientID})), "", nil, nil)
	var out struct{ Challenge string }
	if code != 200 || json.Unmarshal(b, &out) != nil {
		log.Fatalf("このクライアントは登録されていません: %s", b)
	}
	return out.Challenge
}

func (s *state) login() {
	s.Token = ""
	user := s.userKey()
	body := must(json.Marshal(map[string]string{"client_id": s.ClientID}))
	code, b := s.send("POST", "/api/v1/auth/login", body, s.challenge(), s.clientKey(), user)
	var out struct{ Token string }
	if code != 200 || json.Unmarshal(b, &out) != nil {
		log.Fatalf("ログイン失敗: %s", b)
	}
	s.Token = out.Token
	s.save()
}

// call はログインと本人確認を必要なときだけ行う。
func (s *state) call(method, uri string, body []byte, headers []string) (int, []byte) {
	if s.Token == "" {
		s.login()
	}
	for try := 0; ; try++ {
		var user *ecdsa.PrivateKey
		if method != "GET" {
			user = s.userKey()
		}
		code, b := s.send(method, uri, body, s.challenge(), s.clientKey(), user, headers...)
		switch {
		case try == 0 && code == 401:
			s.login()
		case try == 0 && code == 403 && bytes.Contains(b, []byte("reauth_required")):
			c, r := s.send("POST", "/api/v1/auth/reauth", nil, s.challenge(), s.clientKey(), s.userKey())
			if c != 200 {
				log.Fatalf("本人確認に失敗: %s", r)
			}
		default:
			return code, b
		}
	}
}

func newState(raw, pin string) *state {
	u := must(url.Parse(raw))
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback()))) {
		log.Fatal("https を使ってください")
	}
	if len(pin) < minPIN {
		log.Fatalf("PINは%d文字以上にしてください", minPIN)
	}
	s := &state{URL: strings.TrimRight(raw, "/"), Salt: make([]byte, 16)}
	must(rand.Read(s.Salt))
	gen := func() []byte {
		return must(x509.MarshalECPrivateKey(must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))))
	}
	s.ClientKey = gen()
	g := s.aead(pin)
	nonce := make([]byte, g.NonceSize())
	must(rand.Read(nonce))
	s.UserKey = g.Seal(nonce, nonce, gen(), nil)
	return s
}

func load() *state {
	s := &state{}
	must(0, json.Unmarshal(must(os.ReadFile(file())), s))
	return s
}

// register は register(最初の1台)と pair(2台目以降)の共通部分。
func register(raw, uri string, fields map[string]string) (*state, []byte) {
	if _, err := os.Stat(file()); err == nil {
		log.Fatalf("登録済みです。やり直すには %s を削除してください", file())
	}
	pin := readPIN()
	fmt.Fprintln(os.Stderr, "確認のためもう一度")
	if readPIN() != pin {
		log.Fatal("PINが一致しません")
	}
	s := newState(raw, pin)
	user := s.unlock(pin)
	fields["client_key"], fields["user_key"] = public(s.clientKey()), public(user)
	code, b := s.send("POST", uri, must(json.Marshal(fields)), hub.RegisterChallenge, s.clientKey(), user)
	if code != 201 {
		log.Fatalf("登録失敗 (%d): %s", code, b)
	}
	return s, b
}

func main() {
	log.SetFlags(0)
	a := os.Args[1:]
	if len(a) == 4 && a[0] == "register" {
		s, b := register(a[1], "/api/v1/auth/bootstrap", map[string]string{"code": a[2], "name": a[3]})
		var out struct {
			ClientID string `json:"client_id"`
		}
		must(0, json.Unmarshal(b, &out))
		s.ClientID = out.ClientID
		s.save()
		fmt.Println("登録しました")
		return
	}
	if len(a) == 3 && a[0] == "pair" {
		s, b := register(a[1], "/api/v1/pairing", map[string]string{"name": a[2], "kind": "client"})
		var p struct {
			ID, Code string
			Secret   string `json:"poll_secret"`
		}
		must(0, json.Unmarshal(b, &p))
		fmt.Printf("登録済みのクライアントで実行してください:\n  hubctl POST /api/admin/pairing/approve '{\"code\":\"%s\"}'\n", p.Code)
		for {
			time.Sleep(3 * time.Second)
			code, r := s.send("GET", "/api/v1/pairing/"+p.ID, nil, "", nil, nil, "X-Poll-Secret", p.Secret)
			var out struct {
				Status   string
				ClientID string `json:"client_id"`
			}
			if code != 200 || json.Unmarshal(r, &out) != nil {
				log.Fatalf("失敗しました: %s", r)
			}
			if out.Status == "approved" {
				s.ClientID = out.ClientID
				s.save()
				fmt.Println("登録しました")
				return
			}
		}
	}
	if (len(a) == 2 || len(a) == 3) && a[0] == "upload" {
		id := ""
		if len(a) == 3 {
			id = a[2]
		}
		load().upload(a[1], id)
		return
	}
	if len(a) == 3 && a[0] == "download" {
		load().download(a[1], a[2])
		return
	}
	if (len(a) == 3 || len(a) == 4) && a[0] == "push" { // PC→Hub
		body := map[string]any{"path": a[2]}
		if len(a) == 4 {
			body["name"] = a[3]
		}
		load().transfer("/api/v1/devices/"+a[1]+"/file-push", body)
		return
	}
	if (len(a) == 4 || len(a) == 5) && a[0] == "pull" { // Hub→PC
		body := map[string]any{"file_id": a[2], "path": a[3]}
		if len(a) == 5 {
			body["if_match"] = a[4]
		}
		load().transfer("/api/v1/devices/"+a[1]+"/file-pull", body)
		return
	}
	if len(a) < 2 || len(a) > 4 {
		log.Fatal("使い方:\n  hubctl register <URL> <コード> <名前>\n  hubctl pair <URL> <名前>\n  hubctl upload <ファイル> [upload_id]\n  hubctl download <ファイルID> <保存先>\n  hubctl push <PCのID> <PCのパス> [共有名]\n  hubctl pull <PCのID> <ファイルID> <PCのパス> [上書き前のsha256]\n  hubctl <METHOD> <パス> [JSON] [If-Match]")
	}
	s := load()
	var body []byte
	if len(a) > 2 {
		body = []byte(a[2])
	}
	var headers []string
	if len(a) > 3 {
		headers = []string{"If-Match", a[3]}
	}
	code, b := s.call(strings.ToUpper(a[0]), a[1], body, headers)
	fmt.Printf("%d %s\n", code, b)
}
