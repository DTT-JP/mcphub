// 端末側クライアント。Hub へ取りに行くのでポート開放は不要
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

//go:embed ui.ps1
var uiScript []byte

type reply struct {
	Text  string `json:"text"`
	Image string `json:"image"`
	Error bool   `json:"error"`
}

var cfg struct{ URL, Token string }

func command(timeout int, env string, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	c.Env = append(os.Environ(), "HUB_ARGS="+env)
	prepare(c)
	b, err := c.CombinedOutput()
	if ctx.Err() != nil {
		err = fmt.Errorf("timeout after %d sec", timeout)
	}
	return string(b), err
}

func run(tool string, a map[string]any) (r reply) {
	str := func(k string) string { s, _ := a[k].(string); return s }
	num := func(k string, d int) int {
		if f, ok := a[k].(float64); ok && f > 0 {
			return int(f)
		}
		return d
	}
	var err error
	switch tool {
	case "run_command":
		t := min(num("timeout_sec", 60), 85)
		if runtime.GOOS == "windows" {
			r.Text, err = command(t, "", "powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
				"[Console]::OutputEncoding=[Text.Encoding]::UTF8; "+str("command"))
		} else {
			r.Text, err = command(t, "", "sh", "-c", str("command"))
		}
	case "list_dir":
		var es []os.DirEntry
		es, err = os.ReadDir(str("path"))
		for _, e := range es {
			n := e.Name()
			if e.IsDir() {
				n += "/"
			}
			r.Text += n + "\n"
		}
	case "read_file":
		var f *os.File
		if f, err = os.Open(str("path")); err == nil {
			defer f.Close()
			b := make([]byte, min(num("limit", 50000), 50000))
			n, e := f.ReadAt(b, int64(num("offset", 0)))
			if e != io.EOF {
				err = e
			}
			r.Text = string(b[:n])
		}
	case "write_file":
		err = os.WriteFile(str("path"), []byte(str("content")), 0o644)
		r.Text = "written"
	case "edit_file":
		var b []byte
		if b, err = os.ReadFile(str("path")); err == nil {
			if n := strings.Count(string(b), str("old")); str("old") == "" || n != 1 {
				err = fmt.Errorf("old must occur exactly once (found %d)", n)
			} else {
				err = os.WriteFile(str("path"), []byte(strings.Replace(string(b), str("old"), str("new"), 1)), 0o644)
				r.Text = "edited"
			}
		}
	default:
		if runtime.GOOS != "windows" {
			return reply{Text: "this tool is Windows only", Error: true}
		}
		p := filepath.Join(filepath.Dir(exePath()), "ui.ps1")
		if err = os.WriteFile(p, uiScript, 0o600); err != nil {
			break
		}
		j, _ := json.Marshal(map[string]any{"tool": tool, "args": a})
		var out string
		out, err = command(60, string(j), "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-STA", "-File", p)
		if tool == "screenshot" && err == nil {
			r.Text, r.Image, _ = strings.Cut(strings.TrimSpace(out), "\n")
			r.Image = strings.TrimSpace(r.Image)
		} else {
			r.Text = out
		}
	}
	if len(r.Text) > 50000 {
		r.Text = strings.ToValidUTF8(r.Text[:50000], "") + "\n...(truncated)"
	}
	if err != nil {
		r.Text += "\n" + err.Error()
		r.Error = true
	}
	return
}

func exePath() string { p, _ := os.Executable(); return p }

var client = &http.Client{Timeout: 40 * time.Second}

func request(method, path string, body []byte) (*http.Response, error) {
	q, err := http.NewRequest(method, cfg.URL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	q.Header.Set("Authorization", "Bearer "+cfg.Token)
	q.Header.Set("User-Agent", "hub-agent/"+runtime.GOOS+"-"+runtime.GOARCH)
	return client.Do(q)
}

func main() {
	dir := filepath.Dir(exePath())
	b, err := os.ReadFile(filepath.Join(dir, "agent.json"))
	if err == nil {
		err = json.Unmarshal(bytes.TrimPrefix(b, []byte("\ufeff")), &cfg)
	}
	if f, e := os.OpenFile(filepath.Join(dir, "agent.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); e == nil {
		log.SetOutput(f)
	}
	if err != nil || !(strings.HasPrefix(cfg.URL, "https://") || strings.HasPrefix(cfg.URL, "http://127.0.0.1")) {
		log.Fatal("agent.json を確認してください: ", err)
	}
	for {
		res, err := request("GET", "/agent/poll", nil)
		if err != nil {
			log.Println(err)
			time.Sleep(5 * time.Second)
			continue
		}
		var j struct {
			ID, Tool string
			Args     map[string]any
		}
		if res.StatusCode == 200 && json.NewDecoder(res.Body).Decode(&j) == nil {
			go func() {
				out, _ := json.Marshal(run(j.Tool, j.Args))
				r, err := request("POST", "/agent/result?id="+j.ID, out)
				if err != nil {
					log.Println(err)
					return
				}
				r.Body.Close()
			}()
		} else if res.StatusCode != 204 {
			log.Println("status", res.StatusCode)
			time.Sleep(10 * time.Second)
		}
		res.Body.Close()
	}
}
