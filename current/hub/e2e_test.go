package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAgent(t *testing.T) {
	dataDir = t.TempDir()
	s := httptest.NewServer(routes())
	defer s.Close()
	baseURL = s.URL
	bin := t.TempDir() + "/agent"
	if out, err := exec.Command("go", "build", "-o", bin, "./agent").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	addDevice("e2e", "s")
	os.WriteFile(filepath.Dir(bin)+"/agent.json", []byte(`{"url":"`+s.URL+`","token":"`+flash["s"]+`"}`), 0o600)
	a := exec.Command(bin)
	a.Start()
	defer func() { a.Process.Kill(); a.Wait() }()
	time.Sleep(time.Second)
	res, failed := callDevice(context.Background(), "run_command", map[string]any{"device": "e2e", "command": "echo hello"})
	if failed || !strings.Contains(fmt.Sprint(res), "hello") {
		t.Fatal(res)
	}
}
