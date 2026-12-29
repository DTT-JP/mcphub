package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type client struct {
	base  string
	token string
	hc    *http.Client
}

func newClient(base, token string) *client {
	return &client{base: strings.TrimRight(base, "/"), token: token, hc: &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			MaxIdleConns:          16,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 40 * time.Second,
		},
	}}
}

type httpErr struct {
	Status  int
	Code    string
	Message string
}

func (e *httpErr) Error() string {
	return fmt.Sprintf("HTTP %d %s %s", e.Status, e.Code, e.Message)
}

func (c *client) do(ctx context.Context, method, path string, body io.Reader, length int64, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	if body != nil && length >= 0 {
		req.ContentLength = length
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("User-Agent", "mcphub-agent/"+agentVersion)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return c.hc.Do(req)
}

func respError(res *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(res.Body, 8192))
	var e struct{ Code, Message string }
	json.Unmarshal(b, &e)
	return &httpErr{Status: res.StatusCode, Code: e.Code, Message: e.Message}
}

type heartbeatBody struct {
	Version  string  `json:"version"`
	Stopped  bool    `json:"stopped"`
	CPU      float64 `json:"cpu"`
	MemUsed  int64   `json:"mem_used"`
	MemTotal int64   `json:"mem_total"`
}

type heartbeatResp struct {
	Stopped         bool             `json:"stopped"`
	HubVersion      string           `json:"hub_version"`
	MinAgentVersion string           `json:"min_agent_version"`
	Settings        map[string]int64 `json:"settings"`
}

func (c *client) heartbeat(ctx context.Context, hb heartbeatBody) (*heartbeatResp, error) {
	b, _ := json.Marshal(hb)
	res, err := c.do(ctx, http.MethodPost, "/agent/v1/heartbeat", bytes.NewReader(b), int64(len(b)),
		map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, respError(res)
	}
	var out heartbeatResp
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

type job struct {
	ID         string         `json:"id"`
	Kind       string         `json:"kind"`
	Args       map[string]any `json:"args"`
	TimeoutSec int64          `json:"timeout_sec"`
}

type pollResp struct {
	Jobs   []job    `json:"jobs"`
	Cancel []string `json:"cancel"`
}

// poll は 204 なら nil を返す(仕事なし)。
func (c *client) poll(ctx context.Context) (*pollResp, error) {
	res, err := c.do(ctx, http.MethodGet, "/agent/v1/poll", nil, -1, nil)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case 204:
		return nil, nil
	case 200:
		var out pollResp
		if err := json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&out); err != nil {
			return nil, err
		}
		return &out, nil
	}
	return nil, respError(res)
}

func (c *client) event(ctx context.Context, jobID string, payload []byte) error {
	res, err := c.do(ctx, http.MethodPost, "/agent/v1/jobs/"+jobID+"/events", bytes.NewReader(payload), int64(len(payload)),
		map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 204 {
		return respError(res)
	}
	return nil
}

// uploadLive はライブ撮影のフレーム (生バイナリ) を Hub の /agent/v1/jobs/{id}/live へ送る。
// 画像は base64 JSON にせず、メタ情報はヘッダで渡す (#27)。
func (c *client) uploadLive(ctx context.Context, jobID string, cpt *Capture) error {
	sanitize := func(s string) string {
		s = strings.ReplaceAll(s, "\r", " ")
		s = strings.ReplaceAll(s, "\n", " ")
		return strings.TrimSpace(s)
	}
	fw, fh := cpt.Width, cpt.Height
	if fw <= 0 || fh <= 0 {
		fw, fh = cpt.Rect.Width, cpt.Rect.Height
	}
	headers := map[string]string{
		"Content-Type":         cpt.MimeType,
		"X-Mcphub-Capture-Id":  sanitize(cpt.CaptureID),
		"X-Mcphub-Width":       strconv.Itoa(fw),
		"X-Mcphub-Height":      strconv.Itoa(fh),
		"X-Mcphub-Rect-X":      strconv.Itoa(cpt.Rect.X),
		"X-Mcphub-Rect-Y":      strconv.Itoa(cpt.Rect.Y),
		"X-Mcphub-Rect-Width":  strconv.Itoa(cpt.Rect.Width),
		"X-Mcphub-Rect-Height": strconv.Itoa(cpt.Rect.Height),
	}
	if cpt.WindowTitle != "" {
		headers["X-Mcphub-Window-Title"] = sanitize(cpt.WindowTitle)
	}
	if cpt.App != "" {
		headers["X-Mcphub-App"] = sanitize(cpt.App)
	}
	if cpt.CaptureMode != "" {
		headers["X-Mcphub-Capture-Mode"] = sanitize(cpt.CaptureMode)
	}
	body := cpt.Raw
	if len(body) == 0 && cpt.ImageBase64 != "" {
		if b, err := base64.StdEncoding.DecodeString(cpt.ImageBase64); err == nil {
			body = b
		}
	}
	res, err := c.do(ctx, http.MethodPost, "/agent/v1/jobs/"+jobID+"/live", bytes.NewReader(body), int64(len(body)), headers)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 204 {
		return respError(res)
	}
	return nil
}

func (c *client) upload(ctx context.Context, jobID string, r io.Reader, size int64) error {
	res, err := c.do(ctx, http.MethodPut, "/agent/v1/jobs/"+jobID+"/content", r, size,
		map[string]string{"Content-Type": "application/octet-stream"})
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 204 {
		return respError(res)
	}
	return nil
}

func (c *client) download(ctx context.Context, jobID string) (io.ReadCloser, error) {
	res, err := c.do(ctx, http.MethodGet, "/agent/v1/jobs/"+jobID+"/content", nil, -1, nil)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != 200 {
		defer res.Body.Close()
		return nil, respError(res)
	}
	return res.Body, nil
}

type pairStart struct {
	ID         string `json:"id"`
	Code       string `json:"code"`
	PollSecret string `json:"poll_secret"`
}

func (c *client) startPairing(ctx context.Context, name string) (*pairStart, error) {
	b, _ := json.Marshal(map[string]string{"name": name, "kind": "device"})
	res, err := c.do(ctx, http.MethodPost, "/api/v1/pairing", bytes.NewReader(b), int64(len(b)),
		map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 201 {
		return nil, respError(res)
	}
	var out pairStart
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

type pairStatus struct {
	Status string `json:"status"`
	Token  string `json:"token"`
}

func (c *client) pollPairing(ctx context.Context, id, secret string) (*pairStatus, error) {
	res, err := c.do(ctx, http.MethodGet, "/api/v1/pairing/"+id, nil, -1, map[string]string{"X-Poll-Secret": secret})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, respError(res)
	}
	var out pairStatus
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}
