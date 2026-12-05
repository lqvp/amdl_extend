package wrappers

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	PollInterval       = 200 * time.Millisecond
	ProbeTimeout       = 2 * time.Second
	ConnectTimeout     = time.Second
	LoginPromptTimeout = 30 * time.Second
	StopTimeout        = 15 * time.Second
	ChildTwoFAWindow   = 60 * time.Second
	TwoFADirWait       = 10 * time.Second
	logTailLines       = 12
	readChunk          = 4096
)

var TwoFAMarkers = []string{"need2FA: true", "2FA: true", "2FA code", "requiresHSA2VerificationCode", "Enter your 2FA code into"}

var FatalDialogs = []struct {
	Text string
	Kind string
}{
	{"Device limit reached", "device-limit"},
	{"has been disabled", "account-disabled"},
	{"has been locked", "account-disabled"},
}

var FailureLabels = map[string]string{
	"device-limit":     "Apple's device limit for this account has been reached",
	"account-disabled": "Apple has locked or disabled this account",
}

var FailureActions = map[string]string{
	"device-limit":     "open Apple Music on a computer, go to Account > Account Settings > Manage Devices, and remove a device this deployment no longer uses -- not this lane's own entry, which is the one identified above -- then press Start. Each lane keeps its device identity across restarts, so a restart never spends a second slot.",
	"account-disabled": "sign in to appleid.apple.com, resolve the account state Apple names, then log in again from this page.",
}

const redacted = "***"
const twoFAFilename = "2fa.txt"

type SupervisorError struct{ Message string }

func (err SupervisorError) Error() string { return err.Message }

type NoAccountLoggedIn struct{ SupervisorError }

type FatalWrapperState struct{ SupervisorError }

type Readiness struct {
	Kind    string
	Regions []string
	Detail  string
}

func ReadinessOfStatus(payload map[string]any) Readiness {
	regions := []string{}
	if values, ok := payload["regions"].([]any); ok {
		for _, value := range values {
			if region, ok := value.(string); ok {
				regions = append(regions, region)
			}
		}
	} else if values, ok := payload["regions"].([]string); ok {
		regions = append(regions, values...)
	}
	kind := "no-account"
	if len(regions) != 0 {
		kind = "serving"
	}
	return Readiness{Kind: kind, Regions: regions}
}

func ObserveReadiness(ctx context.Context, supervisor *Supervisor) Readiness {
	if !supervisor.Running() {
		return Readiness{Kind: "down", Detail: supervisor.FailureDetail()}
	}
	if fatal := supervisor.FatalKind(); fatal != "" {
		return Readiness{Kind: "fatal", Detail: supervisor.FailureDetail()}
	}
	payload, err := supervisor.Status(ctx)
	if err != nil {
		return Readiness{Kind: "unreachable", Detail: fmt.Sprintf("%T: %v", err, err)}
	}
	return ReadinessOfStatus(payload)
}

type WrapperFailure struct {
	Kind     string
	Line     string
	At       time.Time
	ExitCode *int
}

type LoginChallenge struct {
	ID        string
	ExpiresAt time.Time
}

type SupervisorOptions struct {
	Binary                    string
	BaseDir                   string
	Host                      string
	Port                      int
	LogSink                   func(string)
	TwoFATTL                  time.Duration
	MaxRestarts               int
	StartupTimeout            time.Duration
	AdoptExisting             bool
	DeviceInfo                string
	KeepRunningWithoutAccount bool
	HTTPClient                *http.Client
}

type child struct {
	cmd          *exec.Cmd
	label        string
	spawnedAt    time.Time
	done         chan struct{}
	stdoutWriter *os.File
	scannerDone  chan struct{}

	mu           sync.Mutex
	tail         []string
	partial      string
	twofaSeen    bool
	twofaSeenAt  time.Time
	twofaChannel chan struct{}
	twofaOnce    sync.Once
}

func (c *child) alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

func (c *child) exitCode() int {
	if c.cmd.ProcessState == nil {
		return -1
	}
	return c.cmd.ProcessState.ExitCode()
}

func (c *child) markTwoFA() {
	c.twofaOnce.Do(func() {
		c.twofaSeen = true
		c.twofaSeenAt = time.Now()
		close(c.twofaChannel)
	})
}

func (c *child) appendTail(line string) {
	c.tail = append(c.tail, line)
	if len(c.tail) > logTailLines {
		copy(c.tail, c.tail[len(c.tail)-logTailLines:])
		c.tail = c.tail[:logTailLines]
	}
}

func (c *child) tailText() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	lines := append([]string(nil), c.tail...)
	if c.partial != "" {
		lines = append(lines, c.partial)
	}
	return strings.Join(lines, "\n")
}

