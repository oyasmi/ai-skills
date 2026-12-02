package providers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/oyasmi/ai-skills/tools/aiquota/internal/config"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/quota"
)

type stubAGInspector struct {
	uid     uint32
	procs   []agProcessEntry
	ports   map[int][]int
	daemons []agDaemonInfo
}

func (s stubAGInspector) currentUID() uint32                       { return s.uid }
func (s stubAGInspector) listCandidateProcesses() []agProcessEntry { return s.procs }
func (s stubAGInspector) listeningTCPPorts(pid int) []int          { return s.ports[pid] }
func (s stubAGInspector) listDaemonInfo([]string) []agDaemonInfo   { return s.daemons }

func TestAntigravityCLIOptInRedline(t *testing.T) {
	cfg := config.Default()
	cfg.AntigravityEnabled = true
	cfg.AntigravitySource = "cli"
	cfg.AntigravityAllowCLIExecution = false

	p := NewAntigravity(cfg)
	called := false
	p.runCLI = func(context.Context, string, []string, []string, string, int64) (string, string, int, error) {
		called = true
		return "", "", 0, nil
	}

	snap := p.Fetch(context.Background())
	if called {
		t.Fatal("agy CLI must NOT be executed when antigravityAllowCLIExecution is false")
	}
	if snap.State != quota.StateNoData || !strings.Contains(snap.Error, "默认关闭") {
		t.Fatalf("expected experimental-disabled message, got %+v", snap)
	}
}

func TestAntigravityLocalProbeDaemonJSONAndSummary(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Codeium-Csrf-Token") != "tok-from-daemon" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case agUnleashPath:
			w.Write([]byte(`{}`))
		case agQuotaSummaryPath:
			w.Write([]byte(`{"groups":[
				{"id":"gemini","displayName":"Gemini","buckets":[
					{"id":"gemini-5h","window":"5h","remainingFraction":0.6,"resetTime":"2099-01-01T05:00:00Z"},
					{"id":"gemini-week","window":"weekly","remainingFraction":0.1,"resetTime":"2099-01-07T00:00:00Z"}
				]},
				{"id":"third-party","displayName":"Claude/GPT","buckets":[
					{"id":"3p-5h","window":"5h","resetTime":"2099-01-01T05:00:00Z"}
				]}
			]}`))
		case agGetUserStatus:
			w.Write([]byte(`{"userStatus":{"email":"User@Example.com","userTier":{"name":"google ai pro"}}}`))
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())

	cfg := config.Default()
	cfg.AntigravityEnabled = true
	p := NewAntigravity(cfg)
	p.inspector = stubAGInspector{
		uid: 1000,
		procs: []agProcessEntry{
			{
				pid:     4242,
				uid:     1000,
				command: "/Applications/Gemini.app/Contents/MacOS/language_server_macos --app_data_dir antigravity",
			},
		},
		daemons: []agDaemonInfo{
			{pid: 4242, httpsPort: port, csrfToken: "tok-from-daemon", appDataDir: "antigravity"},
		},
	}

	snap := p.Fetch(context.Background())
	if snap.State != quota.StateOK {
		t.Fatalf("expected OK snapshot, got %+v", snap)
	}
	if snap.Account != "user@example.com" || snap.Plan != "Google AI Pro" {
		t.Fatalf("unexpected account/plan: %q / %q", snap.Account, snap.Plan)
	}
	if len(snap.Windows) != 2 {
		t.Fatalf("expected 2 percentage windows, got %+v", snap.Windows)
	}
	// Most constrained (90% weekly) promoted to primary windows[0].
	if snap.Windows[0].Label != "Gemini 一周" || snap.Windows[0].UsedPercent != 90 {
		t.Fatalf("expected most constrained window first, got %+v", snap.Windows[0])
	}
	if snap.Windows[1].Label != "Gemini 5小时" || snap.Windows[1].UsedPercent != 40 {
		t.Fatalf("unexpected second window: %+v", snap.Windows[1])
	}
	if len(snap.DetailRows) != 1 || snap.DetailRows[0].Label != "Claude/GPT 5小时" {
		t.Fatalf("expected reset-only bucket in detail_rows, got %+v", snap.DetailRows)
	}
}

