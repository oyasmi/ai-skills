package providers

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oyasmi/ai-skills/tools/aiquota/internal/config"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/httpjson"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/quota"
)

func TestCursorManualSourceDoesNotTouchKeychain(t *testing.T) {
	cfg := config.Default()
	cfg.CursorEnabled = true
	cfg.CursorSource = "manual"
	p := NewCursor(cfg)
	snap := p.Fetch(context.Background())
	if snap.State != quota.StateNoData || !strings.Contains(snap.Error, "钥匙链") {
		t.Fatalf("expected manual cookie no_data hint, got %+v", snap)
	}
}

func TestCursorSafeStorageCiphertextRejected(t *testing.T) {
	cfg := config.Default()
	cfg.CursorEnabled = true
	p := NewCursor(cfg)
	p.readDBFunc = func(context.Context, string) (string, quota.State, string) {
		return "cursor-safe-storage:v1:djEwAAAAAAAAAAAAAAAAAAAAAA==", "", ""
	}
	snap := p.Fetch(context.Background())
	if snap.State != quota.StateError || !strings.Contains(snap.Error, "Safe Storage") {
		t.Fatalf("expected Safe Storage rejection, got %+v", snap)
	}
}

func TestCursorJWTInspection(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	validJWT := makeFakeJWT(map[string]any{
		"sub":   "auth0|user_ABC-123",
		"exp":   float64(now.Add(2 * time.Hour).Unix()),
		"email": "Dev@Cursor.com",
	})
	cid, email, st, msg := inspectCursorJWT(validJWT, now)
	if st != "" || cid != "user_ABC-123" || email != "dev@cursor.com" {
		t.Fatalf("unexpected jwt parse: cid=%q email=%q st=%v msg=%q", cid, email, st, msg)
	}

	expiredJWT := makeFakeJWT(map[string]any{
		"sub": "auth0|user_1",
		"exp": float64(now.Add(30 * time.Second).Unix()), // inside 60s safety margin
	})
	_, _, st2, _ := inspectCursorJWT(expiredJWT, now)
	if st2 != quota.StateError {
		t.Fatalf("expected expired token error, got %v", st2)
	}
}

