// hubctl は MCP Hub の持ち主用ツール。鍵はファイル保存で、本人鍵はPINで暗号化する。
// 対話画面 (TUI) と、非対話のサブコマンド、従来の生API呼び出しを1つのバイナリにまとめる。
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
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/term"

	"mcphub/internal/hub"
)

const (
	minPIN     = 6
	iterations = 600_000
	// Version はこの hubctl の版。Release のタグ v0.1.6 と合わせる。
	Version = "0.1.6"
)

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

	quiet   bool                   // true なら ETag を標準エラーに表示しない (TUI用)
	pinFunc func() (string, error) // nil なら端末から PIN を読む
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

// readPIN は端末から PIN を1行読む。エコーを消せる端末では消す (Linux/Windows 共通)。
func readPIN() string {
	fmt.Fprint(os.Stderr, "PIN: ")
	if term.IsTerminal(int(os.Stdin.Fd())) {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return strings.TrimSpace(must(stdin.ReadString('\n')))
}

// askPIN は PIN の入力を求める。TUI では画面内の入力欄に差し替える。
func (s *state) askPIN() (string, error) {
	if s.pinFunc != nil {
		return s.pinFunc()
	}
	return readPIN(), nil
}

func (s *state) aead(pin string) cipher.AEAD {
	key := must(pbkdf2.Key(sha256.New, pin, s.Salt, iterations, 32))
	return must(cipher.NewGCM(must(aes.NewCipher(key))))
}

func (s *state) unlock(pin string) (*ecdsa.PrivateKey, error) {
	g := s.aead(pin)
	n := g.NonceSize()
	if len(s.UserKey) <= n {
		return nil, errors.New("保存された鍵が壊れています")
	}
	der, err := g.Open(nil, s.UserKey[:n], s.UserKey[n:], nil)
	if err != nil {
		return nil, errors.New("ローカルPIN不一致: PINが違います（Hub側の認証エラーではありません）")
	}
	k, err := x509.ParseECPrivateKey(der)
	if err != nil {
		return nil, errors.New("保存された鍵を読めません")
	}
	return k, nil
}

// userKeyE は本人鍵を返す。まだロック中なら PIN を聞いて解錠する。
func (s *state) userKeyE() (*ecdsa.PrivateKey, error) {
	if cached != nil {
		return cached, nil
	}
	pin, err := s.askPIN()
	if err != nil {
		return nil, err
	}
	k, err := s.unlock(pin)
	if err != nil {
		return nil, err
	}
	cached = k
	return k, nil
}

func (s *state) userKey() *ecdsa.PrivateKey {
	k, err := s.userKeyE()
	if err != nil {
		log.Fatal(err)
	}
	return k
}

func (s *state) clientKey() *ecdsa.PrivateKey { return must(x509.ParseECPrivateKey(s.ClientKey)) }

func public(k *ecdsa.PrivateKey) string {
	return b64.EncodeToString(must(x509.MarshalPKIXPublicKey(&k.PublicKey)))
}

// send は user が nil でなければ本人鍵の署名も付ける。challenge が空なら署名しない。
// 429 (回数制限) はチャレンジを使う前に返るので、同じ署名で送り直せる。
func (s *state) send(method, uri string, body []byte, challenge string, client, user *ecdsa.PrivateKey, headers ...string) (int, []byte) {
	code, b, _, err := s.sendE(method, uri, body, challenge, client, user, headers...)
	if err != nil {
		log.Fatal(err)
	}
	return code, b
}

func (s *state) sendE(method, uri string, body []byte, challenge string, client, user *ecdsa.PrivateKey, headers ...string) (int, []byte, string, error) {
	for try := 0; ; try++ {
		code, b, etag, err := s.sendOnce(method, uri, body, challenge, client, user, headers...)
		if err != nil {
			return 0, nil, "", err
		}
		if code != 429 || try == 30 {
			return code, b, etag, nil
		}
		time.Sleep(time.Second)
	}
}

func (s *state) sendOnce(method, uri string, body []byte, challenge string, client, user *ecdsa.PrivateKey, headers ...string) (int, []byte, string, error) {
	req, err := http.NewRequest(method, s.URL+uri, bytes.NewReader(body))
	if err != nil {
		return 0, nil, "", err
	}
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
			sig, err := ecdsa.SignASN1(rand.Reader, k, sum[:])
			if err != nil {
				return 0, nil, "", err
			}
			header := map[string]string{"client": "X-Client-Signature", "user": "X-User-Signature"}[role]
			req.Header.Set(header, b64.EncodeToString(sig))
		}
	}
	res, err := (&http.Client{Timeout: 10 * time.Minute}).Do(req)
	if err != nil {
		return 0, nil, "", fmt.Errorf("Hub に接続できません: %v", err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return 0, nil, "", err
	}
	etag := res.Header.Get("ETag")
	if etag != "" && strings.HasPrefix(uri, "/api/admin/") && !s.quiet {
		fmt.Fprintln(os.Stderr, "ETag:", etag) // PUTの4番目の引数に渡す
	}
	return res.StatusCode, b, etag, nil
}

