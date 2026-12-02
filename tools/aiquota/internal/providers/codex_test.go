package providers

import (
	"context"
	"encoding/base64"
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

func TestCodexWindowUsedPercentAndDynamicLabels(t *testing.T) {
	m := map[string]any{
		"primary_window": map[string]any{
			"used_percent":         float64(1.2),
			"reset_at":             "2026-08-02T04:53:45Z",
			"limit_window_seconds": float64(604800), // weekly-only plan in primary slot
		},
	}
	w := codexWindowUsedPercent(m, "primary_window", "5h", "5小时", "reset_at", "limit_window_seconds", 1)
	if w == nil || w.UsedPercent != 1.2 || w.Label != "一周" || w.Key != "7d" || w.ResetAt == nil {
		t.Fatalf("expected weekly-only primary window labeled 一周/7d, got %+v", w)
	}
	if w.DurationSeconds == nil || *w.DurationSeconds != 604800 {
		t.Fatalf("expected duration 604800, got %v", w.DurationSeconds)
	}

	if codexWindowUsedPercent(m, "secondary_window", "7d", "一周", "reset_at", "limit_window_seconds", 1) != nil {
		t.Fatal("expected missing key to yield no window")
	}

	noPercent := map[string]any{"primary_window": map[string]any{"reset_at": "2026-08-02T04:53:45Z"}}
	if codexWindowUsedPercent(noPercent, "primary_window", "5h", "5小时", "reset_at", "limit_window_seconds", 1) != nil {
		t.Fatal("expected missing used_percent to yield no window")
	}
}

func TestCodexNonExpired(t *testing.T) {
	future := time.Now().Add(24 * time.Hour).Format(time.RFC3339)
	if got := codexNonExpired(future); got == nil {
		t.Error("expected a future date to be kept")
	}

	past := time.Now().Add(-24 * time.Hour).Format(time.RFC3339)
	if got := codexNonExpired(past); got != nil {
		t.Errorf("expected a past date to be dropped as stale, got %v", got)
	}

	if got := codexNonExpired(nil); got != nil {
		t.Errorf("expected nil input to yield nil, got %v", got)
	}
}

func TestStringField(t *testing.T) {
	m := map[string]any{"a": "x", "b": "", "c": 1}
	if v, ok := stringField(m, "a"); !ok || v != "x" {
		t.Errorf("expected a=x, got %q ok=%v", v, ok)
	}
	if _, ok := stringField(m, "b"); ok {
		t.Error("expected empty string field to report not-ok")
	}
	if _, ok := stringField(m, "c"); ok {
		t.Error("expected non-string field to report not-ok")
	}
	if _, ok := stringField(nil, "a"); ok {
		t.Error("expected nil map to report not-ok")
	}
}

func makeFakeJWT(claims map[string]any) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	payloadBytes, _ := json.Marshal(claims)
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return header + "." + payload + ".sig"
}

func TestCodexMultiProfileAndStaleSessionFallback(t *testing.T) {
	userHome := t.TempDir()
	workHome := filepath.Join(userHome, ".codex-work")
	if err := os.MkdirAll(filepath.Join(workHome, "sessions", "2026", "12", "02"), 0o700); err != nil {
		t.Fatal(err)
	}

	idToken := makeFakeJWT(map[string]any{
		"email": "Work@Example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_plan_type":                 "pro",
			"chatgpt_subscription_active_until": time.Now().Add(48 * time.Hour).Format(time.RFC3339),
		},
	})
	authBytes, _ := json.Marshal(map[string]any{
		"tokens": map[string]any{
			"access_token": "tok-abc",
			"id_token":     idToken,
		},
	})
	_ = os.WriteFile(filepath.Join(workHome, "auth.json"), authBytes, 0o600)

	sessionLine := `{"payload":{"type":"token_count","rate_limits":{"primary":{"used_percent":35,"resets_at":1893456000,"window_minutes":300}}}}` + "\n"
	_ = os.WriteFile(filepath.Join(workHome, "sessions", "2026", "12", "02", "rollout.jsonl"), []byte(sessionLine), 0o600)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	tildePath := "~/.codex-work"
	profile := config.CodexProfile{ID: "work", Label: "工作账号", HomePath: &tildePath}
	p := NewCodexProfile(profile, config.Default(), userHome, func(string) string { return "" })
	p.apiURL = srv.URL

	snap := p.Fetch(context.Background())
	if snap.ID != "codex:work" || snap.BrandID != "codex" || snap.Name != "Codex · 工作账号" {
		t.Fatalf("unexpected identity: %+v", snap)
	}
	if snap.State != quota.StateStale || snap.Source != "session_file" {
		t.Fatalf("expected stale session_file fallback on 401, got state=%v source=%q err=%q", snap.State, snap.Source, snap.Error)
	}
	if !strings.Contains(snap.Error, "codex login") {
		t.Fatalf("expected actionable 401 message, got %q", snap.Error)
	}
	if snap.Account != "work@example.com" || snap.Plan != "Pro" {
		t.Fatalf("unexpected account/plan: %q / %q", snap.Account, snap.Plan)
	}
	if len(snap.Windows) != 1 || snap.Windows[0].Label != "5小时" || *snap.Windows[0].DurationSeconds != 18000 {
		t.Fatalf("unexpected fallback windows: %+v", snap.Windows)
	}
}

func TestCodexResolveEnvHomeAndMissingExplicitErrors(t *testing.T) {
	userHome := t.TempDir()
	envHome := filepath.Join(userHome, "env-codex")
	_ = os.MkdirAll(envHome, 0o700)

	resolved, err := resolveCodexHome(config.DefaultCodexProfile(), userHome, func(k string) string {
		if k == "CODEX_HOME" {
			return envHome
		}
		return ""
	})
	if err != nil || resolved != envHome {
		t.Fatalf("expected CODEX_HOME %q, got %q err=%v", envHome, resolved, err)
	}

	missing := filepath.Join(userHome, "does-not-exist")
	p := NewCodexProfile(config.CodexProfile{ID: "bad", Label: "Bad", HomePath: &missing}, config.Default(), userHome, nil)
	snap := p.Fetch(context.Background())
	if snap.State != quota.StateError || !strings.Contains(snap.Error, "不存在") {
		t.Fatalf("expected missing directory error, got %+v", snap)
	}
}
