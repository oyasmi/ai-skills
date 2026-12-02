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

func TestClaudeWindowMapsUtilizationAndResetAt(t *testing.T) {
	body := map[string]any{
		"five_hour": map[string]any{
			"utilization": float64(13.4),
			"resets_at":   "2026-08-02T04:10:00Z",
		},
		"seven_day": map[string]any{
			"percent": float64(63),
		},
	}

	w := claudeWindow(body, "five_hour", "5h", "5小时", claudeFiveHourSeconds)
	if w == nil || w.UsedPercent != 13.4 || w.ResetAt == nil || w.DurationSeconds == nil || *w.DurationSeconds != 18000 {
		t.Fatalf("unexpected five_hour window: %+v", w)
	}

	w2 := claudeWindow(body, "seven_day", "7d", "一周", claudeWeeklySeconds)
	if w2 == nil || w2.UsedPercent != 63 || w2.DurationSeconds == nil || *w2.DurationSeconds != 604800 {
		t.Fatalf("expected `percent` fallback and 7d duration, got %+v", w2)
	}

	if claudeWindow(body, "seven_day_opus", "7d_opus", "Opus", claudeWeeklySeconds) != nil {
		t.Fatal("expected a missing key to yield no window")
	}
}

func TestClaudeValidUntilPrefersTopLevelMatch(t *testing.T) {
	body := map[string]any{
		"current_period_end": "2026-08-09T08:22:32Z",
		"nested": map[string]any{
			"expires_at": "2099-01-01T00:00:00Z",
		},
	}
	got := claudeValidUntil(body)
	if got == nil {
		t.Fatal("expected a match")
	}
	want, _ := time.Parse(time.RFC3339, "2026-08-09T08:22:32Z")
	if !got.Equal(want) {
		t.Errorf("expected the top-level key to win over a nested one, got %v want %v", got, want)
	}
}

func TestClaudeValidUntilFallsBackToNested(t *testing.T) {
	body := map[string]any{
		"unrelated": "field",
		"nested": map[string]any{
			"expires_at": "2026-08-09T08:22:32Z",
		},
	}
	if got := claudeValidUntil(body); got == nil {
		t.Fatal("expected the nested match to be found when there is no top-level match")
	}
}

func TestClaudeValidUntilShallowestMatchWinsAcrossBranches(t *testing.T) {
	shallowWant, _ := time.Parse(time.RFC3339, "2026-08-09T08:22:32Z")

	branchDeep := map[string]any{
		"inner": map[string]any{
			"expires_at": "2099-01-01T00:00:00Z",
		},
	}
	branchShallow := map[string]any{
		"expires_at": "2026-08-09T08:22:32Z",
	}
	body := map[string]any{
		"wrapper": []any{branchDeep, branchShallow},
	}

	got := claudeValidUntil(body)
	if got == nil || !got.Equal(shallowWant) {
		t.Fatalf("expected the shallower sibling match %v, got %v", shallowWant, got)
	}
}

func TestClaudeValidUntilNoMatch(t *testing.T) {
	body := map[string]any{"five_hour": map[string]any{"utilization": float64(1)}}
	if got := claudeValidUntil(body); got != nil {
		t.Errorf("expected no match, got %v", got)
	}
}

func TestClaudeFetchWebSourceAndAccountAndRateLimit(t *testing.T) {
	cfg := config.Default()
	cfg.ClaudeSource = "web"
	pWeb := NewClaude(cfg)
	snap := pWeb.Fetch(context.Background())
	if snap.State != quota.StateNoData || !strings.Contains(snap.Error, "钥匙链") {
		t.Fatalf("expected web-source no_data hint, got %+v", snap)
	}

	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	expMs := float64(time.Now().Add(time.Hour).UnixMilli())
	credBytes, _ := json.Marshal(map[string]any{
		"claudeAiOauth": map[string]any{
			"accessToken": "tok-1234567890",
			"expiresAt":   expMs,
		},
	})
	_ = os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), credBytes, 0o600)
	_ = os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"oauthAccount":{"emailAddress":"User@Example.com"}}`), 0o600)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "claude-code/2.1.0" {
			t.Errorf("unexpected UA %q", r.Header.Get("User-Agent"))
		}
		if r.URL.Path == "/429" {
			w.Header().Set("Retry-After", "90")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Write([]byte(`{"five_hour":{"utilization":20,"resets_at":"2099-01-01T00:00:00Z"}}`))
	}))
	defer srv.Close()

	cfg.ClaudeSource = "oauth"
	p := NewClaude(cfg)
	p.homeDir = home
	p.apiURL = srv.URL

	okSnap := p.Fetch(context.Background())
	if okSnap.State != quota.StateOK || okSnap.Account != "user@example.com" || len(okSnap.Windows) != 1 {
		t.Fatalf("unexpected claude snapshot: %+v", okSnap)
	}

	p.apiURL = srv.URL + "/429"
	rlSnap := p.Fetch(context.Background())
	if rlSnap.State != quota.StateError || rlSnap.RetryAfter == nil {
		t.Fatalf("expected 429 error with RetryAfter, got %+v", rlSnap)
	}
}