type probe struct {
	answered bool
	usable   bool
	data     map[string]any
	detail   string
}

type Supervisor struct {
	binary                    string
	baseDir                   string
	host                      string
	port                      int
	logSink                   func(string)
	twofaTTL                  time.Duration
	maxRestarts               int
	startupTimeout            time.Duration
	adoptExisting             bool
	deviceInfo                string
	keepRunningWithoutAccount bool
	client                    *http.Client

	startMu           sync.Mutex
	spawnMu           sync.Mutex
	mu                sync.Mutex
	service           *child
	login             *child
	adopted           bool
	boundPort         int
	stopping          bool
	unavailable       chan struct{}
	unavailableClosed bool
	restartsUsed      int
	failure           *WrapperFailure
	failureRestarts   int
	failureConfirmed  bool
	secrets           map[string]struct{}
	challenges        map[string]time.Time
}

func NewSupervisor(options SupervisorOptions) *Supervisor {
	if options.TwoFATTL <= 0 {
		options.TwoFATTL = ChildTwoFAWindow
	}
	if options.MaxRestarts == 0 {
		options.MaxRestarts = 3
	}
	if options.StartupTimeout <= 0 {
		options.StartupTimeout = time.Minute
	}
	if options.LogSink == nil {
		options.LogSink = func(string) {}
	}
	if options.HTTPClient == nil {
		options.HTTPClient = &http.Client{Timeout: ProbeTimeout}
	}
	unavailable := make(chan struct{})
	close(unavailable)
	return &Supervisor{
		binary: options.Binary, baseDir: options.BaseDir, host: options.Host, port: options.Port,
		logSink: options.LogSink, twofaTTL: options.TwoFATTL, maxRestarts: options.MaxRestarts,
		startupTimeout: options.StartupTimeout, adoptExisting: options.AdoptExisting,
		deviceInfo: options.DeviceInfo, keepRunningWithoutAccount: options.KeepRunningWithoutAccount,
		client: options.HTTPClient, unavailable: unavailable, unavailableClosed: true,
		secrets: map[string]struct{}{}, challenges: map[string]time.Time{},
	}
}

func (s *Supervisor) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.adopted || (s.service != nil && s.service.alive())
}

func (s *Supervisor) Adopted() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.adopted }

func (s *Supervisor) PID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.service == nil || !s.service.alive() || s.service.cmd.Process == nil {
		return 0
	}
	return s.service.cmd.Process.Pid
}

func (s *Supervisor) BoundPort() int { s.mu.Lock(); defer s.mu.Unlock(); return s.boundPort }

func (s *Supervisor) Servable() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (s.adopted || (s.service != nil && s.service.alive())) && s.failure == nil
}

func (s *Supervisor) FatalKind() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failure == nil {
		return ""
	}
	return s.failure.Kind
}

func (s *Supervisor) FailureConfirmed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failureConfirmed
}

func (s *Supervisor) DeviceID() string {
	if s.deviceInfo == "" {
		return ""
	}
	parts := strings.Split(s.deviceInfo, "/")
	return parts[len(parts)-1]
}

func (s *Supervisor) FailureDetail() string {
	s.mu.Lock()
	failure := s.failure
	s.mu.Unlock()
	if failure == nil {
		return ""
	}
	device := ""
	if id := s.DeviceID(); id != "" {
		device = fmt.Sprintf(" This lane's device id is %s.", id)
	}
	return fmt.Sprintf("%s: the wrapper said %q. Restarting cannot clear this, so it is not restarted to recover.%s To fix it, %s", FailureLabels[failure.Kind], failure.Line, device, FailureActions[failure.Kind])
}

func (s *Supervisor) recordFailure(kind, line string, since time.Time) {
	s.mu.Lock()
	current := s.failure
	if current != nil && (since.IsZero() || !current.At.Before(since)) {
		if s.failureRestarts >= 1 {
			s.failureConfirmed = true
		}
		s.mu.Unlock()
		return
	}
	s.failure = &WrapperFailure{Kind: kind, Line: line, At: time.Now()}
	if s.failureRestarts >= 1 {
		s.failureConfirmed = true
	}
	s.setUnavailableLocked()
	s.mu.Unlock()
	s.emit("the wrapper reported a condition a restart cannot fix (" + FailureLabels[kind] + "); automatic restarts will stop after one confirmation attempt")
}

func (s *Supervisor) setUnavailableLocked() {
	if !s.unavailableClosed {
		close(s.unavailable)
		s.unavailableClosed = true
	}
}

func (s *Supervisor) clearUnavailableLocked() {
	if s.unavailableClosed {
		s.unavailable = make(chan struct{})
		s.unavailableClosed = false
	}
}

func (s *Supervisor) setUnavailable() {
	s.mu.Lock()
	s.setUnavailableLocked()
	s.mu.Unlock()
}

