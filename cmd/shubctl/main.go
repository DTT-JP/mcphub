// shubctl は MCP Hub の持ち主用ツール。鍵はファイル保存で、本人鍵はPINで暗号化する。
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
	"unicode/utf8"

	"golang.org/x/term"

	"mcphub/internal/hub"
)

const (
	minPIN     = 6
	iterations = 600_000
	// Version はこの shubctl の版。Hub と共通の internal/hub.Version に集約する (#31)。
	Version = hub.Version
)

const (
	// maxRateRetries は 429 (回数制限) のときに送り直す上限。
	maxRateRetries = 30
	// rateRetryWait は 429 のあと送り直すまでの待ち時間。
	rateRetryWait = time.Second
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

// firstEnv は env の中から最初の空でない値を返す (SMCPHUB_* を先に見て、旧 MCPHUB_* にも対応)。
func firstEnv(names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

func must[T any](v T, err error) T {
	if err != nil {
		log.Fatal(err)
	}
	return v
}

// file は shubctl の設定 (client.json) を置く場所。
// 旧 shubctl (Suzume 前) の <UserConfigDir>/mcphub/client.json とは別にしてある
// (同じファイルを読むと、古い Hub の URL で古いサーバーに繋がってしまう)。
func file() string {
	return filepath.Join(must(os.UserConfigDir()), "smcphub", "client.json")
}

func (s *state) save() {
	dir := filepath.Dir(file())
	must(0, os.MkdirAll(dir, 0o700))
	data := must(json.Marshal(s))
	tmp := must(os.CreateTemp(dir, ".client-*.tmp"))
	tmpName := tmp.Name()
	failSave := func(err error) {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		log.Fatal(err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		failSave(err)
	}
	if _, err := tmp.Write(data); err != nil {
		failSave(err)
	}
	if err := tmp.Sync(); err != nil {
		failSave(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		log.Fatal(err)
	}
	if err := os.Rename(tmpName, file()); err != nil {
		_ = os.Remove(tmpName)
		log.Fatal(err)
	}
}

// readPIN は端末から PIN を1行読む。エコーを消せる端末では消す (Linux/Windows 共通)。
func readPIN() string {
	fmt.Fprint(os.Stderr, "PIN: ")
	if term.IsTerminal(int(os.Stdin.Fd())) {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			log.Fatalf("PIN の安全な入力に失敗しました: %v", err)
		}
		return strings.TrimSpace(string(b))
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
// 使い捨てでないチャレンジ (登録の RegisterChallenge や空) 専用。429 (回数制限) のときは待って送り直す。
// 使い捨てのチャレンジで署名する呼び出し (callFull / login) は sendE を直接使うこと。
func (s *state) send(method, uri string, body []byte, challenge string, client, user *ecdsa.PrivateKey, headers ...string) (int, []byte) {
	for try := 0; ; try++ {
		code, b, _, err := s.sendE(method, uri, body, challenge, client, user, headers...)
		if err != nil {
			log.Fatal(err)
		}
		if code != 429 || try >= maxRateRetries {
			return code, b
		}
		time.Sleep(rateRetryWait)
	}
}

// sendE は1回だけ送る。署名に使うチャレンジはサーバーが proof() の中で消費するので、
// 429 が返ったあとに同じチャレンジで送り直すと 401 signature_required になる。
// 再送するときは呼び出し側が challengeE() で新しいチャレンジを取り、署名し直すこと。
func (s *state) sendE(method, uri string, body []byte, challenge string, client, user *ecdsa.PrivateKey, headers ...string) (int, []byte, string, error) {
	return s.sendOnce(method, uri, body, challenge, client, user, headers...)
}

const maxRespBytes = 64 << 20 // 64 MiB (API JSON と 8 MiB ファイルチャンクに十分)

var hubHTTPClient = &http.Client{
	Timeout: 10 * time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func (s *state) sendOnce(method, uri string, body []byte, challenge string, client, user *ecdsa.PrivateKey, headers ...string) (int, []byte, string, error) {
	// URL の末尾に / があっても //api/... にならないようにする (古い client.json 対策)。
	req, err := http.NewRequest(method, strings.TrimRight(s.URL, "/")+uri, bytes.NewReader(body))
	if err != nil {
		return 0, nil, "", err
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	// Cloudflare の Bot Fight Mode は Go 既定の User-Agent (Go-http-client/1.1) を 403 で止めるので、
	// 必ず shubctl の名前を名乗る (呼び出し側が User-Agent を渡したときはそちらを優先)。
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "shubctl/"+Version+" (suzume-node-protocol/0.2)")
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
	res, err := hubHTTPClient.Do(req)
	if err != nil {
		return 0, nil, "", fmt.Errorf("Hub に接続できません: %v", err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxRespBytes+1))
	if err != nil {
		return 0, nil, "", err
	}
	if len(b) > maxRespBytes {
		return 0, nil, "", fmt.Errorf("応答が大きすぎます (%d バイト超)", maxRespBytes)
	}
	etag := res.Header.Get("ETag")
	if etag != "" && strings.HasPrefix(uri, "/api/admin/") && !s.quiet {
		fmt.Fprintln(os.Stderr, "ETag:", etag) // PUTの4番目の引数に渡す
	}
	return res.StatusCode, b, etag, nil
}

// challengeE は新しいチャレンジを取る。署名のない呼び出しなので、429 なら待って送り直す。
func (s *state) challengeE() (string, error) {
	body := must(json.Marshal(map[string]string{"client_id": s.ClientID}))
	var code int
	var b []byte
	for try := 0; ; try++ {
		var err error
		code, b, _, err = s.sendE("POST", "/api/v1/auth/challenge", body, "", nil, nil)
		if err != nil {
			return "", err
		}
		if code != 429 || try >= maxRateRetries {
			break
		}
		time.Sleep(rateRetryWait)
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
	body := must(json.Marshal(map[string]string{"client_id": s.ClientID}))
	for try := 0; ; try++ {
		ch, err := s.challengeE()
		if err != nil {
			return err
		}
		code, b, _, err := s.sendE("POST", "/api/v1/auth/login", body, ch, s.clientKey(), user)
		if err != nil {
			return err
		}
		// 429 の再送も新しいチャレンジで行う。
		if code == 429 && try < maxRateRetries {
			time.Sleep(rateRetryWait)
			continue
		}
		var out struct{ Token string }
		if code != 200 || json.Unmarshal(b, &out) != nil {
			return fmt.Errorf("ログイン失敗: %s", apiErrSummary(code, b))
		}
		s.Token = out.Token
		s.save()
		return nil
	}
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
// チャレンジは毎回新しく取る。403 reauth_required のあとの本人確認 (reauth) にも
// 新しいチャレンジを使う (403 を返したリクエストで前のチャレンジは使い切られている)。
func (s *state) callFull(method, uri string, body []byte, headers []string) (int, []byte, string, error) {
	if s.Token == "" {
		if err := s.login(); err != nil {
			return 0, nil, "", err
		}
	}
	relogged, reauthed := false, false
	for rateTries := 0; ; {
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
		case code == 429 && rateTries < maxRateRetries:
			// 回数制限は署名を確かめる前に返ることも、チャレンジを使い切ったあとに返ることもある。
			// どちらでも新しいチャレンジを取って送り直す。
			rateTries++
			time.Sleep(rateRetryWait)
		case code == 401 && !relogged:
			relogged = true
			if err := s.login(); err != nil {
				return 0, nil, "", err
			}
		case code == 403 && !reauthed && bytes.Contains(b, []byte("reauth_required")):
			reauthed = true
			if err := s.reauth(); err != nil {
				return 0, nil, "", err
			}
		default:
			return code, b, etag, nil
		}
	}
}

// reauth は本人確認 (POST /api/v1/auth/reauth) を新しいチャレンジで行う。
func (s *state) reauth() error {
	u, err := s.userKeyE()
	if err != nil {
		return err
	}
	for try := 0; ; try++ {
		ch, err := s.challengeE()
		if err != nil {
			return err
		}
		c, r, _, err := s.sendE("POST", "/api/v1/auth/reauth", nil, ch, s.clientKey(), u)
		if err != nil {
			return err
		}
		if c == 429 && try < maxRateRetries {
			time.Sleep(rateRetryWait)
			continue
		}
		if c != 200 {
			return fmt.Errorf("本人確認に失敗: %s", apiErrSummary(c, r))
		}
		return nil
	}
}

func newState(raw, pin string) *state {
	u := must(url.Parse(raw))
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback()))) {
		log.Fatal("https を使ってください")
	}
	if utf8.RuneCountInString(pin) < minPIN {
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
		log.Fatalf("まだ登録されていません（%s がありません）。\n先に `shubctl pair <URL> <名前>` を実行し、表示された英数字 8 文字コード (XXXX-XXXX) を\nサーバーで `smcphub pair XXXX-XXXX`（2台目以降は既存の端末で `shubctl approve XXXX-XXXX`）で承認してください。", file())
	}
	s := &state{}
	must(0, json.Unmarshal(b, s))
	return s
}

// register は新規クライアント登録 (pair) の鍵生成と POST /api/v1/pairing の共通部分。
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
	cached = user // 承認後のログインでは PIN を聞き直さない (1回のコマンドでは1度だけ)
	fields["client_key"], fields["user_key"] = public(s.clientKey()), public(user)
	code, b := s.send("POST", uri, must(json.Marshal(fields)), hub.RegisterChallenge, s.clientKey(), user)
	if code != 201 {
		log.Fatalf("登録失敗 (%d): %s", code, b)
	}
	return s, b
}

// 承認待ちポーリングの間隔と上限 (テストで短縮する)。
var (
	pairPollInterval = 3 * time.Second
	pairWaitTimeout  = 15 * time.Minute
)

// runPair は `shubctl pair <URL> <名前>` (と非推奨の別名 register)。
// 鍵を生成して POST /api/v1/pairing を呼び、英数字8文字コード (XXXX-XXXX) を大きく表示し、
// 承認を待って、承認後にログインする。
func runPair(rawURL, name string, deprecated bool) error {
	if deprecated {
		fmt.Fprintln(os.Stderr, "注意: `shubctl register` は非推奨です。同じ動きの `shubctl pair <URL> <名前>` を使ってください。")
	}
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("使い方: shubctl pair <URL> <名前>")
	}
	s, b := register(rawURL, "/api/v1/pairing", map[string]string{"name": name, "kind": "client"})
	var p struct {
		ID     string `json:"id"`
		Code   string `json:"code"`
		Secret string `json:"poll_secret"`
	}
	must(0, json.Unmarshal(b, &p))
	code := p.Code
	if normalized, ok := hub.NormalizePairingCode(p.Code); ok {
		code = hub.FormatPairingCode(normalized)
	}
	fmt.Println()
	fmt.Println("==================================================")
	fmt.Println("  この端末のペアリングコード（10分間有効・1回限り）")
	fmt.Println()
	fmt.Printf("        %s\n", code)
	fmt.Println()
	fmt.Println("  承認するには:")
	fmt.Printf("    1台目 (Owner 不在):  サーバーで  sudo -u smcphub smcphub -config /etc/smcphub/hub.toml pair %s\n", code)
	fmt.Printf("    2台目以降:           既存の端末で  shubctl approve %s\n", code)
	fmt.Println("                         (既存の WebUI の「8文字コードで承認」でも可)")
	fmt.Println("==================================================")
	fmt.Println()
	deadline := time.Now().Add(pairWaitTimeout)
	for {
		if time.Now().After(deadline) {
			return errors.New("ペアリングの待機がタイムアウトしました (15分)")
		}
		time.Sleep(pairPollInterval)
		status, r := s.send("GET", "/api/v1/pairing/"+url.PathEscape(p.ID), nil, "", nil, nil, "X-Poll-Secret", p.Secret)
		var out struct {
			Status   string
			ClientID string `json:"client_id"`
		}
		if status != 200 || json.Unmarshal(r, &out) != nil {
			return fmt.Errorf("失敗しました: %s", r)
		}
		if out.Status == "approved" {
			s.ClientID = out.ClientID
			s.save()
			if err := s.login(); err != nil {
				return fmt.Errorf("承認後のログインに失敗しました: %v", err)
			}
			fmt.Printf("登録しました: %s\nログインしました（%s）\n", name, s.URL)
			return nil
		}
		if out.Status != "" && out.Status != "pending" {
			return fmt.Errorf("ペアリングが終了しました: %s", out.Status)
		}
	}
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
		// `shubctl help snp` / `shubctl help snp approve` must work without client.json.
		if len(r.args) > 0 && r.args[0] == "snp" {
			if len(r.args) > 1 {
				if h := snpSubHelp(r.args[1]); h != "" {
					fmt.Println(h)
					return nil
				}
			}
			fmt.Println(snpHelpText())
			return nil
		}
		fmt.Print(helpText())
		return nil
	case "version":
		if len(r.args) > 0 && (r.args[0] == "--all" || r.args[0] == "-a" || r.args[0] == "all") {
			return cliVersionAll(load())
		}
		fmt.Printf("shubctl v%s\n", Version)
		return nil
	case "tui-or-help":
		if isTTY() {
			return runTUI()
		}
		fmt.Print(helpText())
		return nil
	case "tui":
		if !isTTY() {
			return errors.New("TUI は対話端末（TTY）でのみ開けます。コマンドの一覧は `shubctl help` です")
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
	case "snp":
		// Support `shubctl snp [--help|-h|help]` and `shubctl snp <sub> --help`
		// before load() so they work even when client.json is absent.
		if len(r.args) == 0 || isSNPHelpArg(r.args[0]) {
			fmt.Println(snpHelpText())
			return nil
		}
		if len(r.args) > 1 && isSNPHelpArg(r.args[1]) {
			if h := snpSubHelp(r.args[0]); h != "" {
				fmt.Println(h)
				return nil
			}
		}
		return cliSNP(load(), r.args)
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
	case "badges":
		return cliBadges(load(), r.args)
	case "activity":
		return cliActivity(load(), r.args)
	case "board":
		return cliBoard(load(), r.args)
	case "screen":
		return cliScreen(load(), r.args)
	case "clipboard":
		return cliClipboard(load(), r.args)
	case "mail":
		return cliMail(load(), r.args)
	case "guides":
		return cliGuides(load(), r.args)
	case "guide":
		return cliGuide(load(), r.args)
	case "update":
		return cliUpdate(r.args)
	case "service":
		return cliService(r.args)
	case "logs":
		return cliLogs(load(), r.args)
	case "log":
		return cliLog(load(), r.args)
	case "files":
		return cliFiles(load(), r.args)
	case "settings":
		return cliSettings(load(), r.args)
	case "setting":
		return cliSetting(load(), r.args)
	case "jobs":
		return cliJobs(load(), r.args)
	case "job":
		return cliJob(load(), r.args)
	case "ai-tasks":
		return cliAITasks(load(), r.args)
	case "ai-task":
		return cliAITask(load(), r.args)
	case "sessions", "session":
		return cliSessions(load(), r.args)
	case "oauth":
		return cliOAuth(load(), r.args)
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
			return route{}, fmt.Errorf("使い方: shubctl %s <パス> [JSON] [If-Match]", m)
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
		return route{cmd: "help", args: a[1:]}, nil
	case "version", "-version", "--version", "-v":
		return route{cmd: "version", args: a[1:]}, nil
	case "tui", "ui", "menu":
		return route{cmd: "tui"}, nil
	case "register", "pair", "upload", "download", "push", "pull",
		"status", "approve", "devices", "device", "clients", "client", "ai",
		"grants", "grant", "approvals", "allow", "deny", "audit", "stops", "stop", "resume",
		"badges", "activity", "board", "screen", "clipboard", "mail", "guides", "guide", "update",
		"service", "logs", "log", "files", "settings", "setting", "jobs", "job",
		"ai-tasks", "ai-task", "sessions", "session", "oauth", "snp":
		return route{cmd: head, args: a[1:]}, nil
	}
	return route{}, fmt.Errorf("不明なコマンドです: %s\n`shubctl help` で使い方を確認できます。", head)
}

// runRaw は従来の生API呼び出し: shubctl GET|POST|PUT|DELETE|PATCH /api/... [JSON] [If-Match]。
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

// runLegacy は従来からのコマンド (pair と旧名 register / upload / download / push / pull) を動かす。
func runLegacy(r route) error {
	a := append([]string{r.cmd}, r.args...)
	if a[0] == "pair" || a[0] == "register" {
		deprecated := a[0] == "register"
		if deprecated && len(a) == 4 {
			return fmt.Errorf("旧来の `shubctl register <URL> <コード> <名前>` は廃止されました。\n  端末側: shubctl pair <URL> <名前>  で英数字 8 文字コード (XXXX-XXXX) を表示\n  サーバー側 (1台目): smcphub pair XXXX-XXXX  (Owner を自動作成)\n  2台目以降: 既存の端末で shubctl approve XXXX-XXXX")
		}
		if len(a) != 3 {
			return fmt.Errorf("使い方: shubctl pair <URL> <名前>")
		}
		return runPair(a[1], a[2], deprecated)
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
	return fmt.Errorf("使い方:\n  shubctl pair <URL> <名前>\n  shubctl upload <ファイル> [upload_id]\n  shubctl download <ファイルID> <保存先>\n  shubctl push <PCのID> <PCのパス> [共有名]\n  shubctl pull <PCのID> <ファイルID> <PCのパス> [上書き前のsha256]\n  shubctl <METHOD> <パス> [JSON] [If-Match]\nコマンドの一覧は `shubctl help` です。")
}
