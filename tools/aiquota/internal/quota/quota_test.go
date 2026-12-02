package quota

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestNormalizeClampsAndRounds(t *testing.T) {
	now := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	reset := now.Add(90 * time.Second)
	dur := int64(18000)
	zero := int64(0)
	s := Snapshot{
		ID:      "codex:work",
		Account: "  user@example.com  ",
		Windows: []Window{
			{UsedPercent: 142.333, ResetAt: &reset, DurationSeconds: &dur},
			{UsedPercent: -5, DurationSeconds: &zero},
		},
	}
	s.Normalize(now)

	if s.BrandID != "codex:work" {
		t.Fatalf("expected BrandID fallback to ID, got %q", s.BrandID)
	}
	if s.Account != "user@example.com" {
		t.Fatalf("expected trimmed account, got %q", s.Account)
	}
	if s.Windows[0].UsedPercent != 100 {
		t.Fatalf("expected clamp to 100, got %v", s.Windows[0].UsedPercent)
	}
	if s.Windows[0].RemainingPercent != 0 {
		t.Fatalf("expected remaining 0, got %v", s.Windows[0].RemainingPercent)
	}
	if s.Windows[0].ResetInSeconds == nil || *s.Windows[0].ResetInSeconds != 90 {
		t.Fatalf("expected reset_in_seconds=90, got %v", s.Windows[0].ResetInSeconds)
	}
	if s.Windows[0].DurationSeconds == nil || *s.Windows[0].DurationSeconds != 18000 {
		t.Fatalf("expected duration_seconds=18000, got %v", s.Windows[0].DurationSeconds)
	}
	if s.Windows[1].UsedPercent != 0 || s.Windows[1].RemainingPercent != 100 {
		t.Fatalf("expected clamp to 0/100, got %v/%v", s.Windows[1].UsedPercent, s.Windows[1].RemainingPercent)
	}
	if s.Windows[1].DurationSeconds != nil {
		t.Fatalf("expected non-positive duration stripped, got %v", *s.Windows[1].DurationSeconds)
	}
}

func TestNormalizePastResetIsZeroNotNegative(t *testing.T) {
	now := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	s := Snapshot{Windows: []Window{{UsedPercent: 10, ResetAt: &past}}}
	s.Normalize(now)
	if *s.Windows[0].ResetInSeconds != 0 {
		t.Fatalf("expected 0, got %v", *s.Windows[0].ResetInSeconds)
	}
}

func TestFailSetsFetchedAtAndBrand(t *testing.T) {
	s := Fail("p", "Provider", StateNoData, "no creds")
	if s.State != StateNoData || s.Error != "no creds" || s.BrandID != "p" {
		t.Fatalf("unexpected snapshot: %+v", s)
	}
	if s.FetchedAt.IsZero() {
		t.Fatal("expected FetchedAt to be set")
	}

	s2 := FailWithBrand("codex:work", "codex", "Codex · 工作", StateError, "bad")
	if s2.ID != "codex:work" || s2.BrandID != "codex" {
		t.Fatalf("unexpected brand snapshot: %+v", s2)
	}
}

func TestSnapshotMarshalOmitsRetryAfterAndIncludesNewFields(t *testing.T) {
	now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	until := now.Add(time.Minute)
	s := Snapshot{
		ID:         "cursor:abc:auto",
		BrandID:    "cursor",
		Name:       "Cursor",
		Account:    "a@b.com",
		State:      StateStale,
		Error:      "本地数据",
		DetailRows: []DetailRow{{Label: "额外用量", Value: "$1.20 / $10.00"}},
		FetchedAt:  now,
		RetryAfter: &until,
	}
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if strings.Contains(text, "RetryAfter") || strings.Contains(text, "retry_after") {
		t.Fatalf("RetryAfter must not be serialized: %s", text)
	}
	for _, want := range []string{`"brand_id":"cursor"`, `"account":"a@b.com"`, `"state":"stale"`, `"detail_rows"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("expected %s in %s", want, text)
		}
	}
}

func TestMaskCredential(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"abcd", "••••"},
		{"Bearer 12345678", "12…78"},
		{"sk-ant-oat01-abcdef123456", "sk-a…3456"},
	}
	for _, tc := range cases {
		if got := MaskCredential(tc.in); got != tc.want {
			t.Errorf("MaskCredential(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