func (s *Supervisor) unavailableChannel() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unavailable
}

func (s *Supervisor) Start(ctx context.Context) error {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	s.mu.Lock()
	s.failure = nil
	s.failureRestarts = 0
	s.failureConfirmed = false
	running := s.adopted || (s.service != nil && s.service.alive())
	if running {
		s.clearUnavailableLocked()
	}
	s.mu.Unlock()
	return s.startUnlocked(ctx)
}

func (s *Supervisor) startUnlocked(ctx context.Context) error {
	if s.Running() {
		return nil
	}
	s.mu.Lock()
	s.restartsUsed = 0
	s.mu.Unlock()
	for attempt := 1; attempt <= s.maxRestarts+1; attempt++ {
		if err := s.ensureChild(ctx); err != nil {
			return err
		}
		err := s.waitReady(ctx)
		var childExited SupervisorError
		var noAccount NoAccountLoggedIn
		var fatal FatalWrapperState
		switch {
		case err == nil:
			s.mu.Lock()
			s.stopping = false
			s.clearUnavailableLocked()
			s.mu.Unlock()
			s.emit(fmt.Sprintf("the wrapper is ready on %s (pid %d, port %d)", s.statusURL(), s.PID(), s.BoundPort()))
			s.startWatching()
			return nil
		case errors.As(err, &noAccount):
			if !s.keepRunningWithoutAccount {
				s.shutdownService()
				return err
			}
			s.mu.Lock()
			s.stopping = false
			s.clearUnavailableLocked()
			s.mu.Unlock()
			s.startWatching()
			return nil
		case errors.As(err, &fatal):
			s.shutdownService()
			return err
		case errors.As(err, &childExited) && strings.Contains(err.Error(), "exited with code"):
			if attempt > s.maxRestarts {
				s.shutdownService()
				return err
			}
			s.mu.Lock()
			s.restartsUsed = attempt
			s.mu.Unlock()
			delay := backoff(attempt)
			s.emit(fmt.Sprintf("the wrapper exited while starting up; restarting in %.1fs (attempt %d of %d)", delay.Seconds(), attempt, s.maxRestarts+1))
			if !sleepContext(ctx, delay) {
				return ctx.Err()
			}
			continue
		default:
			s.shutdownService()
			return err
		}
	}
	return SupervisorError{"the wrapper did not start"}
}

func (s *Supervisor) Stop(ctx context.Context) error {
	s.mu.Lock()
	s.stopping = true
	s.setUnavailableLocked()
	s.mu.Unlock()
	s.shutdownService()
	s.shutdownLogin()
	s.mu.Lock()
	s.adopted = false
	s.mu.Unlock()
	return nil
}

func (s *Supervisor) Status(ctx context.Context) (map[string]any, error) {
	port := s.BoundPort()
	if port == 0 {
		return nil, SupervisorError{"the supervisor is not started yet, so there is no wrapper to ask"}
	}
	if !s.Adopted() && !s.Running() {
		return nil, SupervisorError{fmt.Sprintf("no wrapper is running to ask, so there is nothing at %s; start it again", s.statusURL())}
	}
	result, err := s.probeStatus(ctx, port)
	if err != nil {
		return nil, err
	}
	if !result.usable {
		return nil, SupervisorError{fmt.Sprintf("%s is not answering with a usable status: %s", s.statusURL(), result.detail)}
	}
	return result.data, nil
}

func (s *Supervisor) WaitUntilUnavailable(ctx context.Context) Readiness {
	if !s.Adopted() {
		select {
		case <-s.unavailableChannel():
		case <-ctx.Done():
			return Readiness{Kind: "unreachable", Detail: ctx.Err().Error()}
		}
		if fatal := s.FatalKind(); fatal != "" {
			return Readiness{Kind: "fatal", Detail: s.FailureDetail()}
		}
		return Readiness{Kind: "down", Detail: "the wrapper process exited"}
	}
	for {
		readiness := ObserveReadiness(ctx, s)
		if readiness.Kind == "down" || readiness.Kind == "unreachable" || readiness.Kind == "fatal" {
			return readiness
		}
		select {
		case <-s.unavailableChannel():
			return Readiness{Kind: "down", Detail: "the supervisor stopped"}
		case <-ctx.Done():
			return Readiness{Kind: "unreachable", Detail: ctx.Err().Error()}
		case <-time.After(PollInterval):
		}
	}
}