func (s *state) challengeE() (string, error) {
	body := must(json.Marshal(map[string]string{"client_id": s.ClientID}))
	code, b, _, err := s.sendE("POST", "/api/v1/auth/challenge", body, "", nil, nil)
	if err != nil {
		return "", err
	}
	var out struct{ Challenge string }
	if code != 200 || json.Unmarshal(b, &out) != nil {
		return "", fmt.Errorf("このクライアントは登録されていません: %s", apiErrSummary(code, b))
	}
	return out.Challenge, nil
}

func (s *state) challenge() string {
	c, err := s.challengeE()
	if err != nil {
		log.Fatal(err)
	}
	return c
}

func (s *state) login() error {
	s.Token = ""
	user, err := s.userKeyE()
	if err != nil {
		return err
	}
	ch, err := s.challengeE()
	if err != nil {
		return err
	}
	body := must(json.Marshal(map[string]string{"client_id": s.ClientID}))
	code, b, _, err := s.sendE("POST", "/api/v1/auth/login", body, ch, s.clientKey(), user)
	if err != nil {
		return err
	}
	var out struct{ Token string }
	if code != 200 || json.Unmarshal(b, &out) != nil {
		return fmt.Errorf("ログイン失敗: %s", apiErrSummary(code, b))
	}
	s.Token = out.Token
	s.save()
	return nil
}

// call はログインと本人確認を必要なときだけ行う。失敗したら log.Fatal。
func (s *state) call(method, uri string, body []byte, headers []string) (int, []byte) {
	code, b, _, err := s.callFull(method, uri, body, headers)
	if err != nil {
		log.Fatal(err)
	}
	return code, b
}

