package report

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func TestParseDSN(t *testing.T) {
	d := parseDSN("https://key@bugsink.example/sub/path/42")
	if d == nil || d.endpoint != "https://bugsink.example/sub/path/api/42/store/" || d.publicKey != "key" {
		t.Errorf("parsed %+v", d)
	}
	dHTTP := parseDSN("http://key@localhost:8000/1")
	if dHTTP == nil || dHTTP.endpoint != "http://localhost:8000/api/1/store/" || dHTTP.publicKey != "key" {
		t.Errorf("parsed http %+v", dHTTP)
	}
	for _, bad := range []string{
		"",
		"not a url",
		"https://bugsink.example/42",
		"https://:secret@bugsink.example/42",
		"https://key@bugsink.example/",
		"https://key@bugsink.example",
		"https://key@:8080/42",
		"//key@bugsink.example/42",
		"ftp://key@bugsink.example/42",
		"file://key@bugsink.example/42",
		"javascript://key@bugsink.example/42",
	} {
		if parseDSN(bad) != nil {
			t.Errorf("parseDSN accepted %q", bad)
		}
		if ValidDSN(bad) {
			t.Errorf("ValidDSN accepted %q", bad)
		}
	}
}

func TestSchemelessDSNDisabledNoPanic(t *testing.T) {
	r := New("//key@bugsink.example/1", "dev", false)
	if r.Enabled() {
		t.Fatal("schemeless DSN should not enable reporter")
	}
	r.Capture(errors.New("should not panic"), nil)
}

func TestDisabledIsNoop(t *testing.T) {
	r := New("", "dev", false)
	if r.Enabled() {
		t.Fatal("enabled without DSN")
	}
	r.Capture(errors.New("ignored"), nil)
	var nilReporter *Reporter
	nilReporter.Capture(errors.New("ignored"), nil)
}