func (s *Supervisor) Login(ctx context.Context, username, password string) (LoginChallenge, error) {
	if s.Adopted() {
		return LoginChallenge{}, SupervisorError{"this hub adopted a wrapper that was already running, and an adopted wrapper cannot be logged into from here; log in on the wrapper side and retry"}
	}
	s.shutdownLogin()
	s.mu.Lock()
	if len(s.challenges) != 0 {
		s.challenges = map[string]time.Time{}
		s.mu.Unlock()
		s.emit("discarding outstanding 2FA challenge(s) from the previous login attempt")
	} else {
		s.mu.Unlock()
	}
	s.discardTwoFAFile("before starting a new login")
	s.rememberSecret(username)
	s.rememberSecret(password)
	s.rememberSecret(username + ":" + password)
	argv := []string{s.binary, "--login", username + ":" + password, "--code-from-file", "--base-dir", s.baseDir}
	if s.deviceInfo != "" {
		argv = append(argv, "--device-info", s.deviceInfo)
	}
	s.emit(fmt.Sprintf("spawning %s in login mode with --code-from-file (--base-dir %s)", s.binary, s.baseDir))
	loginChild, err := s.spawn(argv, "login")
	if err != nil {
		return LoginChallenge{}, err
	}
	s.mu.Lock()
	s.login = loginChild
	s.mu.Unlock()
	timer := time.NewTimer(LoginPromptTimeout)
	defer timer.Stop()
	select {
	case <-loginChild.twofaChannel:
	case <-loginChild.done:
		<-loginChild.scannerDone
	case <-timer.C:
	case <-ctx.Done():
		return LoginChallenge{}, ctx.Err()
	}
	loginChild.mu.Lock()
	seen := loginChild.twofaSeen
	seenAt := loginChild.twofaSeenAt
	loginChild.mu.Unlock()
	if !seen {
		detail := loginChild.tailText()
		s.shutdownLogin()
		check := "start the wrapper and check its /status"
		if s.BoundPort() != 0 {
			check = "check " + s.statusURL()
		}
		return LoginChallenge{}, SupervisorError{fmt.Sprintf("the login process finished without asking for a 2FA code. If this account needs no 2FA the login is done -- %s. Otherwise it was rejected, and the wrapper's own output says why:\n%s", check, detail)}
	}
	window := minDuration(s.twofaTTL, ChildTwoFAWindow)
	if seenAt.IsZero() {
		seenAt = time.Now()
	}
	challenge := LoginChallenge{ID: randomHex(16), ExpiresAt: seenAt.Add(window)}
	s.mu.Lock()
	s.challenges[challenge.ID] = challenge.ExpiresAt
	s.mu.Unlock()
	s.emit(fmt.Sprintf("the wrapper asked for a 2FA code; enter it within %.0fs, after which the wrapper gives up and exits", time.Until(challenge.ExpiresAt).Seconds()))
	return challenge, nil
}

func (s *Supervisor) Submit2FA(challengeID, code string) error {
	if s.Adopted() {
		return SupervisorError{"this hub adopted a wrapper that was already running, so there is no login child here to hand a 2FA code to"}
	}
	s.mu.Lock()
	expires, ok := s.challenges[challengeID]
	if !ok {
		s.mu.Unlock()
		return SupervisorError{fmt.Sprintf("unknown or already-used 2FA challenge %q; log in again for a new one", challengeID)}
	}
	if time.Now().After(expires) {
		delete(s.challenges, challengeID)
		s.mu.Unlock()
		return SupervisorError{fmt.Sprintf("the 2FA challenge %s expired, around when the wrapper stopped waiting for the code; log in again for a new one", challengeID)}
	}
	loginChild := s.login
	delete(s.challenges, challengeID)
	s.mu.Unlock()
	if loginChild == nil || !loginChild.alive() {
		return SupervisorError{"the wrapper's login process is not running, so the 2FA code cannot be delivered"}
	}
	s.rememberSecret(code)
	if err := s.awaitTwoFABaseDir(); err != nil {
		return err
	}
	path, err := s.writeTwoFAFile(code)
	if err != nil {
		return err
	}
	s.emit(fmt.Sprintf("2FA code written to %s; the wrapper picks it up and removes the file", path))
	select {
	case <-loginChild.done:
		<-loginChild.scannerDone
		return nil
	case <-time.After(ChildTwoFAWindow + 5*time.Second):
		return SupervisorError{"the wrapper did not finish the 2FA login inside its own 60s window; log in again for a new code"}
	}
}

func (s *Supervisor) twoFAFile() (string, error) {
	chroot := filepath.Join(filepath.Dir(s.binary), "rootfs")
	if stat, err := os.Stat(chroot); err != nil || !stat.IsDir() {
		return "", SupervisorError{fmt.Sprintf("%s is not a directory, so there is nowhere to put the 2FA file; only rootfs launchers can receive a code from the hub", chroot)}
	}
	relative := strings.TrimPrefix(filepath.Clean(s.baseDir), string(filepath.Separator))
	return filepath.Join(chroot, relative, twoFAFilename), nil
}

