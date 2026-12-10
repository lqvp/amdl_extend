// Package adapter supervises the TypeScript vendor adapter process. The Go
// hub owns process lifecycle; the adapter owns Apple catalog/download access
// behind its small HTTP boundary.
package adapter

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lqvp/amdl_extend/internal/vendorclient"
)

const (
	DefaultSocketPath   = "/data/vendor-adapter.sock"
	DefaultStartupWait  = 20 * time.Second
	DefaultStopWait     = 5 * time.Second
	initialRestartDelay = 500 * time.Millisecond
	maxRestartDelay     = 5 * time.Second
)

type Options struct {
	Command        []string
	SocketPath     string
	Token          string
	LogSink        func(string)
	StartupWait    time.Duration
	StopWait       time.Duration
	ExtraEnv       []string
	DisableRestart bool
}

type Supervisor struct {
	options Options
	client  *vendorclient.Client
	token   string

	mu           sync.Mutex
	child        *childProcess
	stopping     bool
	generation   int64
	restartDelay time.Duration
}

type childProcess struct {
	cmd        *exec.Cmd
	done       chan error
	generation int64
}

func New(options Options) (*Supervisor, error) {
	if len(options.Command) == 0 {
		node := os.Getenv("AMD_ADAPTER_NODE")
		if node == "" {
			node = "/usr/local/bin/node"
		}
		entry := os.Getenv("AMD_ADAPTER_TS_ENTRY")
		if entry == "" {
			entry = "/app/adapter-ts/dist/server.js"
		}
		options.Command = []string{node, entry}
	}
	if options.SocketPath == "" {
		options.SocketPath = DefaultSocketPath
	}
	if options.StartupWait <= 0 {
		options.StartupWait = DefaultStartupWait
	}
	if options.StopWait <= 0 {
		options.StopWait = DefaultStopWait
	}
	if options.Token == "" {
		token, err := randomToken()
		if err != nil {
			return nil, err
		}
		options.Token = token
	}
	return &Supervisor{
		options: options, token: options.Token,
		client:       vendorclient.NewUnix(options.SocketPath, options.Token),
		restartDelay: initialRestartDelay,
	}, nil
}

func randomToken() (string, error) {
	buffer := make([]byte, 24)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

func (s *Supervisor) Client() *vendorclient.Client { return s.client }

func (s *Supervisor) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.child != nil {
		s.mu.Unlock()
		return fmt.Errorf("vendor adapter is already running")
	}
	s.stopping = false
	s.generation++
	generation := s.generation
	s.mu.Unlock()

	child, err := s.spawn(generation)
	if err != nil {
		return err
	}
	if err := s.waitHealthy(ctx, child); err != nil {
		return err
	}
	return nil
}

func (s *Supervisor) spawn(generation int64) (*childProcess, error) {
	if err := prepareSocket(s.options.SocketPath); err != nil {
		return nil, err
	}
	command := exec.Command(s.options.Command[0], s.options.Command[1:]...)
	command.Env = environment(s.options.SocketPath, s.token, s.options.ExtraEnv)
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	command.Stdout = writer
	command.Stderr = writer
	if err := command.Start(); err != nil {
		writer.Close()
		reader.Close()
		return nil, err
	}
	writer.Close()
	child := &childProcess{cmd: command, done: make(chan error, 1), generation: generation}
	// Register before starting the waiter: a child that exits immediately must
	// still be recognised as the current generation rather than left registered
	// as a running process.
	s.mu.Lock()
	if s.generation == generation && !s.stopping {
		s.child = child
		s.mu.Unlock()
	} else {
		s.mu.Unlock()
		reader.Close()
		if command.Process != nil {
			_ = command.Process.Kill()
		}
		_ = command.Wait()
		return nil, fmt.Errorf("vendor adapter startup was superseded before registration")
	}
	go scanOutput(reader, s.options.LogSink, s.token)
	go func() {
		child.done <- command.Wait()
		close(child.done)
		s.childExited(child)
	}()
	return child, nil
}

