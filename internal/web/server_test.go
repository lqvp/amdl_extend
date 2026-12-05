package web

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lqvp/amdl_extend/internal/auth"
	"github.com/lqvp/amdl_extend/internal/config"
)

func newTestServer(t *testing.T) *Server {
	t.Helper()
	settings := &config.Settings{Password: "correct horse", SessionSecret: []byte("01234567890123456789012345678901")}
	sessions, err := auth.NewStore(settings.SessionSecret)
	if err != nil {
		t.Fatal(err)
	}
	return New(settings, sessions, nil)
}

func login(t *testing.T, server *Server, remoteAddr, password string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest("POST", "/api/auth/login", strings.NewReader(`{"password":"`+password+`"}`))
	request.Header.Set("Content-Type", "application/json")
	request.RemoteAddr = remoteAddr
	server.ServeHTTP(recorder, request)
	return recorder
}

func TestLoginSessionAndGlobalLogout(t *testing.T) {
	server := newTestServer(t)
	bad := login(t, server, "10.0.0.1:1234", "wrong")
	if bad.Code != http.StatusUnauthorized || !strings.Contains(bad.Body.String(), auth.LoginFailed) {
		t.Fatalf("bad login: %d %s", bad.Code, bad.Body.String())
	}
	good := login(t, server, "10.0.0.1:1234", "correct horse")
	if good.Code != http.StatusOK {
		t.Fatalf("good login: %d %s", good.Code, good.Body.String())
	}
	cookies := good.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != auth.CookieName || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode || cookies[0].MaxAge != auth.MaxAgeSeconds {
		t.Fatalf("cookies=%#v", cookies)
	}

	session := httptest.NewRecorder()
	request := httptest.NewRequest("GET", "/api/auth/session", nil)
	request.AddCookie(cookies[0])
	server.ServeHTTP(session, request)
	if session.Code != http.StatusOK {
		t.Fatalf("session: %d", session.Code)
	}

	logout := httptest.NewRecorder()
	request = httptest.NewRequest("POST", "/api/auth/logout", nil)
	request.AddCookie(cookies[0])
	server.ServeHTTP(logout, request)
	if logout.Code != http.StatusOK {
		t.Fatalf("logout: %d", logout.Code)
	}

	session = httptest.NewRecorder()
	request = httptest.NewRequest("GET", "/api/auth/session", nil)
	request.AddCookie(cookies[0])
	server.ServeHTTP(session, request)
	if session.Code != http.StatusUnauthorized {
		t.Fatalf("retired session: %d", session.Code)
	}
}

func TestSuccessfulLoginRestoresAttemptBudget(t *testing.T) {
	server := newTestServer(t)
	for index := 0; index < 9; index++ {
		login(t, server, "10.0.0.3:1234", "wrong")
	}
	if response := login(t, server, "10.0.0.3:1234", "correct horse"); response.Code != http.StatusOK {
		t.Fatalf("correct login: %d", response.Code)
	}
	for index := 0; index < 9; index++ {
		if response := login(t, server, "10.0.0.3:1234", "wrong"); response.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", index+1, response.Code)
		}
	}
}

func TestOversizeLoginBodyIsRejected(t *testing.T) {
	server := newTestServer(t)
	recorder := httptest.NewRecorder()
	body := strings.NewReader(`{"password":"correct horse","padding":"` + strings.Repeat("x", 8192) + `"}`)
	request := httptest.NewRequest("POST", "/api/auth/login", body)
	request.Header.Set("Content-Type", "application/json")
	server.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d", recorder.Code)
	}
}

func TestMultipartLoginIsAccepted(t *testing.T) {
	server := newTestServer(t)
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("password", "correct horse"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest("POST", "/api/auth/login", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.RemoteAddr = "10.0.0.4:1234"
	server.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestLoginRateLimitResponse(t *testing.T) {
	server := newTestServer(t)
	for index := 0; index < 10; index++ {
		login(t, server, "10.0.0.2:1234", "wrong")
	}
	response := login(t, server, "10.0.0.2:1234", "correct horse")
	if response.Code != http.StatusTooManyRequests {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if response.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After")
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || body["retry_after"] == nil {
		t.Fatalf("body=%v err=%v", body, err)
	}
}

func TestPagesRedirectsAndSecurityHeaders(t *testing.T) {
	server := newTestServer(t)
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest("GET", "/", nil))
	if recorder.Code != http.StatusSeeOther || recorder.Header().Get("Location") != "/login" {
		t.Fatalf("root redirect: %d %q", recorder.Code, recorder.Header().Get("Location"))
	}
	for _, header := range []string{"X-Content-Type-Options", "X-Frame-Options", "Content-Security-Policy", "Referrer-Policy"} {
		if recorder.Header().Get(header) == "" {
			t.Fatalf("missing %s", header)
		}
	}
	recorder = httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest("GET", "/login", nil))
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "password") {
		t.Fatalf("login page: %d", recorder.Code)
	}
}

func TestAnonymousLogoutDoesNotDeleteCookie(t *testing.T) {
	server := newTestServer(t)
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest("POST", "/logout", nil))
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("status=%d", recorder.Code)
	}
	if len(recorder.Result().Cookies()) != 0 {
		t.Fatalf("forced logout cookies=%#v", recorder.Result().Cookies())
	}
}

func TestStaticAssetsArePublicAndNoCache(t *testing.T) {
	server := newTestServer(t)
	for _, path := range []string{"/static/app.css", "/static/app.js"} {
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, httptest.NewRequest("GET", path, nil))
		if recorder.Code != http.StatusOK || recorder.Header().Get("Cache-Control") != "no-cache" {
			t.Fatalf("%s: %d cache=%q", path, recorder.Code, recorder.Header().Get("Cache-Control"))
		}
	}
}

func TestStaticCSSIsLightSakuraTheme(t *testing.T) {
	if !strings.Contains(embeddedCSS, "color-scheme: light") || strings.Contains(embeddedCSS, "color-scheme: dark") {
		t.Fatal("the UI theme must stay a light theme")
	}
	for _, token := range []string{"--pink-fill", "--pink-accent", "prefers-reduced-motion"} {
		if !strings.Contains(embeddedCSS, token) {
			t.Fatalf("embedded CSS is missing %s", token)
		}
	}
}
