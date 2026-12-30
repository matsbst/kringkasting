package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matsbst/kringkasting/internal/clock"
	"github.com/matsbst/kringkasting/internal/config"
	"github.com/matsbst/kringkasting/internal/stats"
	"github.com/matsbst/kringkasting/internal/store"
)

func startCeremonyCookie(t *testing.T, p *passkeys, c ceremony) *http.Cookie {
	t.Helper()
	rec := httptest.NewRecorder()
	p.start(rec, true, c)
	for _, cookie := range rec.Result().Cookies() {
		if cookie.Name == ceremonyCookie {
			return cookie
		}
	}
	t.Fatal("start did not set ceremony cookie")
	return nil
}

func finishCeremony(p *passkeys, cookie *http.Cookie, register bool) (ceremony, bool) {
	req := httptest.NewRequest(http.MethodPost, "https://kringkast.example/admin/passkey/login/finish", nil)
	req.AddCookie(cookie)
	return p.finish(req, register)
}

// Filling the ceremony map evicts only the oldest ceremony, preferring
// unauthenticated login ceremonies over authenticated registrations so a
// login flood cannot wipe active ceremonies or drop an admin's registration.
func TestPasskeyCeremonyEviction(t *testing.T) {
	defer clock.Unpin()
	base := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	clock.Pin(base)

	p := newPasskeys("https://kringkast.example")
	if p == nil {
		t.Fatal("newPasskeys returned nil")
	}

	// Start an authenticated registration first (oldest overall).
	regCookie := startCeremonyCookie(t, p, ceremony{register: true, name: "AdminKey"})

	// Fill the remaining slots with unauthenticated login ceremonies.
	loginCookies := make([]*http.Cookie, maxCeremonies-1)
	for i := range loginCookies {
		clock.Pin(base.Add(time.Duration(i+1) * time.Millisecond))
		loginCookies[i] = startCeremonyCookie(t, p, ceremony{register: false})
	}
	if len(p.ceremonies) != maxCeremonies {
		t.Fatalf("ceremony count = %d, want %d", len(p.ceremonies), maxCeremonies)
	}

	// Trigger capacity eviction with more login ceremonies: only the oldest
	// login ceremonies should be evicted; the registration and newer logins survive.
	clock.Pin(base.Add(time.Second))
	extra1 := startCeremonyCookie(t, p, ceremony{register: false})
	clock.Pin(base.Add(2 * time.Second))
	extra2 := startCeremonyCookie(t, p, ceremony{register: false})

	if len(p.ceremonies) != maxCeremonies {
		t.Fatalf("ceremony count after eviction = %d, want %d", len(p.ceremonies), maxCeremonies)
	}

	if _, ok := finishCeremony(p, loginCookies[0], false); ok {
		t.Error("oldest login ceremony should have been evicted")
	}
	if _, ok := finishCeremony(p, loginCookies[1], false); ok {
		t.Error("second oldest login ceremony should have been evicted")
	}
	gotReg, ok := finishCeremony(p, regCookie, true)
	if !ok || gotReg.name != "AdminKey" {
		t.Errorf("registration ceremony should survive login flood: ok=%v name=%q", ok, gotReg.name)
	}
	if _, ok := finishCeremony(p, loginCookies[2], false); !ok {
		t.Error("third login ceremony should still be active")
	}
	if _, ok := finishCeremony(p, loginCookies[len(loginCookies)-1], false); !ok {
		t.Error("most recent pre-overflow login ceremony should still be active")
	}
	if _, ok := finishCeremony(p, extra1, false); !ok {
		t.Error("first post-overflow login ceremony should be active")
	}
	if _, ok := finishCeremony(p, extra2, false); !ok {
		t.Error("second post-overflow login ceremony should be active")
	}
}

