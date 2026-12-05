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
	path := filepath.Join(t.TempDir(), "fake_adapter.py")
	script := `import http.server, os, socketserver, sys
class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.headers.get('authorization') != 'Bearer test-token':
            body = b'{"detail":"unauthorized"}'
            self.send_response(401)
        elif self.path == '/health':
            body = b'{"ok":true,"active_rips":0}'
            self.send_response(200)
        else:
            body = b'{}'
            self.send_response(404)
        self.send_header('content-type','application/json')
        self.send_header('content-length',str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, *args):
        pass
class Server(socketserver.UnixStreamServer):
    daemon_threads = True
print('token in child output: ' + os.environ.get('AMD_ADAPTER_TOKEN', ''), flush=True)
server = Server(os.environ['AMD_ADAPTER_SOCKET'], Handler)
server.serve_forever()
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
		Command: []string{"python3", script}, SocketPath: socket, Token: "test-token",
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
