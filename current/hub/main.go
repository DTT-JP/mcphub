// MCP Hub: 標準ライブラリだけで動く最小版
package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Client struct {
	ID, Name, SecretHash string
	RedirectURIs         []string
	Created              time.Time
}

type Grant struct {
	ID, Kind, Name, ClientID string // Kind: static | oauth
	AccessHash, RefreshHash  string
	AccessExp, RefreshExp    time.Time
	Created, LastUsed        time.Time
	LastIP, Agent            string
	Disabled                 bool
}

type State struct {
	Clients map[string]*Client
	Grants  map[string]*Grant
	Devices map[string]*Device
}

type LogEntry struct {
	Time                              time.Time
	Who, IP, Method, Tool, Args, Note string
}

var (
	mu                          sync.Mutex // state とログを守る
	state                       = State{Clients: map[string]*Client{}, Grants: map[string]*Grant{}, Devices: map[string]*Device{}}
	baseURL, adminPass, dataDir string
)

func random() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// save は mu を持った状態で呼ぶ
func save() {
	b, _ := json.MarshalIndent(state, "", " ")
	tmp := filepath.Join(dataDir, "state.tmp")
	err := os.WriteFile(tmp, b, 0o600)
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dataDir, "state.json"))
	}
	if err != nil {
		log.Println("save:", err)
	}
}

func addLog(e LogEntry) {
	mu.Lock()
	defer mu.Unlock()
	e.Time = time.Now()
	p := filepath.Join(dataDir, "log.jsonl")
	if s, err := os.Stat(p); err == nil && s.Size() > 5<<20 {
		os.Rename(p, p+".1")
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		log.Println("log:", err)
		return
	}
	defer f.Close()
	json.NewEncoder(f).Encode(e)
}

func recentLogs(n int) (out []LogEntry) {
	mu.Lock()
	b, _ := os.ReadFile(filepath.Join(dataDir, "log.jsonl"))
	mu.Unlock()
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	for i := len(lines) - 1; i >= 0 && len(out) < n; i-- {
		var e LogEntry
		if json.Unmarshal([]byte(lines[i]), &e) == nil {
			out = append(out, e)
		}
	}
	return
}

// 127.0.0.1 で待ち受けて Tunnel 経由にする前提で CF-Connecting-IP を信用する
func clientIP(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if v := r.Header.Get("CF-Connecting-IP"); v != "" {
			return v
		}
	}
	return host
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (s *statusWriter) WriteHeader(c int) {
	s.code = c
	s.ResponseWriter.WriteHeader(c)
}

func routes() http.Handler {
	m := http.NewServeMux()
	mcpRoutes(m)
	oauthRoutes(m)
	adminRoutes(m)
	deviceRoutes(m)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := int64(1 << 20)
		if r.URL.Path == "/agent/result" || r.URL.Path == "/mcp" {
			limit = 8 << 20
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		rec := &statusWriter{w, 200}
		m.ServeHTTP(rec, r)
		p := r.URL.Path
		if rec.code >= 400 && (p == "/mcp" || p == "/register" || p == "/token" || p == "/authorize" || strings.HasPrefix(p, "/.well-known/")) {
			addLog(LogEntry{Who: r.UserAgent(), IP: clientIP(r), Method: r.Method + " " + p, Note: "失敗 " + strconv.Itoa(rec.code)})
		}
	})
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	baseURL = strings.TrimRight(env("HUB_URL", "https://mcp.dttjp.com"), "/")
	adminPass = os.Getenv("HUB_ADMIN_PASSWORD")
	dataDir = env("HUB_DATA", "./data")
	if len(adminPass) < 12 {
		log.Fatal("HUB_ADMIN_PASSWORD を12文字以上で設定してください")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		log.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dataDir, "state.json"))
	if err == nil {
		err = json.Unmarshal(b, &state)
	}
	if err != nil && !os.IsNotExist(err) {
		log.Fatal("state.json:", err)
	}
	addr := env("HUB_ADDR", "127.0.0.1:8080")
	log.Println("listening on", addr, "as", baseURL)
	s := &http.Server{Addr: addr, Handler: routes(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second}
	log.Fatal(s.ListenAndServe())
}
