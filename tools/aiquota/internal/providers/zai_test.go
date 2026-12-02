package providers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/oyasmi/ai-skills/tools/aiquota/internal/config"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/quota"
)

func TestZaiWindowKeyIsStableNotLocalized(t *testing.T) {
	cases := []struct {
		unit, number int
		want         string
	}{
		{5, 30, "zai_30m"},
		{3, 5, "zai_5h"},
		{1, 7, "zai_7d"},
		{1, 1, "zai_1d"},
		{6, 1, "zai_1w"},
		{6, 2, "zai_2w"},
		{9, 3, "zai_3u"},
	}
	for _, c := range cases {
		got := zaiWindowKey(c.unit, c.number)
		if got != c.want {
			t.Errorf("zaiWindowKey(%d, %d) = %q, want %q", c.unit, c.number, got, c.want)
		}
		for _, r := range got {
			if r > 127 {
				t.Errorf("zaiWindowKey(%d, %d) = %q contains a non-ASCII rune", c.unit, c.number, got)
			}
		}
	}
}

func TestZaiWindowsMapsFieldsAndDuration(t *testing.T) {
	limits := []any{
		map[string]any{
			"type": "TOKENS_LIMIT", "unit": float64(3), "number": float64(5),
			"percentage": float64(42.5), "nextResetTime": float64(1735689600000),
		},
		map[string]any{
			"type": "TOKENS_LIMIT", "unit": float64(1), "number": float64(7),
			"percentage": float64(10),
		},
		map[string]any{"type": "OTHER_LIMIT", "unit": float64(1), "number": float64(1), "percentage": float64(99)},
	}

	windows := zaiWindows(limits)
	if len(windows) != 2 {
		t.Fatalf("expected non-TOKENS_LIMIT entries to be skipped, got %d windows", len(windows))
	}

	if windows[0].Key != "zai_5h" || windows[0].UsedPercent != 42.5 || windows[0].DurationSeconds == nil || *windows[0].DurationSeconds != 18000 {
		t.Errorf("unexpected first window: %+v", windows[0])
	}
	if windows[0].ResetAt == nil {
		t.Error("expected nextResetTime to populate ResetAt")
	}
	if windows[1].Key != "zai_7d" || windows[1].Label != "一周" || windows[1].DurationSeconds == nil || *windows[1].DurationSeconds != 604800 {
		t.Errorf("unexpected second window: %+v", windows[1])
	}
}

func TestZaiWindowsDedupesKeyNotLabel(t *testing.T) {
	limits := []any{
		map[string]any{"type": "TOKENS_LIMIT", "unit": float64(1), "number": float64(7), "percentage": float64(10)},
		map[string]any{"type": "TOKENS_LIMIT", "unit": float64(1), "number": float64(7), "percentage": float64(20)},
	}

	windows := zaiWindows(limits)
	if len(windows) != 2 {
		t.Fatalf("expected 2 windows, got %d", len(windows))
	}
	if windows[0].Key == windows[1].Key {
		t.Errorf("expected duplicate windows to get distinct keys, both are %q", windows[0].Key)
	}
	if windows[1].Label != "一周 2" {
		t.Errorf("expected the second duplicate's label to be disambiguated, got %q", windows[1].Label)
	}
}

func TestZaiFetchAccountMaskAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Write([]byte(`{"data":{"planName":"GLM Pro","limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":25}]}}`))
		case "/429":
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.ZaiToken = "secret-token-9876"
	p := NewZai(cfg)
	p.apiURL = srv.URL + "/ok"
	snap := p.Fetch(context.Background())
	if snap.State != quota.StateOK || snap.Account != "secr…9876" || snap.Plan != "GLM Pro" {
		t.Fatalf("unexpected zai snapshot: %+v", snap)
	}

	p.apiURL = srv.URL + "/429"
	rl := p.Fetch(context.Background())
	if rl.State != quota.StateError || rl.RetryAfter == nil {
		t.Fatalf("expected 429 retry-after, got %+v", rl)
	}
}
