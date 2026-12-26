package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

type Device struct {
	ID, Name, TokenHash, Info string
	Enabled                   bool
	LastSeen                  time.Time
	Online                    bool `json:"-"`
}

type job struct {
	ID   string         `json:"id"`
	Tool string         `json:"tool"`
	Args map[string]any `json:"args"`
}
type reply struct {
	Text  string `json:"text"`
	Image string `json:"image"`
	Error bool   `json:"error"`
}
type waiter struct {
	device string
	ch     chan reply
}

var (
	queues  = map[string]chan job{} // mu で保護
	waiters = map[string]waiter{}
)

func queue(id string) chan job {
	if queues[id] == nil {
		queues[id] = make(chan job, 16)
	}
	return queues[id]
}

func addDevice(name, session string) {
	if name == "" {
		return
	}
	tok := "dev_" + random()
	mu.Lock()
	defer mu.Unlock()
	for id, d := range state.Devices {
		if d.Name == name {
			delete(state.Devices, id)
		}
	}
	d := &Device{ID: random()[:12], Name: name, TokenHash: hash(tok), Enabled: true}
	state.Devices[d.ID] = d
	flash[session] = tok
	save()
}

func deviceAuth(r *http.Request) string {
	h := hash(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	mu.Lock()
	defer mu.Unlock()
	for _, d := range state.Devices {
		if d.TokenHash == h && d.Enabled {
			d.LastSeen, d.Info = time.Now(), r.UserAgent()
			return d.ID
		}
	}
	return ""
}

func deviceRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /agent/poll", func(w http.ResponseWriter, r *http.Request) {
		id := deviceAuth(r)
		if id == "" {
			w.WriteHeader(401)
			return
		}
		mu.Lock()
		q := queue(id)
		mu.Unlock()
		select {
		case j := <-q:
			writeJSON(w, 200, j)
		case <-time.After(25 * time.Second):
			w.WriteHeader(204)
		case <-r.Context().Done():
		}
	})
	m.HandleFunc("POST /agent/result", func(w http.ResponseWriter, r *http.Request) {
		id := deviceAuth(r)
		var out reply
		if id == "" || json.NewDecoder(r.Body).Decode(&out) != nil {
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		x, ok := waiters[r.URL.Query().Get("id")]
		if ok && x.device == id {
			delete(waiters, r.URL.Query().Get("id"))
			x.ch <- out
		}
		mu.Unlock()
		w.WriteHeader(204)
	})
}

// 名前 | 読み取り専用 | 引数(* は必須, # は数値) | 説明
var specs = []string{
	"list_devices|r||List devices and whether they are online",
	"run_command||command* timeout_sec#|Run a command (PowerShell on Windows, sh elsewhere). Max 85 sec",
	"list_dir|r|path*|List a directory",
	"read_file|r|path* offset# limit#|Read a text file by byte offset",
	"write_file||path* content*|Create or overwrite a file",
	"edit_file||path* old* new*|Replace text that occurs exactly once",
	"ui_windows|r||Windows only: list top level windows with their handles",
	"ui_tree|r|window* depth# query|Windows only: UI elements of a window handle, with element ids",
	"ui_click||id x# y#|Windows only: click an element id, or screen coordinates",
	"ui_set_text||id* text*|Windows only: set text of an element",
	"ui_keys||keys*|Windows only: send keys in .NET SendKeys syntax",
	"screenshot|r||Windows only: capture the screen",
}

func deviceTools() (out []any) {
	for _, s := range specs {
		f := strings.Split(s, "|")
		props, req := map[string]any{}, []string{}
		if f[0] != "list_devices" {
			props["device"], req = map[string]any{"type": "string"}, []string{"device"}
		}
		for _, a := range strings.Fields(f[2]) {
			typ, name := "string", strings.TrimRight(a, "*#")
			if strings.HasSuffix(a, "#") {
				typ = "integer"
			}
			if strings.HasSuffix(a, "*") {
				req = append(req, name)
			}
			props[name] = map[string]any{"type": typ}
		}
		t := tool(f[0], f[3], f[1] == "r", props, req)
		t["annotations"].(map[string]any)["destructiveHint"] = f[1] != "r"
		out = append(out, t)
	}
	return
}

func callDevice(ctx context.Context, name string, args map[string]any) (any, bool) {
	out := func(r reply) (any, bool) {
		c := []any{map[string]any{"type": "text", "text": r.Text}}
		if r.Image != "" {
			c = append(c, map[string]any{"type": "image", "data": r.Image, "mimeType": "image/jpeg"})
		}
		return map[string]any{"content": c, "isError": r.Error}, r.Error
	}
	fail := func(s string) (any, bool) { return out(reply{Text: s, Error: true}) }
	known := false
	for _, s := range specs {
		known = known || strings.HasPrefix(s, name+"|")
	}
	if !known {
		return fail("unknown tool")
	}
	mu.Lock()
	var target *Device
	list := ""
	for _, d := range state.Devices {
		if !d.Enabled {
			continue
		}
		status := "offline"
		if time.Since(d.LastSeen) < time.Minute {
			status = "online"
		}
		list += d.Name + " (" + status + ", " + d.Info + ")\n"
		if d.Name == args["device"] && status == "online" {
			target = d
		}
	}
	if name == "list_devices" {
		mu.Unlock()
		return out(reply{Text: list})
	}
	if target == nil {
		mu.Unlock()
		return fail("device is offline, disabled or unknown")
	}
	j := job{ID: random(), Tool: name, Args: args}
	x := waiter{target.ID, make(chan reply, 1)}
	q := queue(target.ID)
	select {
	case q <- j:
		waiters[j.ID] = x
		mu.Unlock()
	default:
		mu.Unlock()
		return fail("device is busy")
	}
	defer func() { mu.Lock(); delete(waiters, j.ID); mu.Unlock() }()
	select {
	case r := <-x.ch:
		return out(r)
	case <-time.After(95 * time.Second):
	case <-ctx.Done():
	}
	return fail("timeout: the operation may still be running on the device")
}