func (s *Supervisor) discardTwoFAFile(why string) bool {
	path, err := s.twoFAFile()
	if err != nil {
		return false
	}
	if err := os.Remove(path); err != nil {
		if !os.IsNotExist(err) {
			s.emit(fmt.Sprintf("could not remove the leftover 2FA file %s: %v", path, err))
		}
		return false
	}
	s.emit(fmt.Sprintf("removed a leftover 2FA file %s %s", path, why))
	return true
}

func (s *Supervisor) writeTwoFAFile(code string) (string, error) {
	path, err := s.twoFAFile()
	if err != nil {
		return "", err
	}
	if stat, err := os.Stat(filepath.Dir(path)); err != nil || !stat.IsDir() {
		return "", SupervisorError{fmt.Sprintf("%s does not exist, so the 2FA code cannot be handed over; the wrapper's login process creates it and may have exited already", filepath.Dir(path))}
	}
	temporary := filepath.Join(filepath.Dir(path), fmt.Sprintf(".%s.%d", twoFAFilename, os.Getpid()))
	_ = os.Remove(temporary)
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", SupervisorError{fmt.Sprintf("could not write the 2FA code to %s: %v", path, err)}
	}
	_, writeErr := file.WriteString(code)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(temporary)
		return "", SupervisorError{fmt.Sprintf("could not write the 2FA code to %s: %v", path, firstErr(writeErr, closeErr))}
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return "", SupervisorError{fmt.Sprintf("could not write the 2FA code to %s: %v", path, err)}
	}
	return path, nil
}

func (s *Supervisor) awaitTwoFABaseDir() error {
	deadline := time.Now().Add(TwoFADirWait)
	for {
		path, err := s.twoFAFile()
		if err != nil {
			return err
		}
		if stat, statErr := os.Stat(filepath.Dir(path)); statErr == nil && stat.IsDir() {
			return nil
		}
		if time.Now().After(deadline) {
			return SupervisorError{fmt.Sprintf("%s did not appear within %.0fs, so the 2FA code cannot be handed over", filepath.Dir(path), TwoFADirWait.Seconds())}
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (s *Supervisor) ensureChild(ctx context.Context) error {
	s.spawnMu.Lock()
	defer s.spawnMu.Unlock()
	s.mu.Lock()
	if s.service != nil && s.service.alive() {
		s.mu.Unlock()
		return nil
	}
	s.service = nil
	s.stopping = false
	s.mu.Unlock()
	return s.spawnService(ctx)
}

func (s *Supervisor) spawnService(ctx context.Context) error {
	adopted, err := s.preflight(ctx)
	if err != nil {
		return err
	}
	if adopted {
		return nil
	}
	port := s.pickPort()
	argv := []string{s.binary, "--base-dir", s.baseDir, "--host", s.host, "--port", fmt.Sprint(port)}
	if s.deviceInfo != "" {
		argv = append(argv, "--device-info", s.deviceInfo)
	}
	s.mu.Lock()
	s.boundPort = port
	s.mu.Unlock()
	s.emit(fmt.Sprintf("spawning %s on %s:%d", s.binary, s.host, port))
	service, err := s.spawn(argv, "service")
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.service = service
	s.mu.Unlock()
	return nil
}

func (s *Supervisor) spawn(argv []string, label string) (*child, error) {
	command := exec.Command(argv[0], argv[1:]...)
	command.Dir = filepath.Dir(s.binary)
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, SupervisorError{fmt.Sprintf("could not create the wrapper output pipe: %v", err)}
	}
	command.Stdout = writer
	command.Stderr = writer
	command.Stdin = nil
	if err := command.Start(); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		return nil, SupervisorError{fmt.Sprintf("could not start the wrapper launcher %s: %v. The launcher must exist and be executable, and its parent directory must contain the rootfs it chroots into", s.binary, err)}
	}
	c := &child{cmd: command, label: label, spawnedAt: time.Now(), done: make(chan struct{}), stdoutWriter: writer, scannerDone: make(chan struct{}), twofaChannel: make(chan struct{})}
	go s.pumpOutput(c, reader)
	go func() {
		_ = command.Wait()
		_ = writer.Close()
		close(c.done)
	}()
	return c, nil
}

func (s *Supervisor) preflight(ctx context.Context) (bool, error) {
	if s.port == 0 {
		return false, nil
	}
	result, err := s.probeStatus(ctx, s.port)
	if err == nil && result.usable {
		if !s.adoptExisting {
			return false, SupervisorError{fmt.Sprintf("port %d on %s is already served by a wrapper answering /status, and adoption is switched off", s.port, s.host)}
		}
		s.mu.Lock()
		s.adopted = true
		s.boundPort = s.port
		s.clearUnavailableLocked()
		s.mu.Unlock()
		s.emit(fmt.Sprintf("adopted the wrapper already serving on %s; logins have to happen on the wrapper side", s.statusURL()))
		return true, nil
	}
	if s.portHasListener(s.port) {
		detail := "no HTTP answer"
		if err == nil {
			detail = result.detail
		}
		return false, SupervisorError{fmt.Sprintf("port %d on %s is in use by another process, which does not answer /status (%s). Refusing to start a launcher there", s.port, s.host, detail)}
	}
	return false, nil
}

func (s *Supervisor) portHasListener(port int) bool {
	connection, err := net.DialTimeout("tcp", net.JoinHostPort(s.host, fmt.Sprint(port)), ConnectTimeout)
	if err != nil {
		if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
			return true
		}
		return false
	}
	_ = connection.Close()
	return true
}

