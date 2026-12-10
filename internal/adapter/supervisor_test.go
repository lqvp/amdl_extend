package adapter

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeFakeAdapter(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake_adapter.js")
	script := `const net = require('node:net');
function response(status, body) {
  return 'HTTP/1.1 ' + status + '\r\ncontent-type: application/json\r\ncontent-length: ' + Buffer.byteLength(body) + '\r\nconnection: close\r\n\r\n' + body;
}
console.log('token in child output: ' + (process.env.AMD_ADAPTER_TOKEN || ''));
const server = net.createServer((socket) => {
  let input = '';
  socket.on('data', (chunk) => {
    input += chunk;
    if (!input.includes('\r\n\r\n')) return;
    const lines = input.split('\r\n');
    const authorized = lines.some((line) => line.toLowerCase() === 'authorization: bearer test-token');
    const target = (lines[0].split(' ')[1] || '');
    if (!authorized) socket.end(response('401 Unauthorized', '{"detail":"unauthorized"}'));
    else if (target === '/health') socket.end(response('200 OK', '{"ok":true,"active_rips":0}'));
    else socket.end(response('404 Not Found', '{}'));
  });
});
server.listen(process.env.AMD_ADAPTER_SOCKET);
`
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSupervisorStartsAuthenticatedUnixAdapterAndStops(t *testing.T) {
	script := writeFakeAdapter(t)
	socket := filepath.Join(t.TempDir(), "adapter.sock")
	var mu sync.Mutex
	lines := []string{}
	supervisor, err := New(Options{
		Command: []string{"node", script}, SocketPath: socket, Token: "test-token",
		StartupWait: 3 * time.Second, StopWait: time.Second,
		LogSink: func(line string) { mu.Lock(); lines = append(lines, line); mu.Unlock() },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !supervisor.Running() {
		t.Fatal("adapter not running")
	}
	health, err := supervisor.Client().Health(context.Background())
	if err != nil || health["ok"] != true {
		t.Fatalf("health=%#v err=%v", health, err)
	}
	if err := supervisor.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if supervisor.Running() {
		t.Fatal("adapter still running")
	}
	mu.Lock()
	joined := strings.Join(lines, "\n")
	mu.Unlock()
	if strings.Contains(joined, "test-token") || !strings.Contains(joined, "***") {
		t.Fatalf("token was not scrubbed: %q", joined)
	}
}

func TestPrepareSocketRefusesRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "adapter.sock")
	if err := os.WriteFile(path, []byte("not a socket"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareSocket(path); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("err=%v", err)
	}
}

func TestPrepareSocketRefusesLiveSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "adapter.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := prepareSocket(path); err == nil || !strings.Contains(err.Error(), "already serving") {
		t.Fatalf("err=%v", err)
	}
}