func TestCursorFetchLegacyWithGrokBotAndExtraSpend(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	jwt := makeFakeJWT(map[string]any{
		"sub":   "google-oauth2|user_42",
		"exp":   float64(now.Add(2 * time.Hour).Unix()),
		"email": "u@example.com",
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Cookie"), "WorkosCursorSessionToken=user_42%3A%3A") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/auth/me":
			w.Write([]byte(`{"sub":"google-oauth2|user_42","email":"u@example.com"}`))
		case "/api/usage-summary":
			w.Write([]byte(`{
				"membershipType":"pro",
				"billingCycleStart":"2026-11-15T00:00:00Z",
				"billingCycleEnd":"2026-12-15T00:00:00Z",
				"individualUsage":{
					"plan":{"enabled":true,"totalPercentUsed":0.36,"autoPercentUsed":12.5,"apiPercentUsed":4.0},
					"onDemand":{"enabled":true,"used":320,"limit":1000}
				}
			}`))
		case "/api/dashboard/get-sand-usage-status":
			w.Write([]byte(`{
				"isUnified":false,
				"usagePercent":22.5,
				"includedLimitZero":false,
				"nextResetTimestampUtc":"2026-12-08T00:00:00Z"
			}`))
		case "/api/usage":
			w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.CursorEnabled = true
	p := NewCursor(cfg)
	p.origin = srv.URL
	p.client = httpjson.New(config.Proxy{}, false, 5*time.Second)
	p.now = func() time.Time { return now }
	p.readDBFunc = func(context.Context, string) (string, quota.State, string) {
		return jwt, "", ""
	}

	snap := p.Fetch(context.Background())
	if snap.State != quota.StateOK {
		t.Fatalf("expected OK snapshot, got %+v", snap)
	}
	if snap.Plan != "Cursor Pro" || snap.Account != "u@example.com" {
		t.Fatalf("unexpected plan/account: %q / %q", snap.Plan, snap.Account)
	}
	// Plan + Cursor Models + Third-party + Grok Bot = 4 windows.
	if len(snap.Windows) != 4 {
		t.Fatalf("expected 4 windows, got %+v", snap.Windows)
	}
	// 0.36% must stay 0.36, NOT 36%!
	if snap.Windows[0].Label != "套餐额度" || snap.Windows[0].UsedPercent != 0.36 {
		t.Fatalf("expected plan window 0.36%%, got %+v", snap.Windows[0])
	}
	if snap.Windows[3].Label != "Grok Bot" || snap.Windows[3].UsedPercent != 22.5 {
		t.Fatalf("expected Grok Bot window, got %+v", snap.Windows[3])
	}
	if len(snap.DetailRows) != 1 || snap.DetailRows[0].Label != "额外用量" || snap.DetailRows[0].Value != "$3.20 / $10.00" {
		t.Fatalf("unexpected detail rows: %+v", snap.DetailRows)
	}
}

func TestCursorParseUnifiedWeeklyAndBilling(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	out := parseCursorUsage(cursorParseInput{
		mode: "auto",
		now:  now,
		summary: map[string]any{
			"membershipType": "unified_pro",
			"limitType":      "user",
		},
		sand: map[string]any{
			"isUnified":             true,
			"usagePercent":          48.0,
			"includedLimitZero":     false,
			"nextResetTimestampUtc": "2026-12-08T12:00:00Z",
		},
		billing: map[string]any{
			"availability": "available",
			"monthlyUsage": map[string]any{
				"usedCents":   float64(500),
				"limitCents":  float64(2000),
				"periodStart": "2026-12-01T00:00:00Z",
				"resetsAt":    "2027-01-01T00:00:00Z",
			},
		},
	})
	if out.errKind != "" {
		t.Fatalf("unexpected errKind: %q", out.errKind)
	}
	if out.planName != "Cursor Pro" {
		t.Fatalf("unexpected planName: %q", out.planName)
	}
	if len(out.windows) != 1 || out.windows[0].Label != "共享周额度" || out.windows[0].UsedPercent != 48 {
		t.Fatalf("unexpected weekly windows: %+v", out.windows)
	}
	if len(out.detailRows) != 1 || out.detailRows[0].Value != "$5.00 / $20.00" {
		t.Fatalf("unexpected unified billing detailRows: %+v", out.detailRows)
	}

	// Conflicting mode mismatch check: unified mode against known legacy membership.
	mismatch := parseCursorUsage(cursorParseInput{
		mode:    "unified",
		now:     now,
		summary: map[string]any{"membershipType": "pro"},
	})
	if mismatch.errKind != "mode_mismatch" {
		t.Fatalf("expected mode_mismatch, got %q", mismatch.errKind)
	}
}

func TestDecodeCursorTokenBytesUTF16LE(t *testing.T) {
	// UTF-16LE with BOM for "abc"
	raw := []byte{0xFF, 0xFE, 'a', 0, 'b', 0, 'c', 0}
	if got := decodeCursorTokenBytes(raw); got != "abc" {
		t.Fatalf("got %q, want abc", got)
	}
}

func TestCursorSQLiteReadOnlyURIAndSidecars(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.vscdb")
	_ = os.WriteFile(dbPath, []byte("placeholder"), 0o600)

	argsFile := filepath.Join(dir, "args.txt")
	wantHex := strings.ToUpper(hex.EncodeToString([]byte("tok.payload.sig")))
	fakeSQLite := filepath.Join(dir, "sqlite3")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argsFile + "\nprintf 'text|%s\\n' '" + wantHex + "'\n"
	if err := os.WriteFile(fakeSQLite, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.CursorEnabled = true
	p := NewCursor(cfg)
	p.sqliteBin = fakeSQLite

	// Without WAL/SHM, must pass mode=ro&immutable=1.
	tok, st, msg := p.readAccessTokenFromDB(context.Background(), dbPath)
	if st != "" || tok != "tok.payload.sig" {
		t.Fatalf("expected token from immutable read, got tok=%q st=%v msg=%q", tok, st, msg)
	}
	argsData, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(argsData), "mode=ro&immutable=1") {
		t.Fatalf("expected immutable=1 URI when no sidecars exist, got args:\n%s", string(argsData))
	}

	// With only -wal present (inconsistent sidecars), must refuse safely.
	_ = os.WriteFile(dbPath+"-wal", []byte("w"), 0o600)
	_, st2, _ := p.readAccessTokenFromDB(context.Background(), dbPath)
	if st2 != quota.StateError {
		t.Fatalf("expected inconsistent sidecars error, got %v", st2)
	}

	// With both -wal and -shm present, must pass mode=ro WITHOUT immutable=1.
	_ = os.WriteFile(dbPath+"-shm", []byte("s"), 0o600)
	tok3, st3, msg3 := p.readAccessTokenFromDB(context.Background(), dbPath)
	if st3 != "" || tok3 != "tok.payload.sig" {
		t.Fatalf("expected token with ready sidecars, got tok=%q st=%v msg=%q", tok3, st3, msg3)
	}
	argsData2, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(argsData2), "mode=ro") || strings.Contains(string(argsData2), "immutable=1") {
		t.Fatalf("expected mode=ro without immutable=1 when WAL+SHM exist, got args:\n%s", string(argsData2))
	}
}