// callFull は call のエラーを返す版。応答の ETag も返す。
func (s *state) callFull(method, uri string, body []byte, headers []string) (int, []byte, string, error) {
	if s.Token == "" {
		if err := s.login(); err != nil {
			return 0, nil, "", err
		}
	}
	for try := 0; ; try++ {
		var user *ecdsa.PrivateKey
		if method != "GET" {
			k, err := s.userKeyE()
			if err != nil {
				return 0, nil, "", err
			}
			user = k
		}
		ch, err := s.challengeE()
		if err != nil {
			return 0, nil, "", err
		}
		code, b, etag, err := s.sendE(method, uri, body, ch, s.clientKey(), user, headers...)
		if err != nil {
			return 0, nil, "", err
		}
		switch {
		case try == 0 && code == 401:
			if err := s.login(); err != nil {
				return 0, nil, "", err
			}
		case try == 0 && code == 403 && bytes.Contains(b, []byte("reauth_required")):
			u, err := s.userKeyE()
			if err != nil {
				return 0, nil, "", err
			}
			c, r, _, err := s.sendE("POST", "/api/v1/auth/reauth", nil, ch, s.clientKey(), u)
			if err != nil {
				return 0, nil, "", err
			}
			if c != 200 {
				return 0, nil, "", fmt.Errorf("本人確認に失敗: %s", apiErrSummary(c, r))
			}
		default:
			return code, b, etag, nil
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
	b, err := os.ReadFile(file())
	if err != nil {
		log.Fatalf("まだ登録されていません（%s がありません）。\n先に次のどちらかを実行してください:\n  hubctl register <URL> <登録コード> <名前>\n  hubctl pair <URL> <名前>", file())
	}
	s := &state{}
	must(0, json.Unmarshal(b, s))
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
	user, err := s.unlock(pin)
	if err != nil {
		log.Fatal(err)
	}
	fields["client_key"], fields["user_key"] = public(s.clientKey()), public(user)
	code, b := s.send("POST", uri, must(json.Marshal(fields)), hub.RegisterChallenge, s.clientKey(), user)
	if code != 201 {
		log.Fatalf("登録失敗 (%d): %s", code, b)
	}
	return s, b
}

func main() {
	log.SetFlags(0)
	if err := execArgs(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "エラー:", err)
		os.Exit(1)
	}
}

// execArgs はコマンドライン引数を振り分ける (テスト用に error を返す)。
func execArgs(a []string) error {
	r, err := parseRoute(a)
	if err != nil {
		return err
	}
	switch r.cmd {
	case "help":
		fmt.Print(helpText())
		return nil
	case "version":
		fmt.Printf("hubctl v%s\n", Version)
		return nil
	case "tui-or-help":
		if isTTY() {
			return runTUI()
		}
		fmt.Print(helpText())
		return nil
	case "tui":
		if !isTTY() {
			return errors.New("TUI は対話端末（TTY）でのみ開けます。コマンドの一覧は `hubctl help` です")
		}
		return runTUI()
	case "raw":
		return runRaw(r)
	case "register", "pair", "upload", "download", "push", "pull":
		return runLegacy(r)
	case "status":
		return cliStatus(load())
	case "approve":
		return cliApprove(load(), r.args)
	case "devices":
		return cliDevices(load())
	case "device":
		return cliDevice(load(), r.args)
	case "clients":
		return cliClients(load())
	case "client":
		return cliClient(load(), r.args)
	case "ai":
		return cliAI(load(), r.args)
	case "grants":
		return cliGrants(load(), r.args)
	case "grant":
		return cliGrant(load(), r.args)
	case "approvals":
		return cliApprovals(load())
	case "allow":
		return cliDecide(load(), r.args, "allow")
	case "deny":
		return cliDecide(load(), r.args, "deny")
	case "audit":
		return cliAudit(load(), r.args)
	case "stops":
		return cliStops(load())
	case "stop":
		return cliStop(load(), r.args)
	case "resume":
		return cliResume(load(), r.args)
	}
	return fmt.Errorf("不明なコマンドです: %s", r.cmd)
}

// route は引数の振り分け結果。
type route struct {
	cmd     string
	method  string // raw のとき
	path    string
	body    string
	ifMatch string
	args    []string // サブコマンド以降の引数
}

// parseRoute は引数だけを見て何をするか決める (ネットワークには触らない)。
func parseRoute(a []string) (route, error) {
	if len(a) == 0 {
		return route{cmd: "tui-or-help"}, nil
	}
	head := a[0]
	if m := strings.ToUpper(head); m == "GET" || m == "POST" || m == "PUT" || m == "DELETE" || m == "PATCH" {
		if len(a) < 2 || len(a) > 4 {
			return route{}, fmt.Errorf("使い方: hubctl %s <パス> [JSON] [If-Match]", m)
		}
		r := route{cmd: "raw", method: m, path: a[1]}
		if len(a) > 2 {
			r.body = a[2]
		}
		if len(a) > 3 {
			r.ifMatch = a[3]
		}
		return r, nil
	}
	switch head {
	case "help", "-h", "--help", "usage":
		return route{cmd: "help"}, nil
	case "version", "-version", "--version", "-v":
		return route{cmd: "version"}, nil
	case "tui", "ui", "menu":
		return route{cmd: "tui"}, nil
	case "register", "pair", "upload", "download", "push", "pull",
		"status", "approve", "devices", "device", "clients", "client", "ai",
		"grants", "grant", "approvals", "allow", "deny", "audit", "stops", "stop", "resume":
		return route{cmd: head, args: a[1:]}, nil
	}
	return route{}, fmt.Errorf("不明なコマンドです: %s\n`hubctl help` で使い方を確認できます。", head)
}

// runRaw は従来の生API呼び出し: hubctl GET|POST|PUT|DELETE|PATCH /api/... [JSON] [If-Match]。
func runRaw(r route) error {
	s := load()
	var body []byte
	if r.body != "" {
		body = []byte(r.body)
	}
	var headers []string
	if r.ifMatch != "" {
		headers = []string{"If-Match", r.ifMatch}
	}
	code, b, _, err := s.callFull(r.method, r.path, body, headers)
	if err != nil {
		return err
	}
	fmt.Printf("%d %s\n", code, b)
	return nil
}

// runLegacy は従来からのコマンド (register / pair / upload / download / push / pull) をそのまま動かす。
func runLegacy(r route) error {
	a := append([]string{r.cmd}, r.args...)
	if len(a) == 4 && a[0] == "register" {
		s, b := register(a[1], "/api/v1/auth/bootstrap", map[string]string{"code": a[2], "name": a[3]})
		var out struct {
			ClientID string `json:"client_id"`
		}
		must(0, json.Unmarshal(b, &out))
		s.ClientID = out.ClientID
		s.save()
		fmt.Println("登録しました")
		return nil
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
				return nil
			}
		}
	}
	if (len(a) == 2 || len(a) == 3) && a[0] == "upload" {
		id := ""
		if len(a) == 3 {
			id = a[2]
		}
		load().upload(a[1], id)
		return nil
	}
	if len(a) == 3 && a[0] == "download" {
		load().download(a[1], a[2])
		return nil
	}
	if (len(a) == 3 || len(a) == 4) && a[0] == "push" { // PC→Hub
		body := map[string]any{"path": a[2]}
		if len(a) == 4 {
			body["name"] = a[3]
		}
		load().transfer("/api/v1/devices/"+a[1]+"/file-push", body)
		return nil
	}
	if (len(a) == 4 || len(a) == 5) && a[0] == "pull" { // Hub→PC
		body := map[string]any{"file_id": a[2], "path": a[3]}
		if len(a) == 5 {
			body["if_match"] = a[4]
		}
		load().transfer("/api/v1/devices/"+a[1]+"/file-pull", body)
		return nil
	}
	return fmt.Errorf("使い方:\n  hubctl register <URL> <コード> <名前>\n  hubctl pair <URL> <名前>\n  hubctl upload <ファイル> [upload_id]\n  hubctl download <ファイルID> <保存先>\n  hubctl push <PCのID> <PCのパス> [共有名]\n  hubctl pull <PCのID> <ファイルID> <PCのパス> [上書き前のsha256]\n  hubctl <METHOD> <パス> [JSON] [If-Match]\nコマンドの一覧は `hubctl help` です。")
}
