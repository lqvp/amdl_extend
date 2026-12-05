package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const CookieName = "amd_hub_session"
const MaxAgeSeconds = 12 * 60 * 60
const LoginFailed = "Wrong password."

type RateLimited struct{ RetryAfter time.Duration }

func (err RateLimited) Error() string {
	return fmt.Sprintf("too many login attempts; try again in %.0fs", err.RetryAfter.Seconds())
}

type Store struct {
	secret      []byte
	maxAttempts int
	window      time.Duration
	maxAge      time.Duration

	mu         sync.Mutex
	attempts   map[string][]time.Time
	generation int
}

func NewStore(secret []byte) (*Store, error) {
	if len(secret) < 32 {
		return nil, fmt.Errorf("session secret must be at least 32 bytes, got %d", len(secret))
	}
	return &Store{secret: append([]byte(nil), secret...), maxAttempts: 10, window: 5 * time.Minute, maxAge: MaxAgeSeconds * time.Second, attempts: make(map[string][]time.Time), generation: int(time.Now().UnixNano())}, nil
}

func VerifyPassword(candidate, expected string) bool {
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(expected)) == 1
}

func (store *Store) CheckRateLimit(address string, now time.Time) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	cutoff := now.Add(-store.window)
	attempts := store.attempts[address]
	kept := attempts[:0]
	for _, attempt := range attempts {
		if attempt.After(cutoff) {
			kept = append(kept, attempt)
		}
	}
	if len(kept) >= store.maxAttempts {
		store.attempts[address] = kept
		oldest := kept[0]
		return RateLimited{RetryAfter: oldest.Add(store.window).Sub(now)}
	}
	store.attempts[address] = append(kept, now)
	if len(store.attempts) > 4096+4096/3 {
		for key, values := range store.attempts {
			fresh := values[:0]
			for _, attempt := range values {
				if attempt.After(cutoff) {
					fresh = append(fresh, attempt)
				}
			}
			if len(fresh) == 0 {
				delete(store.attempts, key)
			} else {
				store.attempts[key] = fresh
			}
		}
		if overflow := len(store.attempts) - 4096; overflow > 0 {
			keys := make([]string, 0, len(store.attempts))
			for key := range store.attempts {
				keys = append(keys, key)
			}
			sort.Slice(keys, func(left, right int) bool {
				return store.attempts[keys[left]][0].Before(store.attempts[keys[right]][0])
			})
			for _, key := range keys[:overflow] {
				delete(store.attempts, key)
			}
		}
	}
	return nil
}

type tokenPayload struct {
	Version    int   `json:"v"`
	Generation int   `json:"g"`
	Expires    int64 `json:"exp"`
}

func (store *Store) Issue() string {
	store.mu.Lock()
	generation := store.generation
	store.mu.Unlock()
	payload, _ := json.Marshal(tokenPayload{Version: 1, Generation: generation, Expires: time.Now().Add(store.maxAge).Unix()})
	body := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, store.secret)
	mac.Write([]byte("amd-hub.session.v1\n"))
	mac.Write(payload)
	return body + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (store *Store) Verify(token string, now time.Time) bool {
	body, signature, ok := strings.Cut(token, ".")
	if !ok || body == "" || signature == "" {
		return false
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return false
	}
	expected := hmac.New(sha256.New, store.secret)
	expected.Write([]byte("amd-hub.session.v1\n"))
	expected.Write(payloadBytes)
	actual, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil || subtle.ConstantTimeCompare(expected.Sum(nil), actual) != 1 {
		return false
	}
	var payload tokenPayload
	if err := json.Unmarshal(payloadBytes, &payload); err != nil || payload.Version != 1 || payload.Expires < now.Unix() {
		return false
	}
	store.mu.Lock()
	generation := store.generation
	store.mu.Unlock()
	return payload.Generation == generation
}

func (store *Store) Forget(address string) {
	store.mu.Lock()
	delete(store.attempts, address)
	store.mu.Unlock()
}

func (store *Store) Retire() int {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.generation++
	return store.generation
}

func (store *Store) Authenticated(request *http.Request) bool {
	cookie, err := request.Cookie(CookieName)
	return err == nil && store.Verify(cookie.Value, time.Now())
}

func ClientAddress(request *http.Request) string {
	host, _, err := net.SplitHostPort(request.RemoteAddr)
	if err == nil {
		return host
	}
	return request.RemoteAddr
}

func Cookie(token string, secure bool) *http.Cookie {
	return &http.Cookie{Name: CookieName, Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: secure, MaxAge: MaxAgeSeconds}
}

func ExpiredCookie() *http.Cookie {
	return &http.Cookie{Name: CookieName, Value: "", Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1}
}

func IsTLS(request *http.Request) bool { return request.TLS != nil || request.URL.Scheme == "https" }

func RetryAfterSeconds(err error) int {
	var limited RateLimited
	if errors.As(err, &limited) {
		seconds := int(limited.RetryAfter.Round(time.Second).Seconds())
		if seconds < 1 {
			return 1
		}
		return seconds
	}
	return 0
}

func ParseRetryQuery(query string) string {
	if query == "" {
		return ""
	}
	if seconds, err := strconv.Atoi(query); err == nil && seconds > 0 {
		return strconv.Itoa(seconds)
	}
	return ""
}
