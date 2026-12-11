package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"strings"
	"time"

	"github.com/lqvp/amdl_extend/internal/auth"
	"github.com/lqvp/amdl_extend/internal/config"
	"github.com/lqvp/amdl_extend/internal/events"
	"github.com/lqvp/amdl_extend/internal/jobs"
	"github.com/lqvp/amdl_extend/internal/library"
	"github.com/lqvp/amdl_extend/internal/resolver"
	"github.com/lqvp/amdl_extend/internal/wrappers"
)

type Dependencies struct {
	Catalog         resolver.Catalog
	DefaultLanguage func() string
	// PrescanDuplicate answers whether a freshly expanded leaf already exists
	// in the library, using the scan snapshot without blocking on a walk. A
	// false answer only means "not known to be a duplicate" -- the scheduler's
	// execution-time check stays the authority.
	PrescanDuplicate func(ctx context.Context, leaf jobs.Leaf) (skipReason string, duplicate bool)
	RememberLeaves   func(leaves []jobs.Leaf, createdIDs []int64) error
	PublishBatch     func(url string, created, deduplicated []int64)
	SetPaused        func(paused bool)
	PublishJob       func(jobID int64)
	Events           *events.Broker
	RecentLog        *events.RecentLog
	LibraryCurrent   func(ctx context.Context) (*library.LibraryScan, error)
	LibraryRefresh   func(ctx context.Context) (*library.LibraryScan, error)
	LibrarySnapshot  func() *library.LibraryScan
	PoolStatus       func() (running, limit int)
	LaneStatus       func() (running, total int)
	WrapperPool      *wrappers.Pool
	WrapperState     *WrapperRuntimeState
	ResumeWaiting    func() int
}

type Server struct {
	settings *config.Settings
	sessions *auth.Store
	jobs     *jobs.Store
	deps     Dependencies
	queue    *queueState
	mux      *http.ServeMux
}

func New(settings *config.Settings, sessions *auth.Store, store *jobs.Store, deps ...Dependencies) *Server {
	dependencies := Dependencies{}
	if len(deps) > 0 {
		dependencies = deps[0]
	}
	server := &Server{settings: settings, sessions: sessions, jobs: store, deps: dependencies, queue: &queueState{}, mux: http.NewServeMux()}
	server.routes()
	return server
}

func (server *Server) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("X-Content-Type-Options", "nosniff")
	writer.Header().Set("X-Frame-Options", "DENY")
	writer.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	writer.Header().Set("Referrer-Policy", "no-referrer")
	server.mux.ServeHTTP(writer, request)
}

