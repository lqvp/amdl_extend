package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := NewStore([]byte("01234567890123456789012345678901"))
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestTokenVerifiesAndRetirementRevokes(t *testing.T) {
	store := newTestStore(t)
	token := store.Issue()
	if !store.Verify(token, time.Now()) {
		t.Fatal("fresh token refused")
	}
	store.Retire()
	if store.Verify(token, time.Now()) {
		t.Fatal("retired token accepted")
	}
}

func TestRestartDoesNotResurrectRetiredSessions(t *testing.T) {
	secret := []byte("01234567890123456789012345678901")
	first, err := NewStore(secret)
	if err != nil {
		t.Fatal(err)
	}
	token := first.Issue()
	second, err := NewStore(secret)
	if err != nil {
		t.Fatal(err)
	}
	if second.Verify(token, time.Now()) {
		t.Fatal("token issued before restart accepted")
	}
}

func TestMalformedAndTamperedTokensAreRefused(t *testing.T) {
	store := newTestStore(t)
	for _, token := range []string{"", "x", "x.y", store.Issue() + "x"} {
		if store.Verify(token, time.Now()) {
			t.Fatalf("token accepted: %q", token)
		}
	}
}

func TestTokenExpires(t *testing.T) {
	store := newTestStore(t)
	token := store.Issue()
	if store.Verify(token, time.Now().Add(MaxAgeSeconds*time.Second+time.Second)) {
		t.Fatal("expired token accepted")
	}
}

func TestRateLimitBlocksAfterTenAttempts(t *testing.T) {
	store := newTestStore(t)
	now := time.Now()
	for index := 0; index < 10; index++ {
		if err := store.CheckRateLimit("127.0.0.1", now); err != nil {
			t.Fatalf("attempt %d limited: %v", index+1, err)
		}
	}
	err := store.CheckRateLimit("127.0.0.1", now)
	var limited RateLimited
	if !errors.As(err, &limited) || RetryAfterSeconds(err) <= 0 {
		t.Fatalf("err=%v", err)
	}
	if err := store.CheckRateLimit("127.0.0.2", now); err != nil {
		t.Fatalf("other address limited: %v", err)
	}
	if err := store.CheckRateLimit("127.0.0.1", now.Add(store.window+time.Second)); err != nil {
		t.Fatalf("window did not reset: %v", err)
	}
}

func TestCookieAttributesAndTLSDetection(t *testing.T) {
	cookie := Cookie("token", true)
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || !cookie.Secure || cookie.MaxAge != MaxAgeSeconds {
		t.Fatalf("cookie=%#v", cookie)
	}
	request := httptest.NewRequest("GET", "http://example.test/", nil)
	if IsTLS(request) {
		t.Fatal("plain request detected as TLS")
	}
	request = httptest.NewRequest("GET", "https://example.test/", nil)
	if !IsTLS(request) {
		t.Fatal("TLS request not detected")
	}
}
