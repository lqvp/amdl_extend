package wrappers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fakeWrapper(t *testing.T, regions string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "rootfs"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/usr/bin/env python3
import argparse, json, time, os, sys
from http.server import BaseHTTPRequestHandler, HTTPServer
p=argparse.ArgumentParser()
p.add_argument('--login', nargs='?')
p.add_argument('--code-from-file', action='store_true')
p.add_argument('--base-dir')
p.add_argument('--host')
p.add_argument('--port', type=int)
p.add_argument('--device-info')
a=p.parse_args()
if a.login is not None:
    print('credentials were '+a.login, flush=True)
    print('2FA: true', flush=True)
    time.sleep(30)
    sys.exit(0)
class H(BaseHTTPRequestHandler):
    def do_GET(self):
        body=json.dumps({'code':0,'msg':'SUCCESS','data':{'regions':%s}}).encode()
        self.send_response(200); self.send_header('content-type','application/json'); self.send_header('content-length',str(len(body))); self.end_headers(); self.wfile.write(body)
    def log_message(self,*args): pass
HTTPServer((a.host,a.port),H).serve_forever()
`, regions)
	binary := filepath.Join(dir, "wrapper-lite-rootless")
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binary
}

func testSupervisor(binary string, port int, lines *[]string) *Supervisor {
	return NewSupervisor(SupervisorOptions{
		Binary: binary, BaseDir: "/data", Host: "127.0.0.1", Port: port,
		StartupTimeout: 3 * time.Second, MaxRestarts: 1,
		LogSink: func(line string) { *lines = append(*lines, line) },
	})
}

func TestSupervisorStartsStopsAndScrubsLoginOutput(t *testing.T) {
	binary := fakeWrapper(t, `['jp']`)
	lines := []string{}
	supervisor := testSupervisor(binary, 0, &lines)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := supervisor.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if !supervisor.Running() || supervisor.BoundPort() == 0 {
		t.Fatalf("not running: port=%d", supervisor.BoundPort())
	}
	status, err := supervisor.Status(ctx)
	if err != nil || ReadinessOfStatus(status).Kind != "serving" {
		t.Fatalf("status=%v err=%v", status, err)
	}
	challenge, err := supervisor.Login(ctx, "user@example.com", "secret-pass")
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(filepath.Dir(binary), "rootfs", "data")
	if err := os.MkdirAll(base, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Submit2FA(challenge.ID, "123456"); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(base, "2fa.txt"))
	if err != nil || string(content) != "123456" {
		t.Fatalf("2fa=%q err=%v", content, err)
	}
	if err := supervisor.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(lines, "\n")
	if strings.Contains(joined, "secret-pass") || strings.Contains(joined, "user@example.com") {
		t.Fatalf("credentials leaked in logs: %s", joined)
	}
	if !strings.Contains(joined, "***") {
		t.Fatalf("no redacted output in logs: %s", joined)
	}
}

func TestSupervisorNoAccountObservation(t *testing.T) {
	binary := fakeWrapper(t, `[]`)
	lines := []string{}
	supervisor := testSupervisor(binary, 0, &lines)
	supervisor.keepRunningWithoutAccount = true
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := supervisor.Start(ctx); err != nil {
		t.Fatal(err)
	}
	readiness := ObserveReadiness(ctx, supervisor)
	if readiness.Kind != "no-account" {
		t.Fatalf("readiness=%#v", readiness)
	}
	_ = supervisor.Stop(ctx)
}

func TestSupervisorAdoptsExistingWrapper(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{"regions":["jp"]}}`))
	}))
	defer server.Close()
	var port int
	_, _ = fmt.Sscanf(server.Listener.Addr().String(), "127.0.0.1:%d", &port)
	lines := []string{}
	supervisor := testSupervisor(filepath.Join(t.TempDir(), "missing"), port, &lines)
	supervisor.adoptExisting = true
	if err := supervisor.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !supervisor.Adopted() || !supervisor.Running() {
		t.Fatalf("not adopted")
	}
	if _, err := supervisor.Login(context.Background(), "u", "p"); err == nil {
		t.Fatal("adopted login unexpectedly allowed")
	}
}

func TestFatalDialogIsLatchedBeforeStatusProbe(t *testing.T) {
	dir := t.TempDir()
	_ = os.Mkdir(filepath.Join(dir, "rootfs"), 0o755)
	binary := filepath.Join(dir, "wrapper-lite-rootless")
	script := "#!/bin/sh\necho 'Device limit reached'\nexit 1\n"
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{}
	supervisor := testSupervisor(binary, 0, &lines)
	err := supervisor.Start(context.Background())
	var fatal FatalWrapperState
	if !errors.As(err, &fatal) {
		t.Fatalf("err=%v", err)
	}
	if supervisor.FatalKind() != "device-limit" || ObserveReadiness(context.Background(), supervisor).Kind != "down" {
		t.Fatalf("fatal kind=%q readiness=%#v", supervisor.FatalKind(), ObserveReadiness(context.Background(), supervisor))
	}
}