func (server *Server) routes() {
	server.mux.HandleFunc("GET /api/health", func(writer http.ResponseWriter, request *http.Request) {
		writeJSON(writer, http.StatusOK, map[string]any{"status": "ok"})
	})
	server.mux.HandleFunc("GET /api/jobs", server.requireAuth(http.HandlerFunc(server.listJobs)))
	server.mux.HandleFunc("POST /api/jobs", server.requireAuth(http.HandlerFunc(server.createJobs)))
	server.mux.HandleFunc("GET /api/jobs/counts", server.requireAuth(http.HandlerFunc(server.jobCounts)))
	server.mux.HandleFunc("POST /api/jobs/pause", server.requireAuth(server.pauseJobs(true)))
	server.mux.HandleFunc("POST /api/jobs/resume", server.requireAuth(server.pauseJobs(false)))
	server.mux.HandleFunc("GET /api/jobs/history", server.requireAuth(http.HandlerFunc(server.jobHistory)))
	server.mux.HandleFunc("GET /api/jobs/active", server.requireAuth(http.HandlerFunc(server.activeJobs)))
	server.mux.HandleFunc("GET /api/jobs/lookup", server.requireAuth(http.HandlerFunc(server.lookupJobs)))
	server.mux.HandleFunc("POST /api/jobs/requeue", server.requireAuth(http.HandlerFunc(server.requeueJobs)))
	server.mux.HandleFunc("GET /api/jobs/export", server.requireAuth(http.HandlerFunc(server.exportJobs)))
	server.mux.HandleFunc("GET /api/jobs/ws", server.streamJobs)
	server.mux.HandleFunc("GET /api/stats", server.requireAuth(http.HandlerFunc(server.statsAPI)))
	server.mux.HandleFunc("GET /api/library/albums", server.requireAuth(http.HandlerFunc(server.libraryAlbums)))
	server.mux.HandleFunc("GET /api/library/artists", server.requireAuth(http.HandlerFunc(server.libraryArtists)))
	server.mux.HandleFunc("POST /api/library/scan", server.requireAuth(http.HandlerFunc(server.libraryScan)))
	server.mux.HandleFunc("GET /api/library/duplicates", server.requireAuth(http.HandlerFunc(server.libraryDuplicates)))
	server.mux.HandleFunc("POST /api/wrapper/start", server.requireAuth(http.HandlerFunc(server.wrapperStart)))
	server.mux.HandleFunc("POST /api/wrapper/stop", server.requireAuth(http.HandlerFunc(server.wrapperStop)))
	server.mux.HandleFunc("POST /api/wrapper/restart", server.requireAuth(http.HandlerFunc(server.wrapperRestart)))
	server.mux.HandleFunc("POST /api/wrapper/login", server.requireAuth(http.HandlerFunc(server.wrapperLogin)))
	server.mux.HandleFunc("POST /api/wrapper/login/2fa", server.requireAuth(http.HandlerFunc(server.wrapper2FA)))
	server.mux.HandleFunc("GET /api/wrapper/lanes", server.requireAuth(http.HandlerFunc(server.wrapperLanes)))
	server.mux.HandleFunc("POST /api/wrapper/lanes/{index}/{action}", server.requireAuth(http.HandlerFunc(server.laneLifecycle)))
	server.mux.HandleFunc("POST /api/wrapper/lanes/{index}/login", server.requireAuth(http.HandlerFunc(server.laneLogin)))
	server.mux.HandleFunc("POST /api/wrapper/lanes/{index}/login/2fa", server.requireAuth(http.HandlerFunc(server.lane2FA)))
	server.mux.HandleFunc("GET /api/status", server.requireAuth(http.HandlerFunc(server.wrapperStatus)))
	server.mux.HandleFunc("POST /api/jobs/cancel", server.requireAuth(http.HandlerFunc(server.cancelJobs)))
	server.mux.HandleFunc("DELETE /api/jobs/finished", server.requireAuth(http.HandlerFunc(server.deleteFinishedJobs)))
	server.mux.HandleFunc("DELETE /api/jobs/pending", server.requireAuth(http.HandlerFunc(server.deletePendingJobs)))
	server.mux.HandleFunc("GET /api/jobs/{job_id}", server.requireAuth(http.HandlerFunc(server.getJob)))
	server.mux.HandleFunc("DELETE /api/jobs/{job_id}", server.requireAuth(http.HandlerFunc(server.deleteJob)))
	server.mux.HandleFunc("POST /api/jobs/{job_id}/retry", server.requireAuth(http.HandlerFunc(server.retryJob)))
	server.mux.HandleFunc("POST /api/auth/login", server.loginAPI)
	server.mux.HandleFunc("POST /api/auth/logout", server.logoutAPI)
	server.mux.HandleFunc("GET /api/auth/session", server.sessionAPI)
	server.mux.HandleFunc("GET /login", server.loginPage)
	server.mux.HandleFunc("POST /login", server.loginForm)
	server.mux.HandleFunc("POST /logout", server.logoutForm)
	server.mux.HandleFunc("GET /{$}", server.queuePage)
	server.mux.HandleFunc("GET /queue", server.queuePage)
	server.mux.HandleFunc("GET /library", server.queuePage)
	server.mux.HandleFunc("GET /wrapper", server.queuePage)
	server.mux.HandleFunc("GET /static/app.css", server.staticCSS)
	server.mux.HandleFunc("GET /static/app.js", server.staticJS)
	server.mux.HandleFunc("GET /static/fonts/{name}", server.staticFont)
	server.mux.HandleFunc("GET /static/", server.requireAuth(http.NotFoundHandler()))
}

func writeJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
}

func writeError(writer http.ResponseWriter, status int, detail string, extra map[string]any) {
	body := map[string]any{"detail": detail}
	for key, value := range extra {
		body[key] = value
	}
	writeJSON(writer, status, body)
}

func (server *Server) requireAuth(next http.Handler) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		if !server.sessions.Authenticated(request) {
			writeError(writer, http.StatusUnauthorized, "Not authenticated", nil)
			return
		}
		next.ServeHTTP(writer, request)
	}
}