func environment(socketPath, token string, extra []string) []string {
	values := map[string]string{}
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			values[key] = value
		}
	}
	for _, entry := range extra {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			values[key] = value
		}
	}
	values["AMD_ADAPTER_SOCKET"] = socketPath
	values["AMD_ADAPTER_TOKEN"] = token
	result := make([]string, 0, len(values))
	for key, value := range values {
		result = append(result, key+"="+value)
	}
	return result
}

func prepareSocket(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("adapter socket path %s exists and is not a socket; refusing to remove it", path)
	}
	connection, err := net.DialTimeout("unix", path, 200*time.Millisecond)
	if err == nil {
		_ = connection.Close()
		return fmt.Errorf("adapter socket path %s is already serving a process; refusing to replace it", path)
	}
	return os.Remove(path)
}

func scanOutput(reader io.ReadCloser, sink func(string), token string) {
	defer reader.Close()
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if token != "" {
			line = strings.ReplaceAll(line, token, "***")
		}
		if sink != nil {
			sink(line)
		}
	}
}

func (s *Supervisor) waitHealthy(ctx context.Context, child *childProcess) error {
	deadline := time.NewTimer(s.options.StartupWait)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	for {
		healthCtx, cancel := context.WithTimeout(ctx, time.Second)
		health, err := s.client.Health(healthCtx)
		cancel()
		if err == nil {
			if ok, _ := health["ok"].(bool); ok {
				return nil
			}
			lastErr = fmt.Errorf("vendor adapter is listening but its upstream client is not started")
		} else {
			lastErr = err
		}
		select {
		case err := <-child.done:
			if err == nil {
				return fmt.Errorf("vendor adapter exited before becoming healthy")
			}
			return fmt.Errorf("vendor adapter exited before becoming healthy: %w", err)
		case <-deadline.C:
			return fmt.Errorf("vendor adapter did not become healthy within %s: %v", s.options.StartupWait, lastErr)
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *Supervisor) childExited(child *childProcess) {
	s.mu.Lock()
	if s.child != child {
		s.mu.Unlock()
		return
	}
	s.child = nil
	if s.stopping || s.generation != child.generation || s.options.DisableRestart {
		s.mu.Unlock()
		return
	}
	delay := s.restartDelay
	if s.restartDelay < maxRestartDelay {
		s.restartDelay *= 2
		if s.restartDelay > maxRestartDelay {
			s.restartDelay = maxRestartDelay
		}
	}
	generation := child.generation
	s.mu.Unlock()
	if s.options.LogSink != nil {
		s.options.LogSink(fmt.Sprintf("vendor adapter exited; restarting in %s", delay))
	}
	go func() {
		for {
			timer := time.NewTimer(delay)
			<-timer.C
			timer.Stop()
			s.mu.Lock()
			if s.stopping || s.generation != generation || s.child != nil {
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			if _, err := s.spawn(generation); err == nil {
				return
			} else if s.options.LogSink != nil {
				s.options.LogSink(fmt.Sprintf("vendor adapter restart failed: %v", err))
			}
			if delay < maxRestartDelay {
				delay *= 2
				if delay > maxRestartDelay {
					delay = maxRestartDelay
				}
			}
		}
	}()
}

func (s *Supervisor) Stop(ctx context.Context) error {
	s.mu.Lock()
	s.stopping = true
	s.generation++
	child := s.child
	s.child = nil
	s.mu.Unlock()
	if child == nil {
		return nil
	}
	if child.cmd.Process != nil {
		_ = child.cmd.Process.Signal(syscall.SIGTERM)
	}
	timer := time.NewTimer(s.options.StopWait)
	defer timer.Stop()
	select {
	case <-child.done:
		return nil
	case <-timer.C:
		if child.cmd.Process != nil {
			_ = child.cmd.Process.Kill()
		}
		<-child.done
		return fmt.Errorf("vendor adapter did not stop within %s; killed", s.options.StopWait)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Supervisor) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.child != nil
}
