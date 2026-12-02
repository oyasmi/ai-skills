package providers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oyasmi/ai-skills/tools/aiquota/internal/config"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/quota"
)

func TestGeminiWebSourceDoesNotFallbackToCLI(t *testing.T) {
	cfg := config.Default()
	cfg.GeminiEnabled = true
	cfg.GeminiSource = "web"
	p := NewGemini(cfg)
	snap := p.Fetch(context.Background())
	if snap.State != quota.StateNoData || !strings.Contains(snap.Error, "钥匙链") {
		t.Fatalf("expected web source no_data hint, got %+v", snap)
	}
}

func TestGeminiAuthTypeGuards(t *testing.T) {
	for _, tc := range []struct {
		authType string
		want     string
	}{
		{"gemini-api-key", "API Key"},
		{"vertex-ai", "Vertex AI"},
	} {
		home := t.TempDir()
		_ = os.MkdirAll(filepath.Join(home, ".gemini"), 0o700)
		_ = os.WriteFile(filepath.Join(home, ".gemini", "settings.json"),
			[]byte(`{"security":{"auth":{"selectedType":"`+tc.authType+`"}}}`), 0o600)

		p := NewGemini(config.Default())
		p.homeDir = home
		snap := p.Fetch(context.Background())
		if snap.State != quota.StateError || !strings.Contains(snap.Error, tc.want) {
			t.Errorf("authType=%q: got %+v, want error containing %q", tc.authType, snap, tc.want)
		}
	}
}

func TestGeminiCLIFetchAndInMemoryRefreshOn401(t *testing.T) {
	home := t.TempDir()
	_ = os.MkdirAll(filepath.Join(home, ".gemini"), 0o700)

	idToken := makeFakeJWT(map[string]any{
		"email": "Dev@Example.com",
		"sub":   "sub-123",
	})
	credsBytes, _ := json.Marshal(map[string]any{
		"access_token":  "stale-disk-token",
		"refresh_token": "refresh-xyz",
		"id_token":      idToken,
		"expiry_date":   float64(time.Now().Add(time.Hour).UnixMilli()),
	})
	credsPath := filepath.Join(home, ".gemini", "oauth_creds.json")
	_ = os.WriteFile(credsPath, credsBytes, 0o600)
	origDiskContent, _ := os.ReadFile(credsPath)

	refreshCalls := 0
	quotaCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			refreshCalls++
			w.Write([]byte(`{"access_token":"fresh-mem-token","expires_in":3600}`))
		case "/loadCodeAssist":
			if r.Header.Get("Authorization") == "Bearer stale-disk-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Write([]byte(`{"currentTier":{"id":"free-tier"},"paidTier":{"name":"Google AI Pro"},"cloudaicompanionProject":"proj-1"}`))
		case "/retrieveUserQuota":
			quotaCalls++
			if r.Header.Get("Authorization") != "Bearer fresh-mem-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Write([]byte(`{"buckets":[
				{"modelId":"gemini-2.5-flash","tokenType":"REQUESTS","remainingFraction":0.7,"resetTime":"2099-01-01T00:00:00Z"},
				{"modelId":"gemini-2.5-pro","tokenType":"REQUESTS","remainingFraction":0.4,"resetTime":"2099-01-01T00:00:00Z"},
				{"modelId":"gemini-2.5-pro","tokenType":"REQUESTS","remainingFraction":0.2,"resetTime":"2099-01-01T00:00:00Z"},
				{"modelId":"gemini-2.5-pro_vertex","tokenType":"REQUESTS","remainingFraction":0.1}
			]}`))
		}
	}))
	defer srv.Close()

	p := NewGemini(config.Default())
	p.homeDir = home
	p.tokenURL = srv.URL + "/token"
	p.codeAssistURL = srv.URL + "/loadCodeAssist"
	p.quotaURL = srv.URL + "/retrieveUserQuota"
	p.getenv = func(k string) string {
		switch k {
		case "GEMINI_OAUTH_CLIENT_ID":
			return "cid-1"
		case "GEMINI_OAUTH_CLIENT_SECRET":
			return "csec-1"
		}
		return ""
	}

	snap := p.Fetch(context.Background())
	if snap.State != quota.StateOK {
		t.Fatalf("expected OK after 401 refresh retry, got %+v", snap)
	}
	snap.Normalize(time.Now())
	if refreshCalls != 1 || quotaCalls != 1 {
		t.Fatalf("expected 1 refresh + 1 quota call, got %d / %d", refreshCalls, quotaCalls)
	}
	if snap.Account != "dev@example.com" || snap.Plan != "Google AI Pro" {
		t.Fatalf("unexpected account/plan: %q / %q", snap.Account, snap.Plan)
	}
	if len(snap.Windows) != 2 {
		t.Fatalf("expected 2 deduped non-vertex windows, got %+v", snap.Windows)
	}
	// Pro sorted before Flash, conservative merge keeps higher usedPercent (80% over 60%).
	if snap.Windows[0].Label != "gemini-2.5-pro · REQUESTS" || snap.Windows[0].UsedPercent != 80 {
		t.Fatalf("unexpected pro window: %+v", snap.Windows[0])
	}
	if snap.Windows[1].Label != "gemini-2.5-flash · REQUESTS" || snap.Windows[1].UsedPercent != 30 {
		t.Fatalf("unexpected flash window: %+v", snap.Windows[1])
	}
	// Strictly read-only: disk oauth_creds.json must be untouched!
	afterDiskContent, _ := os.ReadFile(credsPath)
	if string(afterDiskContent) != string(origDiskContent) {
		t.Fatal("oauth_creds.json was modified on disk; Gemini provider must be strictly read-only")
	}
}

func TestGeminiUnsupportedClientError(t *testing.T) {
	home := t.TempDir()
	_ = os.MkdirAll(filepath.Join(home, ".gemini"), 0o700)
	credsBytes, _ := json.Marshal(map[string]any{
		"access_token": "tok-ok",
		"expiry_date":  float64(time.Now().Add(time.Hour).UnixMilli()),
	})
	_ = os.WriteFile(filepath.Join(home, ".gemini", "oauth_creds.json"), credsBytes, 0o600)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/loadCodeAssist":
			w.Write([]byte(`{"ineligibleTiers":[{"reasonCode":"UNSUPPORTED_CLIENT"}]}`))
		case "/retrieveUserQuota":
			w.Write([]byte(`{"buckets":[]}`))
		}
	}))
	defer srv.Close()

	p := NewGemini(config.Default())
	p.homeDir = home
	p.codeAssistURL = srv.URL + "/loadCodeAssist"
	p.quotaURL = srv.URL + "/retrieveUserQuota"

	snap := p.Fetch(context.Background())
	if snap.State != quota.StateError || !strings.Contains(snap.Error, "不受支持") {
		t.Fatalf("expected UNSUPPORTED_CLIENT error, got %+v", snap)
	}
}

func TestParseGeminiOAuthCredentialsFromPackageJS(t *testing.T) {
	content := `const OAUTH_CLIENT_ID = "12345.apps.googleusercontent.com"; const OAUTH_CLIENT_SECRET = 'GOCSPX-secret_99';`
	c, ok := parseGeminiOAuthCredentials(content)
	if !ok || c.clientID != "12345.apps.googleusercontent.com" || c.clientSecret != "GOCSPX-secret_99" {
		t.Fatalf("unexpected parsed oauth client: %+v ok=%v", c, ok)
	}
}
