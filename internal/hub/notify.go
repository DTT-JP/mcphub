// AI起動用メール通知フック(Resend API / SMTP 切替式)。
// 本文には秘密情報や外部引用を一切入れず、seq と call_id のみ送る。
package hub

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/smtp"
	"regexp"
	"strings"
	"time"
)

const resendEndpoint = "https://api.resend.com/emails"

var safeCallID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func hasHeaderInjection(s string) bool {
	return strings.ContainsAny(s, "\r\n")
}

// notifyCallTrigger は対象がメール通知ONのAIであれば最小通知メールを非同期で送る。
func (h *Hub) notifyCallTrigger(seq int64, callID, targetID string) {
	if h.NotifyDriver == "" || h.NotifyFrom == "" {
		return
	}
	if !safeCallID.MatchString(callID) || hasHeaderInjection(h.NotifyFrom) {
		return
	}
	var to string
	var enabled bool
	var kind string
	err := h.db.QueryRow(`SELECT kind,coalesce(notify_email,''),notify_enabled FROM principals WHERE id=? AND disabled=0`, targetID).
		Scan(&kind, &to, &enabled)
	if err != nil || kind != "ai" || !enabled || to == "" || hasHeaderInjection(to) || !strings.Contains(to, "@") {
		return
	}
	subject := fmt.Sprintf("[mcp-trigger] seq=%d", seq)
	body := fmt.Sprintf("seq=%d\ncall_id=%s\n", seq, callID)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var sendErr error
		switch h.NotifyDriver {
		case "resend":
			sendErr = h.sendResendTrigger(ctx, to, subject, body)
		case "smtp":
			sendErr = h.sendSMTPTrigger(ctx, to, subject, body)
		default:
			sendErr = errors.New("unknown notify_driver")
		}
		if sendErr != nil {
			h.audit(targetID, "notify.email", callID, false, h.NotifyDriver)
			return
		}
		h.audit(targetID, "notify.email", callID, true, h.NotifyDriver)
	}()
}

func (h *Hub) sendResendTrigger(ctx context.Context, to, subject, body string) error {
	if h.ResendAPIKey == "" {
		return errors.New("RESEND_API_KEY is empty")
	}
	payload, err := json.Marshal(map[string]any{
		"from":    h.NotifyFrom,
		"to":      []string{to},
		"subject": subject,
		"text":    body,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, resendEndpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+h.ResendAPIKey)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 10 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("resend status %d", res.StatusCode)
	}
	return nil
}

func (h *Hub) sendSMTPTrigger(ctx context.Context, to, subject, body string) error {
	if h.SMTPHost == "" || hasHeaderInjection(h.SMTPHost) || hasHeaderInjection(h.SMTPUser) {
		return errors.New("invalid smtp config")
	}
	port := h.SMTPPort
	if port <= 0 {
		port = 587
	}
	addr := fmt.Sprintf("%s:%d", h.SMTPHost, port)
	d := net.Dialer{Timeout: 8 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	c, err := smtp.NewClient(conn, h.SMTPHost)
	if err != nil {
		return err
	}
	defer c.Quit()
	if ok, _ := c.Extension("STARTTLS"); !ok {
		return errors.New("smtp server does not support STARTTLS")
	}
	if err := c.StartTLS(&tls.Config{ServerName: h.SMTPHost, MinVersion: tls.VersionTLS12}); err != nil {
		return err
	}
	if h.SMTPUser != "" && h.SMTPPass != "" {
		auth := smtp.PlainAuth("", h.SMTPUser, h.SMTPPass, h.SMTPHost)
		if err := c.Auth(auth); err != nil {
			return err
		}
	}
	if err := c.Mail(h.NotifyFrom); err != nil {
		return err
	}
	if err := c.Rcpt(to); err != nil {
		return err
	}
	wc, err := c.Data()
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s",
		h.NotifyFrom, to, subject, body)
	if _, err := wc.Write([]byte(msg)); err != nil {
		wc.Close()
		return err
	}
	return wc.Close()
}
