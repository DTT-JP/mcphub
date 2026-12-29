package main

import (
	"context"
	"net/http"
	"os"
	"runtime"
	"time"
)

func newNoRedirectClient() *http.Client {
	return &http.Client{
		Timeout: 25 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func newGetRequest(ctx context.Context, url string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "sagent/"+agentVersion+" (suzume-node-protocol/0.2)")
	return req, nil
}

// snpMounts returns the manifest mounts declared by this Node.
func snpMounts() []any {
	if runtime.GOOS == "windows" {
		// C: drive as POSIX mount /c (default Windows system drive).
		return []any{map[string]any{
			"mount": "/c", "path_style": "windows", "case_sensitive": false, "access": "rw",
			"backend": "local", "supports_symlinks": false,
		}}
	}
	return []any{map[string]any{
		"mount": "/", "path_style": "posix", "case_sensitive": true, "access": "rw",
		"backend": "local", "supports_symlinks": false,
	}}
}

func mountRoot(mount string) string {
	if runtime.GOOS == "windows" {
		// "/c" → "C:\\"; "/" → "C:\\"
		m := mount
		if len(m) >= 2 && m[0] == '/' {
			drive := m[1]
			if drive >= 'a' && drive <= 'z' {
				drive -= 32
			}
			if drive >= 'A' && drive <= 'Z' {
				return string(drive) + ":\\"
			}
		}
		return "C:\\"
	}
	return "/"
}

// hostnameOr returns the OS hostname or a fallback.
func hostnameOr(def string) string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return def
}
