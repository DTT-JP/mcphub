// 人間用の管理画面
package main

import (
	"crypto/subtle"
	_ "embed"
	"html/template"
	"net/http"
	"slices"
	"strings"
	"time"
)

//go:embed ui.html
var uiHTML string

var jst = time.FixedZone("JST", 9*3600)

var tmpl = template.Must(template.New("ui").Funcs(template.FuncMap{
	"at": func(t time.Time) string {
		if t.IsZero() {
			return "未使用"
		}
		return t.In(jst).Format("01/02 15:04:05")
	},
}).Parse(uiHTML))

var (
	sessions = map[string]time.Time{} // mu で保護
	fails    = map[string][]time.Time{}
	flash    = map[string]string{} // 発行直後のトークンを1回だけ表示
)

func render(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	tmpl.ExecuteTemplate(w, name, data)
}

func sameOrigin(r *http.Request) bool { return r.Header.Get("Origin") == baseURL }

// 15分で5回失敗したIPはしばらく拒否
func checkPassword(r *http.Request, p string) (bool, string) {
	mu.Lock()
	defer mu.Unlock()
	ip := clientIP(r)
	fails[ip] = slices.DeleteFunc(fails[ip], func(t time.Time) bool { return time.Since(t) > 15*time.Minute })
	if len(fails[ip]) >= 5 {
		return false, "失敗が多いため、15分ほど待ってください"
	}
	if subtle.ConstantTimeCompare([]byte(hash(p)), []byte(hash(adminPass))) == 1 {
		delete(fails, ip)
		return true, ""
	}
	fails[ip] = append(fails[ip], time.Now())
	return false, "パスワードが違います"
}

func loggedIn(r *http.Request) bool {
	c, err := r.Cookie("hub_session")
	if err != nil {
		return false
	}
	mu.Lock()
	defer mu.Unlock()
	return time.Now().Before(sessions[hash(c.Value)])
}

func dashboard(w http.ResponseWriter, newToken string) {
	mu.Lock()
	grants := make([]Grant, 0, len(state.Grants))
	for _, g := range state.Grants {
		grants = append(grants, *g)
	}
	devices := []Device{}
	for _, d := range state.Devices {
		x := *d
		x.Online = time.Since(x.LastSeen) < time.Minute
		devices = append(devices, x)
	}
	mu.Unlock()
	slices.SortFunc(devices, func(a, b Device) int { return strings.Compare(a.Name, b.Name) })
	slices.SortFunc(grants, func(a, b Grant) int { return b.Created.Compare(a.Created) })
	render(w, "dashboard", map[string]any{"Grants": grants, "Devices": devices, "Logs": recentLogs(100), "Token": newToken, "URL": baseURL + "/mcp"})
}

func adminRoutes(m *http.ServeMux) {
	m.Handle("GET /{$}", http.RedirectHandler("/admin", http.StatusFound))
	m.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) {
		if !loggedIn(r) {
			render(w, "login", "")
			return
		}
		c, _ := r.Cookie("hub_session")
		mu.Lock()
		tok := flash[hash(c.Value)]
		delete(flash, hash(c.Value))
		mu.Unlock()
		dashboard(w, tok)
	})
	m.HandleFunc("POST /admin/{action}", func(w http.ResponseWriter, r *http.Request) {
		if !sameOrigin(r) {
			http.Error(w, "forbidden", 403)
			return
		}
		action := r.PathValue("action")
		if action == "login" {
			ok, why := checkPassword(r, r.PostFormValue("password"))
			if !ok {
				render(w, "login", why)
				return
			}
			s := random()
			mu.Lock()
			sessions[hash(s)] = time.Now().Add(12 * time.Hour)
			mu.Unlock()
			http.SetCookie(w, &http.Cookie{Name: "hub_session", Value: s, Path: "/admin", MaxAge: 43200,
				HttpOnly: true, Secure: strings.HasPrefix(baseURL, "https:"), SameSite: http.SameSiteLaxMode})
			http.Redirect(w, r, "/admin", http.StatusSeeOther)
			return
		}
		if !loggedIn(r) {
			http.Error(w, "forbidden", 403)
			return
		}
		switch action {
		case "device":
			c, _ := r.Cookie("hub_session")
			addDevice(strings.TrimSpace(r.PostFormValue("name")), hash(c.Value))
		case "create":
			name := strings.TrimSpace(r.PostFormValue("name"))
			if name == "" {
				name = "token"
			}
			tok := "hub_" + random()
			g := &Grant{ID: random()[:12], Kind: "static", Name: name, AccessHash: hash(tok), Created: time.Now()}
			mu.Lock()
			for id, old := range state.Grants {
				if old.Kind == "static" && old.Name == name {
					delete(state.Grants, id)
				}
			}
			state.Grants[g.ID] = g
			save()
			mu.Unlock()
			c, _ := r.Cookie("hub_session")
			mu.Lock()
			flash[hash(c.Value)] = tok
			mu.Unlock()
		case "toggle":
			mu.Lock()
			if g := state.Grants[r.PostFormValue("id")]; g != nil {
				g.Disabled = !g.Disabled
			}
			if d := state.Devices[r.PostFormValue("id")]; d != nil {
				d.Enabled = !d.Enabled
			}
			save()
			mu.Unlock()
		case "logout":
			c, _ := r.Cookie("hub_session")
			mu.Lock()
			delete(sessions, hash(c.Value))
			mu.Unlock()
		}
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
	})
}
