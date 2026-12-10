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
	script := fmt.Sprintf(`#!/usr/bin/env node
const http = require('node:http');
const args = process.argv.slice(2);
function option(name) {
  const index = args.indexOf(name);
  return index >= 0 && index + 1 < args.length ? args[index + 1] : '';
}
if (args.includes('--login')) {
  console.log('credentials were ' + option('--login'));
  console.log('2FA: true');
  setTimeout(() => process.exit(0), 30000);
} else {
  const body = JSON.stringify({code: 0, msg: 'SUCCESS', data: {regions: %s}});
  http.createServer((request, response) => {
    response.writeHead(200, {'content-type': 'application/json', 'content-length': Buffer.byteLength(body)});
    response.end(body);
  }).listen(Number(option('--port')), option('--host'));
}
`, regions)
	binary := filepath.Join(dir, "wrapper-shim")
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binary
}

func testSupervisor(binary, baseDir string, port int, lines *[]string) *Supervisor {
	return NewSupervisor(SupervisorOptions{
		Binary: binary, BaseDir: baseDir, Host: "127.0.0.1", Port: port,
		StartupTimeout: 3 * time.Second, MaxRestarts: 1,
		LogSink: func(line string) { *lines = append(*lines, line) },
	})
}

func TestSupervisorStartsStopsAndScrubsLoginOutput(t *testing.T) {
	binary := fakeWrapper(t, `['jp']`)
	lines := []string{}
	baseDir := t.TempDir()
	supervisor := testSupervisor(binary, baseDir, 0, &lines)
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
	if err := supervisor.Submit2FA(challenge.ID, "123456"); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(baseDir, "2fa.txt"))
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
	supervisor := testSupervisor(binary, t.TempDir(), 0, &lines)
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
	supervisor := testSupervisor(filepath.Join(t.TempDir(), "missing"), t.TempDir(), port, &lines)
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
	binary := filepath.Join(dir, "wrapper-shim")
	script := "#!/bin/sh\necho 'Device limit reached'\nexit 1\n"
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{}
	supervisor := testSupervisor(binary, t.TempDir(), 0, &lines)
	err := supervisor.Start(context.Background())
	var fatal FatalWrapperState
	if !errors.As(err, &fatal) {
		t.Fatalf("err=%v", err)
	}
	if supervisor.FatalKind() != "device-limit" || ObserveReadiness(context.Background(), supervisor).Kind != "down" {
		t.Fatalf("fatal kind=%q readiness=%#v", supervisor.FatalKind(), ObserveReadiness(context.Background(), supervisor))
	}
}