func TestAntigravityAmbiguousAccountsRejected(t *testing.T) {
	makeSrv := func(email string) *httptest.Server {
		return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case agUnleashPath:
				w.Write([]byte(`{}`))
			case agQuotaSummaryPath:
				w.Write([]byte(`{"groups":[{"id":"gemini","buckets":[{"id":"g5h","window":"5h","remainingFraction":0.5}]}]}`))
			case agGetUserStatus:
				w.Write([]byte(fmt.Sprintf(`{"userStatus":{"email":%q}}`, email)))
			}
		}))
	}
	s1 := makeSrv("a@example.com")
	defer s1.Close()
	s2 := makeSrv("b@example.com")
	defer s2.Close()

	u1, _ := url.Parse(s1.URL)
	p1, _ := strconv.Atoi(u1.Port())
	u2, _ := url.Parse(s2.URL)
	p2, _ := strconv.Atoi(u2.Port())

	cfg := config.Default()
	cfg.AntigravityEnabled = true
	p := NewAntigravity(cfg)
	p.inspector = stubAGInspector{
		uid: 1000,
		procs: []agProcessEntry{
			{pid: 1, uid: 1000, command: "/opt/antigravity/language_server --csrf_token t1 --app_data_dir antigravity"},
			{pid: 2, uid: 1000, command: "/opt/antigravity/language_server --csrf_token t2 --app_data_dir antigravity-ide"},
		},
		daemons: []agDaemonInfo{
			{pid: 1, httpsPort: p1, csrfToken: "t1", appDataDir: "antigravity"},
			{pid: 2, httpsPort: p2, csrfToken: "t2", appDataDir: "antigravity-ide"},
		},
	}

	snap := p.Fetch(context.Background())
	if snap.State != quota.StateError || !strings.Contains(snap.Error, "多个不同") {
		t.Fatalf("expected ambiguous accounts error, got %+v", snap)
	}
}

func TestAntigravityOptInCLISuccessAndVersionGate(t *testing.T) {
	binDir := t.TempDir()
	fakeAgy := filepath.Join(binDir, "agy")
	_ = os.WriteFile(fakeAgy, []byte("#!/bin/sh\n"), 0o755)

	cfg := config.Default()
	cfg.AntigravityEnabled = true
	cfg.AntigravitySource = "cli"
	cfg.AntigravityAllowCLIExecution = true

	p := NewAntigravity(cfg)
	p.getenv = func(k string) string {
		if k == "ANTIGRAVITY_CLI_PATH" {
			return fakeAgy
		}
		return ""
	}
	p.runCLI = func(_ context.Context, _ string, args []string, _ []string, _ string, _ int64) (string, string, int, error) {
		if len(args) > 0 && args[0] == "--version" {
			return "agy 1.2.3\n", "", 0, nil
		}
		return `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"id":"gemini","buckets":[{"id":"b1","window":"5h","remaining_fraction":0.75}]}]}}}`, "", 0, nil
	}

	snap := p.Fetch(context.Background())
	if snap.State != quota.StateOK || snap.Source != "agy_cli" || len(snap.Windows) != 1 || snap.Windows[0].UsedPercent != 25 {
		t.Fatalf("unexpected agy CLI snapshot: %+v", snap)
	}

	// Outdated version must fail before invoking `/usage`.
	p.runCLI = func(_ context.Context, _ string, args []string, _ []string, _ string, _ int64) (string, string, int, error) {
		if len(args) > 0 && args[0] == "--version" {
			return "agy 1.1.10\n", "", 0, nil
		}
		t.Fatal("must not call /usage when agy < 1.1.11")
		return "", "", 1, nil
	}
	oldSnap := p.Fetch(context.Background())
	if oldSnap.State != quota.StateError || !strings.Contains(oldSnap.Error, "1.1.11") {
		t.Fatalf("expected outdated version error, got %+v", oldSnap)
	}
}