func (s *Supervisor) pickPort() int {
	if s.port != 0 {
		return s.port
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(s.host, "0"))
	if err != nil {
		return 0
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

func (s *Supervisor) waitReady(ctx context.Context) error {
	deadline := time.Now().Add(s.startupTimeout)
	lastDetail := "no probe was completed"
	servingWithoutRegions := false
	for {
		if err := s.raiseIfDead(); err != nil {
			return err
		}
		s.mu.Lock()
		failure := s.failure
		service := s.service
		s.mu.Unlock()
		if failure != nil && service != nil && !failure.At.Before(service.spawnedAt) {
			return FatalWrapperState{SupervisorError{s.FailureDetail()}}
		}
		result, err := s.probeStatus(ctx, s.BoundPort())
		if err == nil {
			lastDetail = result.detail
			if result.usable {
				if ReadinessOfStatus(result.data).Kind == "serving" {
					return nil
				}
				if !servingWithoutRegions {
					servingWithoutRegions = true
					s.emit(fmt.Sprintf("the wrapper is serving on %s but reports no regions: it is up and healthy, there is just no Apple account logged in on it yet", s.statusURL()))
				}
			}
		} else {
			lastDetail = err.Error()
		}
		if err := s.raiseIfDead(); err != nil {
			return err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		if !sleepContext(ctx, minDuration(PollInterval, remaining)) {
			return ctx.Err()
		}
	}
	if servingWithoutRegions {
		return NoAccountLoggedIn{SupervisorError{fmt.Sprintf("no account is logged in on the wrapper at %s: it is up and answering /status, but regions is empty, so it cannot serve a download. Log in and start it again", s.statusURL())}}
	}
	tail := ""
	s.mu.Lock()
	if s.service != nil {
		tail = s.service.tailText()
	}
	s.mu.Unlock()
	return SupervisorError{fmt.Sprintf("the wrapper did not become ready within %.0fs: %s never returned a usable status envelope (last probe: %s). Its own output was:\n%s", s.startupTimeout.Seconds(), s.statusURL(), lastDetail, tail)}
}

func (s *Supervisor) raiseIfDead() error {
	s.mu.Lock()
	service := s.service
	s.mu.Unlock()
	if service == nil || service.alive() {
		return nil
	}
	<-service.scannerDone
	s.classifyTail(service)
	s.mu.Lock()
	failure := s.failure
	if failure != nil && failure.ExitCode == nil && !failure.At.Before(service.spawnedAt) {
		code := service.exitCode()
		failure.ExitCode = &code
	}
	s.mu.Unlock()
	if failure != nil && !failure.At.Before(service.spawnedAt) {
		return FatalWrapperState{SupervisorError{s.FailureDetail()}}
	}
	return SupervisorError{fmt.Sprintf("the wrapper launcher (pid %d) exited with code %d before the wrapper was ready.%s Its output was:\n%s", service.cmd.Process.Pid, service.exitCode(), s.diagnoseTail(service), service.tailText())}
}

func (s *Supervisor) startWatching() {
	s.mu.Lock()
	service := s.service
	s.mu.Unlock()
	if service == nil {
		return
	}
	go s.watchService(service)
}

func (s *Supervisor) watchService(service *child) {
	<-service.done
	s.mu.Lock()
	if s.stopping || service != s.service {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	<-service.scannerDone
	s.classifyTail(service)
	s.mu.Lock()
	if s.failure != nil && s.failure.ExitCode == nil {
		code := service.exitCode()
		s.failure.ExitCode = &code
	}
	s.setUnavailableLocked()
	s.mu.Unlock()
	s.emit(fmt.Sprintf("the wrapper exited unexpectedly with code %d; it is no longer running.%s", service.exitCode(), s.diagnoseTail(service)))
	s.restartAfterCrash()
}

func (s *Supervisor) restartAfterCrash() {
	for {
		s.mu.Lock()
		stopping := s.stopping
		failure := s.failure
		confirmed := s.failureConfirmed
		failureRestarts := s.failureRestarts
		restartsUsed := s.restartsUsed
		s.mu.Unlock()
		if stopping {
			return
		}
		if failure != nil && (confirmed || failureRestarts >= 1 || restartsUsed >= s.maxRestarts) {
			s.mu.Lock()
			s.service = nil
			s.setUnavailableLocked()
			s.mu.Unlock()
			s.emit("the wrapper will not be restarted again: " + s.FailureDetail() + " Use Start once the condition above is cleared.")
			return
		}
		if failure == nil && restartsUsed >= s.maxRestarts {
			s.mu.Lock()
			s.service = nil
			s.mu.Unlock()
			s.emit(fmt.Sprintf("the wrapper will not be restarted: the automatic restart budget is spent (%d of %d used). Start it again by hand", restartsUsed, s.maxRestarts))
			return
		}
		attempt := restartsUsed + 1
		if failure != nil {
			s.mu.Lock()
			s.failureRestarts++
			s.mu.Unlock()
			s.emit(fmt.Sprintf("one confirmation restart in %.1fs: the condition above is Apple-side, so this is to check it reproduces, not to fix it", backoff(attempt).Seconds()))
		} else {
			s.emit(fmt.Sprintf("restarting the wrapper in %.1fs (automatic restart %d of %d)", backoff(attempt).Seconds(), attempt, s.maxRestarts))
		}
		time.Sleep(backoff(attempt))
		s.mu.Lock()
		if s.stopping {
			s.mu.Unlock()
			return
		}
		s.restartsUsed = attempt
		s.mu.Unlock()
		if err := s.ensureChild(context.Background()); err != nil {
			s.emit(fmt.Sprintf("automatic restart %d did not work: %v", attempt, err))
			s.shutdownService()
			continue
		}
		if err := s.waitReady(context.Background()); err != nil {
			var fatal FatalWrapperState
			if errors.As(err, &fatal) {
				s.emit(fmt.Sprintf("the confirmation attempt met the same condition: %v", err))
			} else {
				s.emit(fmt.Sprintf("automatic restart %d did not work: %v", attempt, err))
			}
			s.shutdownService()
			continue
		}
		s.mu.Lock()
		s.clearUnavailableLocked()
		s.failure = nil
		s.mu.Unlock()
		s.emit(fmt.Sprintf("the wrapper is serving again on %s (pid %d, port %d)", s.statusURL(), s.PID(), s.BoundPort()))
		s.startWatching()
		return
	}
}

func backoff(attempt int) time.Duration {
	delay := 500 * time.Millisecond << (attempt - 1)
	if delay > 8*time.Second {
		return 8 * time.Second
	}
	return delay
}

func (s *Supervisor) pumpOutput(c *child, reader *os.File) {
	defer close(c.scannerDone)
	defer reader.Close()
	buffer := make([]byte, readChunk)
	for {
		count, err := reader.Read(buffer)
		if count > 0 {
			text := string(buffer[:count])
			c.mu.Lock()
			c.partial += text
			for {
				index := strings.IndexByte(c.partial, '\n')
				if index < 0 {
					break
				}
				line := strings.TrimSuffix(c.partial[:index], "\r")
				c.partial = c.partial[index+1:]
				c.appendTail(line)
				c.mu.Unlock()
				s.deliver(c, line)
				s.checkTwoFA(c, line)
				s.checkFatal(c, line)
				c.mu.Lock()
			}
			partial := c.partial
			c.mu.Unlock()
			s.checkTwoFA(c, partial)
			s.checkFatal(c, partial)
		}
		if err != nil {
			if err != io.EOF {
				s.emit(fmt.Sprintf("the wrapper output reader failed: %v", err))
			}
			return
		}
	}
}

func (s *Supervisor) deliver(c *child, line string) {
	scrubbed := s.scrub(line)
	c.mu.Lock()
	for index, existing := range c.tail {
		if existing == line {
			c.tail[index] = scrubbed
		}
	}
	c.mu.Unlock()
	s.emit(fmt.Sprintf("[%s] %s", c.label, scrubbed))
}

func (s *Supervisor) scrub(text string) string {
	s.mu.Lock()
	secrets := make([]string, 0, len(s.secrets))
	for secret := range s.secrets {
		if secret != "" {
			secrets = append(secrets, secret)
		}
	}
	s.mu.Unlock()
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	for _, secret := range secrets {
		text = strings.ReplaceAll(text, secret, redacted)
	}
	return text
}

func (s *Supervisor) rememberSecret(value string) {
	if value == "" {
		return
	}
	s.mu.Lock()
	s.secrets[value] = struct{}{}
	s.mu.Unlock()
}

func (s *Supervisor) checkTwoFA(c *child, text string) {
	for _, marker := range TwoFAMarkers {
		if strings.Contains(text, marker) {
			c.mu.Lock()
			c.markTwoFA()
			c.mu.Unlock()
			return
		}
	}
}

func (s *Supervisor) isServiceChild(c *child) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return c != nil && c == s.service
}

func (s *Supervisor) checkFatal(c *child, text string) {
	for _, dialog := range FatalDialogs {
		if strings.Contains(text, dialog.Text) {
			s.recordFailure(dialog.Kind, s.scrub(strings.TrimSpace(text)), c.spawnedAt)
			return
		}
	}
}

func (s *Supervisor) classifyTail(c *child) {
	text := c.tailText()
	for _, dialog := range FatalDialogs {
		if strings.Contains(text, dialog.Text) {
			for _, line := range strings.Split(text, "\n") {
				if strings.Contains(line, dialog.Text) {
					s.recordFailure(dialog.Kind, s.scrub(strings.TrimSpace(line)), c.spawnedAt)
					return
				}
			}
		}
	}
}

func (s *Supervisor) diagnoseTail(c *child) string {
	text := c.tailText()
	checks := []struct{ needle, explanation string }{
		{"unshare:", "the kernel refused to create the namespaces; the container needs security_opt: [seccomp:unconfined, systempaths=unconfined]"},
		{"mount proc failed", "mounting a fresh procfs inside the user namespace was refused; that is the /proc over-mount that systempaths=unconfined removes"},
		{"mount /dev/urandom failed", "the random device could not be bound into the chroot"},
		{"mkdir ./rootfs", "the launcher could not create its own rootfs entries, which is what a uid-mismatched bind mount looks like"},
		{"open ./rootfs", "the rootfs is not readable by the mapped uid"},
		{"chroot", "the chroot into ./rootfs was refused"},
		{"execve", "the payload could not be exec'd; usually a library mismatch"},
		{"uid_map", "the user-namespace id map could not be written"},
	}
	for _, check := range checks {
		if strings.Contains(text, check.needle) {
			return " " + check.explanation + "."
		}
	}
	if strings.Contains(text, "received signal 15") {
		return " The child signalled itself after a bind failure; check whether the port was already occupied."
	}
	return ""
}

func (s *Supervisor) probeStatus(ctx context.Context, port int) (probe, error) {
	url := fmt.Sprintf("http://%s/status", net.JoinHostPort(s.host, fmt.Sprint(port)))
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return probe{detail: err.Error()}, err
	}
	response, err := s.client.Do(request)
	if err != nil {
		return probe{detail: err.Error()}, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return probe{answered: true, detail: err.Error()}, err
	}
	var envelope struct {
		Code float64        `json:"code"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return probe{answered: true, detail: "invalid JSON status envelope"}, nil
	}
	if envelope.Data == nil {
		return probe{answered: true, detail: "status envelope has no data object"}, nil
	}
	if envelope.Code != 0 {
		return probe{answered: true, detail: fmt.Sprintf("status envelope reports code %.0f", envelope.Code)}, nil
	}
	return probe{answered: true, usable: true, data: envelope.Data, detail: "ok"}, nil
}

func (s *Supervisor) shutdownService() {
	s.spawnMu.Lock()
	defer s.spawnMu.Unlock()
	s.mu.Lock()
	service := s.service
	s.service = nil
	s.mu.Unlock()
	if service != nil {
		terminateChild(service)
	}
}

func (s *Supervisor) shutdownLogin() {
	s.mu.Lock()
	loginChild := s.login
	s.login = nil
	s.mu.Unlock()
	if loginChild != nil {
		terminateChild(loginChild)
		s.discardTwoFAFile("after stopping a login attempt")
	}
}

func terminateChild(c *child) {
	if c.cmd.Process != nil && c.alive() {
		_ = c.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-c.done:
		case <-time.After(StopTimeout):
			_ = c.cmd.Process.Kill()
			<-c.done
		}
	} else {
		<-c.done
	}
}

func (s *Supervisor) statusURL() string {
	port := s.BoundPort()
	if port == 0 {
		port = s.port
	}
	return fmt.Sprintf("http://%s/status", net.JoinHostPort(s.host, fmt.Sprint(port)))
}

func (s *Supervisor) emit(line string) { s.logSink(s.scrub(line)) }

func sleepContext(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func firstErr(errors ...error) error {
	for _, err := range errors {
		if err != nil {
			return err
		}
	}
	return nil
}

func randomHex(bytes int) string {
	buffer := make([]byte, bytes)
	if _, err := rand.Read(buffer); err != nil {
		return fmt.Sprint(time.Now().UnixNano())
	}
	return fmt.Sprintf("%x", buffer)
}
