package httpjson

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/oyasmi/ai-skills/tools/aiquota/internal/config"
)

func TestFetchSuccessAndNotJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json" {
			w.Write([]byte(`{"ok":true}`))
			return
		}
		w.Write([]byte("not json"))
	}))
	defer srv.Close()

	c := New(config.Proxy{}, false, 5*time.Second)
	res := c.Fetch(context.Background(), "GET", srv.URL+"/json", nil, nil)
	if res.Kind != KindSuccess || res.StatusCode != 200 {
		t.Fatalf("expected KindSuccess, got %+v", res)
	}

	res2 := c.Fetch(context.Background(), "GET", srv.URL+"/text", nil, nil)
	if res2.Kind != KindNotJSON {
		t.Fatalf("expected KindNotJSON, got %+v", res2)
	}
}

func TestFetchStatus429RetryAfterAndErrorBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"error":"rate_limited"}`))
	}))
	defer srv.Close()

	c := New(config.Proxy{}, false, 5*time.Second)
	res := c.Fetch(context.Background(), "GET", srv.URL, nil, nil)
	if res.Kind != KindStatus || res.StatusCode != 429 {
		t.Fatalf("expected 429 KindStatus, got %+v", res)
	}
	if res.RetryAfter == nil || time.Until(*res.RetryAfter) < 100*time.Second {
		t.Fatalf("expected RetryAfter ~120s in future, got %v", res.RetryAfter)
	}
	if !strings.Contains(string(res.RawBody), "rate_limited") {
		t.Fatalf("expected raw error body preserved, got %q", string(res.RawBody))
	}
}

func TestFetchTooLarge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(strings.Repeat("a", 200)))
	}))
	defer srv.Close()

	c := NewWithOptions(config.Proxy{}, false, 5*time.Second, Options{MaxBytes: 64})
	res := c.Fetch(context.Background(), "GET", srv.URL, nil, nil)
	if res.Kind != KindTooLarge {
		t.Fatalf("expected KindTooLarge, got %+v", res)
	}
}

func TestBlockCrossOriginRedirect(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"leaked":true}`))
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirector.Close()

	c := NewWithOptions(config.Proxy{}, false, 5*time.Second, Options{
		CheckRedirect: BlockCrossOriginRedirect("cursor.com"),
	})
	res := c.Fetch(context.Background(), "GET", redirector.URL, map[string]string{"Cookie": "secret"}, nil)
	if res.Kind != KindStatus || res.StatusCode != http.StatusFound {
		t.Fatalf("expected redirect to stop at 302, got %+v", res)
	}
}

func TestAllowsOrigin(t *testing.T) {
	cases := []struct {
		raw  string
		host string
		want bool
	}{
		{"https://cursor.com/api/usage-summary", "cursor.com", true},
		{"https://cursor.com:443/api", "cursor.com", true},
		{"http://cursor.com/api", "cursor.com", false},
		{"https://cursor.com:8443/api", "cursor.com", false},
		{"https://evil.com/api", "cursor.com", false},
		{"https://user@cursor.com/api", "cursor.com", false},
	}
	for _, tc := range cases {
		u, _ := url.Parse(tc.raw)
		if got := AllowsOrigin(u, tc.host); got != tc.want {
			t.Errorf("AllowsOrigin(%q, %q) = %v, want %v", tc.raw, tc.host, got, tc.want)
		}
	}
}