func (server *Server) loginCredentials(writer http.ResponseWriter, request *http.Request) string {
	request.Body = http.MaxBytesReader(writer, request.Body, 4096)
	contentType := request.Header.Get("Content-Type")
	if strings.HasPrefix(contentType, "application/json") {
		var body struct {
			Password string `json:"password"`
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err == nil {
			return body.Password
		}
		return ""
	}
	if strings.HasPrefix(contentType, "multipart/form-data") {
		if err := request.ParseMultipartForm(4096); err != nil {
			return ""
		}
		return request.Form.Get("password")
	}
	if err := request.ParseForm(); err != nil {
		return ""
	}
	return request.Form.Get("password")
}

func (server *Server) checkLogin(writer http.ResponseWriter, request *http.Request) error {
	if err := server.sessions.CheckRateLimit(auth.ClientAddress(request), time.Now()); err != nil {
		return err
	}
	if !auth.VerifyPassword(server.loginCredentials(writer, request), server.settings.Password) {
		return errWrongPassword
	}
	server.sessions.Forget(auth.ClientAddress(request))
	return nil
}

var errWrongPassword = fmt.Errorf("wrong password")

func (server *Server) issueCookie(writer http.ResponseWriter, request *http.Request) {
	http.SetCookie(writer, auth.Cookie(server.sessions.Issue(), auth.IsTLS(request)))
}

func (server *Server) loginAPI(writer http.ResponseWriter, request *http.Request) {
	err := server.checkLogin(writer, request)
	if err == nil {
		server.issueCookie(writer, request)
		writeJSON(writer, http.StatusOK, map[string]any{"authenticated": true})
		return
	}
	var limited auth.RateLimited
	if errors.As(err, &limited) {
		retry := auth.RetryAfterSeconds(err)
		writer.Header().Set("Retry-After", fmt.Sprint(retry))
		writeError(writer, http.StatusTooManyRequests, err.Error(), map[string]any{"retry_after": retry})
		return
	}
	writeError(writer, http.StatusUnauthorized, auth.LoginFailed, nil)
}

func (server *Server) logoutAPI(writer http.ResponseWriter, request *http.Request) {
	if !server.sessions.Authenticated(request) {
		writeError(writer, http.StatusUnauthorized, "Not authenticated", nil)
		return
	}
	server.sessions.Retire()
	http.SetCookie(writer, auth.ExpiredCookie())
	writeJSON(writer, http.StatusOK, map[string]any{"authenticated": false})
}

func (server *Server) sessionAPI(writer http.ResponseWriter, request *http.Request) {
	if !server.sessions.Authenticated(request) {
		writeError(writer, http.StatusUnauthorized, "Not authenticated", nil)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"authenticated": true})
}

func page(title, body string) string {
	return "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width,initial-scale=1\"><title>" + html.EscapeString(title) + "</title><link rel=\"stylesheet\" href=\"/static/app.css\"></head><body>" + body + "</body></html>"
}

func (server *Server) loginPage(writer http.ResponseWriter, request *http.Request) {
	errorHTML := ""
	if request.URL.Query().Get("error") != "" {
		errorHTML = `<p class="error">` + html.EscapeString(auth.LoginFailed) + `</p>`
	}
	if retry := auth.ParseRetryQuery(request.URL.Query().Get("retry")); retry != "" {
		errorHTML = `<p class="error">Too many login attempts; try again in ` + html.EscapeString(retry) + `s</p>`
	}
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(writer, page("amdl hub", `<main class="login"><h1>amdl hub</h1>`+errorHTML+`<form method="post" action="/login"><input name="password" type="password" autocomplete="current-password" autofocus required><button type="submit">Log in</button></form></main>`))
}

func (server *Server) loginForm(writer http.ResponseWriter, request *http.Request) {
	err := server.checkLogin(writer, request)
	if err == nil {
		server.issueCookie(writer, request)
		http.Redirect(writer, request, "/", http.StatusSeeOther)
		return
	}
	var limited auth.RateLimited
	if errors.As(err, &limited) {
		http.Redirect(writer, request, "/login?retry="+fmt.Sprint(auth.RetryAfterSeconds(err)), http.StatusSeeOther)
		return
	}
	http.Redirect(writer, request, "/login?error=1", http.StatusSeeOther)
}

func (server *Server) logoutForm(writer http.ResponseWriter, request *http.Request) {
	if server.sessions.Authenticated(request) {
		server.sessions.Retire()
		http.SetCookie(writer, auth.ExpiredCookie())
	}
	http.Redirect(writer, request, "/login", http.StatusSeeOther)
}

func (server *Server) queuePage(writer http.ResponseWriter, request *http.Request) {
	if !server.sessions.Authenticated(request) {
		http.Redirect(writer, request, "/login", http.StatusSeeOther)
		return
	}
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(writer, page("amdl queue", `<div id="app"></div><script src="/static/app.js" defer></script>`))
}

//go:embed static/app.css
var embeddedCSS string

//go:embed static/app.js
var embeddedJS string

//go:embed static/fonts
var embeddedFonts embed.FS

func (server *Server) staticCSS(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Content-Type", "text/css; charset=utf-8")
	writer.Header().Set("Cache-Control", "no-cache")
	fmt.Fprint(writer, embeddedCSS)
}

func (server *Server) staticJS(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	writer.Header().Set("Cache-Control", "no-cache")
	fmt.Fprint(writer, embeddedJS)
}

func (server *Server) staticFont(writer http.ResponseWriter, request *http.Request) {
	name := request.PathValue("name")
	if name == "" || strings.Contains(name, "/") || strings.Contains(name, "..") {
		http.NotFound(writer, request)
		return
	}
	data, err := embeddedFonts.ReadFile("static/fonts/" + name)
	if err != nil {
		http.NotFound(writer, request)
		return
	}
	writer.Header().Set("Content-Type", "font/woff2")
	writer.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	_, _ = writer.Write(data)
}