// Events carry the exception and tags only, with URLs scrubbed of userinfo and queries.
func TestEventIsScrubbed(t *testing.T) {
	received := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("x-sentry-auth"), "sentry_key=key") {
			t.Error("missing auth header")
		}
		var event map[string]any
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &event)
		received <- event
	}))
	defer server.Close()
	r := New(strings.Replace(server.URL, "http://", "http://key@", 1)+"/1", "abc", true)
	r.Capture(errors.New("failed to fetch https://user:pass@psapi.nrk.no/x?token=secret&user=me"), map[string]string{"kind": "test"})
	select {
	case event := <-received:
		value := event["exception"].(map[string]any)["values"].([]any)[0].(map[string]any)["value"]
		if value != "failed to fetch https://psapi.nrk.no/x" {
			t.Errorf("not scrubbed: %v", value)
		}
		if event["release"] != "abc" || event["environment"] != "production" || event["tags"].(map[string]any)["kind"] != "test" {
			t.Errorf("event %v", event)
		}
		for _, field := range []string{"user", "request", "server_name"} {
			if _, ok := event[field]; ok {
				t.Errorf("event carries %s", field)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no event sent")
	}
}

func TestScrubUserinfoAndQuery(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{
			in:   "https://user:pass@example.com/path",
			want: "https://example.com/path",
		},
		{
			in:   "http://key@example.com:8080/path?token=abc#frag",
			want: "http://example.com:8080/path",
		},
		{
			in:   "https://user:p@ss@example.com/path",
			want: "https://example.com/path",
		},
		{
			in:   `Get "https://user:pass@example.com/path": timeout`,
			want: `Get "https://example.com/path": timeout`,
		},
		{
			in:   "https://example.com/@author/post?ref=1",
			want: "https://example.com/@author/post",
		},
		{
			in:   "failed contacting https://example.com (owner: ops@example.com)",
			want: "failed contacting https://example.com (owner: ops@example.com)",
		},
		{
			in:   `url="https://example.com",email=ops@example.com`,
			want: `url="https://example.com",email=ops@example.com`,
		},
		{
			in:   "both https://a:b@one.example/x?k=1 and http://c@two.example/y#z",
			want: "both https://one.example/x and http://two.example/y",
		},
	}
	for _, tc := range cases {
		if got := scrub(tc.in); got != tc.want {
			t.Errorf("scrub(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestScrubUTF8SafeTruncation(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"ascii", strings.Repeat("a", maxScrubBytes+50)},
		{"two_byte_exact", strings.Repeat("ø", maxScrubBytes/2+10)},
		{"two_byte_straddle", "a" + strings.Repeat("ø", maxScrubBytes/2+10)},
		{"three_byte_straddle", "ab" + strings.Repeat("€", maxScrubBytes/3+10)},
		{"four_byte_straddle", "abc" + strings.Repeat("🔥", maxScrubBytes/4+10)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := scrub(tc.in)
			if len(got) > maxScrubBytes {
				t.Fatalf("len(got) = %d, want <= %d", len(got), maxScrubBytes)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("truncated output is not valid UTF-8")
			}
			if !strings.HasPrefix(tc.in, got) {
				t.Fatalf("truncated output is not a prefix of input")
			}
			// Verify we kept as many full runes as fit within maxScrubBytes.
			rest := tc.in[len(got):]
			_, nextSize := utf8.DecodeRuneInString(rest)
			if len(got)+nextSize <= maxScrubBytes {
				t.Fatalf("truncated too early: len=%d, next rune size=%d", len(got), nextSize)
			}
		})
	}
}

func TestSendErrors(t *testing.T) {
	t.Run("invalid endpoint does not panic", func(t *testing.T) {
		r := New("", "dev", false)
		err := r.send(&dsn{endpoint: "://bad", publicKey: "key"}, errors.New("boom"), nil, nil)
		if err == nil {
			t.Fatal("expected error for invalid endpoint")
		}
	})

	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte("error body"))
			}))
			defer server.Close()
			r := New(strings.Replace(server.URL, "http://", "http://key@", 1)+"/1", "abc", true)
			err := r.send(r.target.Load(), errors.New("boom"), nil, nil)
			if err == nil {
				t.Fatalf("expected error for HTTP %d", status)
			}
			if !strings.Contains(err.Error(), "HTTP") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}

	t.Run("success drains response body for keep-alive reuse", func(t *testing.T) {
		var addrs []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			addrs = append(addrs, r.RemoteAddr)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"1234"}`))
		}))
		defer server.Close()
		r := New(strings.Replace(server.URL, "http://", "http://key@", 1)+"/1", "abc", true)
		for range 2 {
			if err := r.send(r.target.Load(), errors.New("ok"), nil, nil); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		}
		if len(addrs) != 2 || addrs[0] != addrs[1] {
			t.Fatalf("expected connection reuse across requests, got remote addrs %v", addrs)
		}
	})
}

func TestCaptureBoundedConcurrency(t *testing.T) {
	started := make(chan struct{}, maxConcurrentSend*2)
	release := make(chan struct{})
	var inFlight atomic.Int32
	var maxSeen atomic.Int32
	var total atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxSeen.Load()
			if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
				break
			}
		}
		total.Add(1)
		started <- struct{}{}
		<-release
		inFlight.Add(-1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	r := New(strings.Replace(server.URL, "http://", "http://key@", 1)+"/1", "abc", true)

	// Burst well above the concurrency cap; Capture must not block.
	const burst = maxConcurrentSend * 4
	for range burst {
		r.Capture(errors.New("storm"), nil)
	}

	// Wait for all maxConcurrentSend slots to reach the server.
	for range maxConcurrentSend {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatalf("timed out waiting for %d concurrent sends", maxConcurrentSend)
		}
	}

	// Give any erroneously spawned extra goroutines a brief moment to hit the server.
	time.Sleep(50 * time.Millisecond)

	if got := maxSeen.Load(); got > maxConcurrentSend {
		close(release)
		t.Fatalf("max concurrent sends = %d, want <= %d", got, maxConcurrentSend)
	}
	if got := total.Load(); got != maxConcurrentSend {
		close(release)
		t.Fatalf("total sends during burst = %d, want %d", got, maxConcurrentSend)
	}

	close(release)

	waitDrained := func() {
		deadline := time.Now().Add(5 * time.Second)
		for len(r.sem) != 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if len(r.sem) != 0 {
			t.Fatalf("semaphore did not drain: %d slots still held", len(r.sem))
		}
	}
	waitDrained()

	r.Capture(errors.New("after burst"), nil)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("capture after burst did not send")
	}
	waitDrained()
}
