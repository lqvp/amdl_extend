package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lqvp/amdl_extend/internal/auth"
	"github.com/lqvp/amdl_extend/internal/config"
	"github.com/lqvp/amdl_extend/internal/web"
)

func TestHealthEndpoint(t *testing.T) {
	settings := &config.Settings{Password: "password", SessionSecret: []byte("01234567890123456789012345678901")}
	sessions, err := auth.NewStore(settings.SessionSecret)
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	web.New(settings, sessions, nil).ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["status"] != "ok" {
		t.Fatalf("body = %#v", body)
	}
}