// Even with identical timestamps and all-registration entries, only the
// earliest-inserted ceremony is evicted at capacity.
func TestPasskeyCeremonyEvictionAllRegistrationsAndTies(t *testing.T) {
	defer clock.Unpin()
	clock.Pin(time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC))

	p := newPasskeys("https://kringkast.example")
	cookies := make([]*http.Cookie, maxCeremonies)
	for i := range cookies {
		cookies[i] = startCeremonyCookie(t, p, ceremony{register: true, name: fmt.Sprintf("key-%d", i)})
	}
	newest := startCeremonyCookie(t, p, ceremony{register: true, name: "newest"})

	if len(p.ceremonies) != maxCeremonies {
		t.Fatalf("ceremony count = %d, want %d", len(p.ceremonies), maxCeremonies)
	}
	if _, ok := finishCeremony(p, cookies[0], true); ok {
		t.Error("oldest registration should have been evicted when full of registrations")
	}
	if got, ok := finishCeremony(p, cookies[1], true); !ok || got.name != "key-1" {
		t.Errorf("second registration should survive: ok=%v name=%q", ok, got.name)
	}
	if got, ok := finishCeremony(p, newest, true); !ok || got.name != "newest" {
		t.Errorf("newest registration should be active: ok=%v name=%q", ok, got.name)
	}
}

// passkeyLoginBegin enforces a per-client rate limit without a global lockout
// bucket, so flooding from other clients cannot lock out an admin.
func TestPasskeyLoginBeginRateLimit(t *testing.T) {
	defer clock.Unpin()
	start := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	clock.Pin(start)

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	s := &Server{
		Deps: Deps{
			Config: config.Config{AdminToken: "secret", Origin: "https://kringkast.example"},
			Store:  st,
			Stats:  stats.New(),
		},
		limiter:  newLimiter(stats.New()),
		passkeys: newPasskeys("https://kringkast.example"),
	}

	post := func(remote string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://kringkast.example/admin/passkey/login/begin", strings.NewReader("{}"))
		if strings.Contains(remote, ":") {
			req.RemoteAddr = "[" + remote + "]:12345"
		} else {
			req.RemoteAddr = remote + ":12345"
		}
		rec := httptest.NewRecorder()
		s.passkeyRoutes(rec, req, "login/begin")
		return rec
	}

	// Per-client burst is 10; 11th request from same IP is rate limited.
	for i := range 10 {
		if rec := post("203.0.113.10"); rec.Code == http.StatusTooManyRequests {
			t.Fatalf("client request %d unexpectedly rate limited", i+1)
		}
	}
	rec := post("203.0.113.10")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("11th request from same client: got %d, want 429", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "For mange forsøk") {
		t.Errorf("expected Norwegian 429 message, got %s", rec.Body.String())
	}

	// Many other IPv4 and IPv6 /64 clients flooding past their per-client
	// limits must not lock out a fresh client.
	for clientIdx := range 10 {
		ip := fmt.Sprintf("203.0.113.%d", 20+clientIdx)
		for i := range 10 {
			if r := post(ip); r.Code == http.StatusTooManyRequests {
				t.Fatalf("client %s request %d unexpectedly rate limited", ip, i+1)
			}
		}
		if r := post(ip); r.Code != http.StatusTooManyRequests {
			t.Fatalf("client %s 11th request: got %d, want 429", ip, r.Code)
		}
	}
	for subnet := range 6 {
		ip := fmt.Sprintf("2001:db8:abcd:%x::1", subnet)
		for i := range 10 {
			if r := post(ip); r.Code == http.StatusTooManyRequests {
				t.Fatalf("IPv6 client %s request %d unexpectedly rate limited", ip, i+1)
			}
		}
		if r := post(ip); r.Code != http.StatusTooManyRequests {
			t.Fatalf("IPv6 client %s 11th request: got %d, want 429", ip, r.Code)
		}
	}
	// A fresh client (the admin) must still get through while others flood.
	if r := post("203.0.113.99"); r.Code == http.StatusTooManyRequests {
		t.Fatalf("fresh client unexpectedly rate limited during flood: %d", r.Code)
	}

	// After waiting for refill, the earlier limited client is allowed again.
	clock.Pin(start.Add(15 * time.Second))
	if r := post("203.0.113.10"); r.Code == http.StatusTooManyRequests {
		t.Fatalf("request after refill still rate limited: %d", r.Code)
	}
}
