package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/oyasmi/ai-skills/tools/aiquota/internal/config"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/httpjson"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/jsonpath"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/quota"
)

const (
	agUnleashPath      = "/exa.language_server_pb.LanguageServerService/GetUnleashData"
	agQuotaSummaryPath = "/exa.language_server_pb.LanguageServerService/RetrieveUserQuotaSummary"
	agGetUserStatus    = "/exa.language_server_pb.LanguageServerService/GetUserStatus"

	agForceRefreshBody    = `{"forceRefresh":true}`
	agDefaultMetadataBody = `{"metadata":{"ideName":"antigravity","extensionName":"antigravity","ideVersion":"unknown","locale":"en"}}`
	agUnleashBody         = `{"context":{"properties":{"devMode":"false","extensionVersion":"unknown","hasAnthropicModelAccess":"true","ide":"antigravity","ideVersion":"unknown","installationId":"aiquota","language":"UNSPECIFIED","os":"linux","requestedModelId":"MODEL_UNSPECIFIED"}}}`

	agFiveHourSeconds int64 = 5 * 3600
	agWeeklySeconds   int64 = 7 * 86400
	agMaxDaemonBytes  int64 = 16 * 1024
	agMaxCLIBytes     int64 = 1 * 1024 * 1024
)

type agProcessKind string

const (
	agKindApp agProcessKind = "app"
	agKindIDE agProcessKind = "ide"
	agKindCLI agProcessKind = "cli"
)

type agProcessEntry struct {
	pid            int
	uid            uint32
	command        string
	executablePath string
}

type agDaemonInfo struct {
	pid        int
	httpsPort  int
	httpPort   int
	csrfToken  string
	appDataDir string
	modifiedAt time.Time
}

type agDetectedProcess struct {
	pid             int
	kind            agProcessKind
	csrfToken       string
	extensionPort   int
	extensionToken  string
	daemonHTTPSPort int
	daemonHTTPPort  int
	commandLine     string
	executablePath  string
}

type agEndpoint struct {
	scheme       string
	port         int
	csrfToken    string
	requiresCSRF bool
}

type agProcessInspector interface {
	currentUID() uint32
	listCandidateProcesses() []agProcessEntry
	listeningTCPPorts(pid int) []int
	listDaemonInfo(appDataDirs []string) []agDaemonInfo
}

type liveAGInspector struct {
	homeDir string
}

func (l liveAGInspector) currentUID() uint32 {
	return uint32(os.Getuid())
}

func (l liveAGInspector) listCandidateProcesses() []agProcessEntry {
	return liveListCandidateProcesses(l.currentUID())
}

func (l liveAGInspector) listeningTCPPorts(pid int) []int {
	return liveListeningTCPPorts(pid)
}

func (l liveAGInspector) listDaemonInfo(appDataDirs []string) []agDaemonInfo {
	home := l.homeDir
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return readAGDaemonInfos(home, appDataDirs, l.currentUID())
}

// Antigravity queries running local Antigravity / Gemini.app / IDE language
// servers over loopback Connect-RPC. Launching the `agy` CLI is strictly gated
// behind the explicit `antigravityAllowCLIExecution` opt-in, matching QuotaList.
type Antigravity struct {
	source            string
	allowCLIExecution bool
	proxy             config.Proxy
	useProxy          bool
	homeDir           string
	getenv            func(string) string
	inspector         agProcessInspector
	loopbackClient    *httpjson.Client
	runCLI            func(ctx context.Context, binary string, args []string, env []string, dir string, maxBytes int64) (string, string, int, error)
}

func NewAntigravity(cfg config.Config) *Antigravity {
	home, _ := os.UserHomeDir()
	src := strings.ToLower(strings.TrimSpace(cfg.AntigravitySource))
	if src == "" {
		src = "auto"
	}
	return &Antigravity{
		source:            src,
		allowCLIExecution: cfg.AntigravityAllowCLIExecution,
		proxy:             cfg.Proxy,
		useProxy:          cfg.AntigravityUseProxy,
		homeDir:           home,
		getenv:            os.Getenv,
		inspector:         liveAGInspector{homeDir: home},
		loopbackClient: httpjson.NewWithOptions(config.Proxy{}, false, 4*time.Second, httpjson.Options{
			LoopbackInsecureTLS: true,
			CheckRedirect:       httpjson.BlockAllRedirects,
		}),
		runCLI: execAGSubprocess,
	}
}

func (p *Antigravity) ID() string      { return "antigravity" }
func (p *Antigravity) BrandID() string { return "antigravity" }
func (p *Antigravity) Name() string    { return "Antigravity" }

func (p *Antigravity) CacheKey() string {
	return fmt.Sprintf("antigravity:%s:cli=%v", p.source, p.allowCLIExecution)
}

func (p *Antigravity) Fetch(ctx context.Context) quota.Snapshot {
	var localErr *agProbeError
	if p.source != "cli" {
		procs, discErr := p.discoverProcesses(false)
		if discErr != nil {
			localErr = discErr
		} else if len(procs) > 0 {
			parsed, err := p.probeLocalProcesses(ctx, procs)
			if err == nil {
				return p.successSnapshot(parsed)
			}
			localErr = err
			if err.kind == "rate_limited" {
				return p.rateLimitedSnapshot(err.retryAfter)
			}
			if err.kind == "ambiguous_accounts" || err.kind == "unauthorized" {
				return p.localFailureSnapshot(err)
			}
		}
	}

	if p.source != "app" && p.allowCLIExecution {
		parsed, cliErr := p.fetchViaCLI(ctx)
		if cliErr == nil {
			return p.successSnapshot(parsed)
		}
		if cliErr.kind == "rate_limited" {
			return p.rateLimitedSnapshot(cliErr.retryAfter)
		}
		if localErr != nil && localErr.kind == "summary_unavailable" {
			return p.localFailureSnapshot(localErr)
		}
		return p.cliFailureSnapshot(cliErr)
	}

	if p.source == "cli" {
		return quota.Fail(p.ID(), p.Name(), quota.StateNoData, "agy 命令查询默认关闭。请启动 Antigravity / Gemini 桌面端或 IDE，或在配置中显式开启 antigravityAllowCLIExecution。")
	}
	if localErr != nil {
		return p.localFailureSnapshot(localErr)
	}
	return quota.Fail(p.ID(), p.Name(), quota.StateNoData, "未检测到运行中的 Antigravity / Gemini 桌面端或 IDE，请先启动并登录客户端。")
}

func (p *Antigravity) successSnapshot(parsed agParsedUsage) quota.Snapshot {
	account := parsed.accountEmail
	if account == "" {
		account = "未确认账号"
	}
	source := parsed.sourceName
	if source == "" {
		source = "local_rpc"
	}
	return quota.Snapshot{
		ID:         p.ID(),
		BrandID:    p.BrandID(),
		Name:       p.Name(),
		Account:    account,
		Plan:       parsed.planName,
		State:      quota.StateOK,
		Source:     source,
		Windows:    parsed.windows,
		DetailRows: parsed.detailRows,
		FetchedAt:  time.Now(),
	}
}

func (p *Antigravity) rateLimitedSnapshot(until *time.Time) quota.Snapshot {
	snap := quota.Fail(p.ID(), p.Name(), quota.StateError, "Antigravity 请求过于频繁，正在遵守服务端冷却。")
	if until != nil && until.After(time.Now()) {
		snap.RetryAfter = until
	} else {
		t := time.Now().Add(120 * time.Second)
		snap.RetryAfter = &t
	}
	return snap
}

func (p *Antigravity) localFailureSnapshot(err *agProbeError) quota.Snapshot {
	switch err.kind {
	case "not_running":
		return quota.Fail(p.ID(), p.Name(), quota.StateNoData, "未检测到运行中的 Antigravity / Gemini 桌面端或 IDE，请先启动并登录客户端。")
	case "missing_csrf":
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "检测到本地服务但缺少 CSRF 令牌，请重启 Antigravity / Gemini 桌面端后重试。")
	case "no_ports":
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "Antigravity 正在启动，尚未暴露本地端口，请稍后重试。")
	case "unauthorized":
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "Antigravity 登录已过期，请重启桌面端或在终端运行 agy 登录。")
	case "ambiguous_accounts":
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "检测到多个不同或无法确认的本地账号，请仅保留要查询账号的客户端后重试。")
	case "rate_limited":
		return p.rateLimitedSnapshot(err.retryAfter)
	case "timed_out":
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "Antigravity 用量查询超时，请稍后重试。")
	case "no_buckets":
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "当前未返回可用的 Antigravity 额度窗口。")
	case "summary_unavailable":
		snap := quota.Fail(p.ID(), p.Name(), quota.StateError, "Antigravity 分组额度暂不可用，请检查客户端网络后重试。")
		snap.Account = err.accountEmail
		return snap
	default:
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "Antigravity 用量数据无法解析。")
	}
}

func (p *Antigravity) cliFailureSnapshot(err *agProbeError) quota.Snapshot {
	switch err.kind {
	case "binary_not_found":
		return quota.Fail(p.ID(), p.Name(), quota.StateNoData, "未检测到 agy 命令行工具。请安装 agy，或启动 Antigravity / Gemini 桌面端。")
	case "outdated_version":
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "当前 agy 版本过旧（需 1.1.11 及以上）才能导出用量 JSON。")
	case "auth_required":
		return quota.Fail(p.ID(), p.Name(), quota.StateNoData, "agy 尚未登录。请在终端运行 agy 完成登录，再刷新用量。")
	case "ineligible":
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "当前 Google 账号不满足 Antigravity 使用资格。")
	case "network_failed":
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "agy 查询失败：网络或代理连接异常，请检查网络与代理设置。")
	case "eligibility_network":
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "agy 账号资格校验网络请求失败，请检查网络与代理设置。")
	case "timed_out":
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "Antigravity 用量查询超时，请稍后重试。")
	case "launch_failed":
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "无法启动 agy 命令，请检查安装权限。")
	case "no_buckets":
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "当前未返回可用的 Antigravity 额度窗口。")
	default:
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "agy 用量命令执行失败，请稍后重试。")
	}
}

// --- Process & Daemon JSON Discovery ---

type agProbeError struct {
	kind         string
	retryAfter   *time.Time
	accountEmail string
}

func (e *agProbeError) Error() string { return e.kind }

var (
	reAGLangServer = regexp.MustCompile(`(^|[/\\])language(?:_|-)server(?:[_-][a-z0-9]+)*(?:\.exe)?(\s|$)`)
	reAGCLIPath    = regexp.MustCompile(`(^|[/\\])(antigravity-cli|antigravity_cli)([\s/\\]|$)`)
	reAGAgyBin     = regexp.MustCompile(`(^|[/\\])agy(\s|$)`)
)

func isAntigravityCandidateExe(execPath string) bool {
	lower := strings.ToLower(execPath)
	if strings.Contains(lower, "antigravity") {
		return true
	}
	base := filepath.Base(lower)
	base = strings.TrimSuffix(base, ".exe")
	if strings.HasPrefix(base, "language_server") || strings.HasPrefix(base, "language-server") {
		return true
	}
	switch base {
	case "agy", "antigravity-cli", "antigravity_cli", "node", "bun":
		return true
	}
	return false
}

func classifyAGCommandLine(command string) (agProcessKind, bool) {
	lower := strings.ToLower(command)
	if reAGLangServer.MatchString(lower) && isAGCommandLine(lower) {
		if isAGIDECommandLine(lower) {
			return agKindIDE, true
		}
		return agKindApp, true
	}
	if reAGCLIPath.MatchString(lower) || reAGAgyBin.MatchString(lower) {
		return agKindCLI, true
	}
	return "", false
}

func isAGCommandLine(lower string) bool {
	if strings.Contains(lower, "--app_data_dir") && strings.Contains(lower, "antigravity") {
		return true
	}
	for _, needle := range []string{
		"antigravity.app/", `antigravity.app\`,
		"/gemini.app/", `\gemini.app\`,
		"antigravity ide.app/", `antigravity ide.app\`,
		"/antigravity/", `\antigravity\`,
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isAGIDECommandLine(lower string) bool {
	for _, needle := range []string{
		"antigravity ide.app/",
		`antigravity ide.app\`,
		"--app_data_dir antigravity-ide",
		"--app_data_dir=antigravity-ide",
		"/extensions/antigravity/bin/language_server",
		`\extensions\antigravity\bin\language_server`,
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func extractAGFlag(flag, command string) string {
	pattern := regexp.QuoteMeta(flag) + `[=\s]+([^\s]+)`
	re := regexp.MustCompile(`(?i)` + pattern)
	m := re.FindStringSubmatch(command)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

func extractAGPort(flag, command string) int {
	raw := extractAGFlag(flag, command)
	if raw == "" {
		return 0
	}
	p, err := strconv.Atoi(raw)
	if err != nil || p < 1 || p > 65535 {
		return 0
	}
	return p
}

func sanitizeAGAppDataDir(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "." || trimmed == ".." ||
		strings.ContainsAny(trimmed, "/\\\x00") {
		return ""
	}
	return trimmed
}

func parseAGDaemonJSON(data []byte, appDataDir string, modTime time.Time) (agDaemonInfo, bool) {
	var raw struct {
		PID       int    `json:"pid"`
		HTTPSPort int    `json:"httpsPort"`
		HTTPPort  int    `json:"httpPort"`
		CSRFToken string `json:"csrfToken"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return agDaemonInfo{}, false
	}
	token := strings.TrimSpace(raw.CSRFToken)
	if raw.PID <= 0 || token == "" {
		return agDaemonInfo{}, false
	}
	if raw.HTTPSPort < 1 || raw.HTTPSPort > 65535 {
		raw.HTTPSPort = 0
	}
	if raw.HTTPPort < 1 || raw.HTTPPort > 65535 {
		raw.HTTPPort = 0
	}
	return agDaemonInfo{
		pid:        raw.PID,
		httpsPort:  raw.HTTPSPort,
		httpPort:   raw.HTTPPort,
		csrfToken:  token,
		appDataDir: appDataDir,
		modifiedAt: modTime,
	}, true
}

func readAGDaemonInfos(home string, appDataDirs []string, uid uint32) []agDaemonInfo {
	if home == "" {
		return nil
	}
	var out []agDaemonInfo
	seen := map[string]bool{}
	for _, rawDir := range appDataDirs {
		dirName := sanitizeAGAppDataDir(rawDir)
		if dirName == "" || seen[dirName] {
			continue
		}
		seen[dirName] = true
		daemonDir := filepath.Join(home, ".gemini", dirName, "daemon")
		entries, err := os.ReadDir(daemonDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || strings.HasPrefix(e.Name(), ".") || !strings.EqualFold(filepath.Ext(e.Name()), ".json") {
				continue
			}
			full := filepath.Join(daemonDir, e.Name())
			linfo, err := os.Lstat(full)
			if err != nil || !linfo.Mode().IsRegular() || linfo.Size() <= 0 || linfo.Size() > agMaxDaemonBytes {
				continue
			}
			if st, ok := linfo.Sys().(*syscall.Stat_t); ok && st.Uid != uid {
				continue
			}
			data, err := os.ReadFile(full)
			if err != nil || int64(len(data)) > agMaxDaemonBytes {
				continue
			}
			if info, ok := parseAGDaemonJSON(data, dirName, linfo.ModTime()); ok {
				out = append(out, info)
			}
		}
	}
	return out
}

func matchAGDaemonInfo(pid int, appDataDir string, daemons []agDaemonInfo) *agDaemonInfo {
	var samePID []agDaemonInfo
	for _, d := range daemons {
		if d.pid == pid {
			samePID = append(samePID, d)
		}
	}
	if len(samePID) == 0 {
		return nil
	}
	pool := samePID
	if appDataDir != "" {
		var exact []agDaemonInfo
		for _, d := range samePID {
			if strings.EqualFold(d.appDataDir, appDataDir) {
				exact = append(exact, d)
			}
		}
		if len(exact) > 0 {
			pool = exact
		}
	}
	best := pool[0]
	for _, d := range pool[1:] {
		if d.modifiedAt.After(best.modifiedAt) {
			best = d
		}
	}
	return &best
}

func (p *Antigravity) discoverProcesses(cliOnly bool) ([]agDetectedProcess, *agProbeError) {
	uid := p.inspector.currentUID()
	entries := p.inspector.listCandidateProcesses()
	appDirs := []string{"antigravity", "antigravity-ide"}
	for _, e := range entries {
		if d := sanitizeAGAppDataDir(extractAGFlag("--app_data_dir", e.command)); d != "" {
			appDirs = append(appDirs, d)
		}
	}
	daemons := p.inspector.listDaemonInfo(appDirs)

	sawTokenless := false
	var matched []agDetectedProcess
	for _, entry := range entries {
		if entry.uid != uid {
			continue
		}
		kind, ok := classifyAGCommandLine(entry.command)
		if !ok {
			continue
		}
		if cliOnly && kind != agKindCLI {
			continue
		}
		if !cliOnly && kind == agKindCLI {
			continue
		}
		daemonMatch := matchAGDaemonInfo(entry.pid, sanitizeAGAppDataDir(extractAGFlag("--app_data_dir", entry.command)), daemons)
		token := extractAGFlag("--csrf_token", entry.command)
		if token == "" && daemonMatch != nil {
			token = daemonMatch.csrfToken
		}
		if token == "" && kind != agKindCLI {
			sawTokenless = true
			continue
		}
		proc := agDetectedProcess{
			pid:            entry.pid,
			kind:           kind,
			csrfToken:      token,
			extensionPort:  extractAGPort("--extension_server_port", entry.command),
			extensionToken: extractAGFlag("--extension_server_csrf_token", entry.command),
			commandLine:    entry.command,
			executablePath: entry.executablePath,
		}
		if daemonMatch != nil {
			proc.daemonHTTPSPort = daemonMatch.httpsPort
			proc.daemonHTTPPort = daemonMatch.httpPort
		}
		matched = append(matched, proc)
	}
	if len(matched) > 0 {
		return matched, nil
	}
	if sawTokenless {
		return nil, &agProbeError{kind: "missing_csrf"}
	}
	return nil, &agProbeError{kind: "not_running"}
}

func buildAGEndpoints(proc agDetectedProcess, listeningPorts []int) []agEndpoint {
	var endpoints []agEndpoint
	seen := map[string]bool{}
	add := func(ep agEndpoint) {
		k := fmt.Sprintf("%s:%d:%s", ep.scheme, ep.port, ep.csrfToken)
		if !seen[k] {
			seen[k] = true
			endpoints = append(endpoints, ep)
		}
	}
	if proc.daemonHTTPSPort > 0 {
		add(agEndpoint{scheme: "https", port: proc.daemonHTTPSPort, csrfToken: proc.csrfToken, requiresCSRF: proc.kind != agKindCLI})
	}
	if proc.daemonHTTPPort > 0 {
		add(agEndpoint{scheme: "http", port: proc.daemonHTTPPort, csrfToken: proc.csrfToken, requiresCSRF: proc.kind != agKindCLI})
	}
	for _, port := range listeningPorts {
		if port == proc.daemonHTTPPort {
			continue
		}
		add(agEndpoint{scheme: "https", port: port, csrfToken: proc.csrfToken, requiresCSRF: proc.kind != agKindCLI})
	}
	if proc.extensionPort > 0 {
		if proc.extensionToken != "" {
			add(agEndpoint{scheme: "http", port: proc.extensionPort, csrfToken: proc.extensionToken, requiresCSRF: true})
		}
		if proc.csrfToken != "" && proc.extensionToken != proc.csrfToken {
			add(agEndpoint{scheme: "http", port: proc.extensionPort, csrfToken: proc.csrfToken, requiresCSRF: true})
		}
	}
	return endpoints
}

// --- Local Loopback RPC Probe ---

func (p *Antigravity) probeLocalProcesses(ctx context.Context, procs []agDetectedProcess) (agParsedUsage, *agProbeError) {
	probeCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	var snapshots []agParsedUsage
	var observedAccounts []string
	sawUnknownAccount := false
	var lastErr *agProbeError

	for _, proc := range procs {
		ports := p.inspector.listeningTCPPorts(proc.pid)
		endpoints := buildAGEndpoints(proc, ports)
		if len(endpoints) == 0 {
			if lastErr == nil {
				lastErr = &agProbeError{kind: "no_ports"}
			}
			continue
		}
		usage, err := p.probeSingleProcess(probeCtx, proc, endpoints)
		if err != nil {
			if err.kind == "rate_limited" {
				return agParsedUsage{}, err
			}
			if err.kind == "summary_unavailable" {
				if err.accountEmail != "" {
					observedAccounts = append(observedAccounts, err.accountEmail)
				} else {
					sawUnknownAccount = true
				}
			}
			lastErr = preferAGError(lastErr, err)
			continue
		}
		if proc.kind == agKindIDE {
			usage.sourceName = "local_ide_rpc"
		} else {
			usage.sourceName = "local_app_rpc"
		}
		snapshots = append(snapshots, usage)
		if usage.accountEmail != "" {
			observedAccounts = append(observedAccounts, usage.accountEmail)
		} else {
			sawUnknownAccount = true
		}
	}

	uniq := map[string]bool{}
	for _, a := range observedAccounts {
		uniq[a] = true
	}
	totalObserved := len(observedAccounts)
	if sawUnknownAccount {
		totalObserved++
	}
	if len(uniq) > 1 || (totalObserved > 1 && sawUnknownAccount) {
		return agParsedUsage{}, &agProbeError{kind: "ambiguous_accounts"}
	}
	if len(snapshots) > 0 {
		best := snapshots[0]
		for _, s := range snapshots[1:] {
			if s.richnessScore > best.richnessScore {
				best = s
			}
		}
		return best, nil
	}
	if lastErr != nil {
		return agParsedUsage{}, lastErr
	}
	return agParsedUsage{}, &agProbeError{kind: "not_running"}
}

func preferAGError(prev, cur *agProbeError) *agProbeError {
	if prev == nil {
		return cur
	}
	if prev.kind == "unauthorized" {
		return prev
	}
	if cur.kind == "unauthorized" {
		return cur
	}
	if prev.kind == "no_ports" && cur.kind == "not_running" {
		return prev
	}
	return cur
}

func (p *Antigravity) probeSingleProcess(ctx context.Context, proc agDetectedProcess, candidates []agEndpoint) (agParsedUsage, *agProbeError) {
	ordered, err := p.resolveWorkingEndpoint(ctx, candidates)
	if err != nil {
		return agParsedUsage{}, err
	}

	var summary *agParsedUsage
	var sumErr *agProbeError
	for _, ep := range ordered {
		res := p.sendLoopback(ctx, ep, agQuotaSummaryPath, []byte(agForceRefreshBody), 2500*time.Millisecond)
		switch res.Kind {
		case httpjson.KindSuccess:
			parsed, pErr := parseAGQuotaSummary(res.Data)
			if pErr == nil {
				summary = &parsed
				sumErr = nil
				break
			}
			sumErr = pErr
		case httpjson.KindStatus:
			if res.StatusCode == 429 {
				return agParsedUsage{}, &agProbeError{kind: "rate_limited", retryAfter: res.RetryAfter}
			}
			if res.StatusCode == 401 || res.StatusCode == 403 {
				return agParsedUsage{}, &agProbeError{kind: "unauthorized"}
			}
			if sumErr == nil {
				sumErr = &agProbeError{kind: "transport"}
			}
		case httpjson.KindTooLarge:
			sumErr = &agProbeError{kind: "malformed"}
		default:
			if errors.Is(res.Err, context.DeadlineExceeded) {
				sumErr = &agProbeError{kind: "timed_out"}
			} else if sumErr == nil {
				sumErr = &agProbeError{kind: "transport"}
			}
		}
		if summary != nil {
			break
		}
	}

	// Identity-only GetUserStatus: never substitutes per-model report for grouped quotas.
	var email, plan string
	for _, ep := range ordered {
		res := p.sendLoopback(ctx, ep, agGetUserStatus, []byte(agDefaultMetadataBody), 1200*time.Millisecond)
		if res.Kind == httpjson.KindStatus {
			if res.StatusCode == 429 {
				return agParsedUsage{}, &agProbeError{kind: "rate_limited", retryAfter: res.RetryAfter}
			}
			if summary == nil && (res.StatusCode == 401 || res.StatusCode == 403) {
				return agParsedUsage{}, &agProbeError{kind: "unauthorized"}
			}
			continue
		}
		if res.Kind == httpjson.KindSuccess {
			if e, pl, ok := parseAGUserStatusIdentity(res.Data); ok {
				email, plan = e, pl
				break
			}
		}
	}

	if summary == nil {
		if sumErr != nil && (sumErr.kind == "no_buckets" || sumErr.kind == "timed_out") {
			return agParsedUsage{}, sumErr
		}
		return agParsedUsage{}, &agProbeError{kind: "summary_unavailable", accountEmail: email}
	}
	if email != "" {
		summary.accountEmail = email
		summary.richnessScore += 2
	}
	if plan != "" {
		summary.planName = plan
		summary.richnessScore++
	}
	return *summary, nil
}

func (p *Antigravity) resolveWorkingEndpoint(ctx context.Context, candidates []agEndpoint) ([]agEndpoint, *agProbeError) {
	for i, ep := range candidates {
		res := p.sendLoopback(ctx, ep, agUnleashPath, []byte(agUnleashBody), 1500*time.Millisecond)
		if res.Kind == httpjson.KindStatus && res.StatusCode == 429 {
			return nil, &agProbeError{kind: "rate_limited", retryAfter: res.RetryAfter}
		}
		if res.Kind == httpjson.KindSuccess || res.Kind == httpjson.KindStatus {
			ordered := make([]agEndpoint, 0, len(candidates))
			ordered = append(ordered, ep)
			for j, c := range candidates {
				if j != i {
					ordered = append(ordered, c)
				}
			}
			return ordered, nil
		}
	}
	return candidates, nil
}

func (p *Antigravity) sendLoopback(ctx context.Context, ep agEndpoint, path string, body []byte, timeout time.Duration) httpjson.RawResult {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	urlStr := fmt.Sprintf("%s://127.0.0.1:%d%s", ep.scheme, ep.port, path)
	headers := map[string]string{
		"Content-Type":             "application/json",
		"Connect-Protocol-Version": "1",
	}
	if ep.requiresCSRF {
		headers["X-Codeium-Csrf-Token"] = ep.csrfToken
	}
	return p.loopbackClient.FetchRaw(reqCtx, "POST", urlStr, headers, body)
}

// --- Structured Quota Summary & CLI Report Parsing ---

type agParsedUsage struct {
	windows       []quota.Window
	detailRows    []quota.DetailRow
	accountEmail  string
	planName      string
	richnessScore int
	sourceName    string
}

func parseAGQuotaSummary(data []byte) (agParsedUsage, *agProbeError) {
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		return agParsedUsage{}, &agProbeError{kind: "malformed"}
	}
	if !agWireCodeOK(root["code"]) {
		return agParsedUsage{}, &agProbeError{kind: "malformed"}
	}
	groups := extractAGGroups(root)
	return buildAGFromGroups(groups)
}

func parseAGCLIUsageReport(data []byte) (agParsedUsage, *agProbeError) {
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		return agParsedUsage{}, &agProbeError{kind: "malformed"}
	}
	status, _ := stringField(root, "status")
	if !strings.EqualFold(strings.TrimSpace(status), "SUCCESS") {
		return agParsedUsage{}, &agProbeError{kind: "malformed"}
	}
	cmd, ok := root["command"].(map[string]any)
	if !ok {
		return agParsedUsage{}, &agProbeError{kind: "malformed"}
	}
	name, _ := stringField(cmd, "name")
	if !strings.EqualFold(strings.TrimSpace(name), "usage") {
		return agParsedUsage{}, &agProbeError{kind: "malformed"}
	}
	dataObj, ok := cmd["data"].(map[string]any)
	if !ok {
		return agParsedUsage{}, &agProbeError{kind: "malformed"}
	}
	groups, _ := dataObj["groups"].([]any)
	return buildAGFromGroups(groups)
}

func parseAGUserStatusIdentity(data []byte) (string, string, bool) {
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		return "", "", false
	}
	if !agWireCodeOK(root["code"]) {
		return "", "", false
	}
	us, ok := firstMap(root, "userStatus", "user_status")
	if !ok {
		return "", "", false
	}
	email := ""
	if s, ok := stringField(us, "email"); ok {
		email = strings.ToLower(strings.TrimSpace(s))
	}
	rawPlan := ""
	if ut, ok := firstMap(us, "userTier", "user_tier"); ok {
		if s, ok := stringField(ut, "name"); ok {
			rawPlan = strings.TrimSpace(s)
		}
	}
	if rawPlan == "" {
		if ps, ok := firstMap(us, "planStatus", "plan_status"); ok {
			if pi, ok := firstMap(ps, "planInfo", "plan_info"); ok {
				for _, key := range []string{"planDisplayName", "plan_display_name", "displayName", "display_name", "productName", "product_name", "planName", "plan_name", "planShortName", "plan_short_name"} {
					if s, ok := stringField(pi, key); ok {
						rawPlan = strings.TrimSpace(s)
						break
					}
				}
			}
		}
	}
	return email, normalizeAGPlanName(rawPlan), true
}

func normalizeAGPlanName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	switch strings.ToLower(trimmed) {
	case "free", "free-tier":
		return "Free"
	case "pro", "google ai pro", "gemini advanced":
		return "Google AI Pro"
	case "ultra", "google ai ultra":
		return "Google AI Ultra"
	case "paid", "standard-tier":
		return "Paid"
	default:
		return trimmed
	}
}

func agWireCodeOK(v any) bool {
	if v == nil {
		return true
	}
	switch c := v.(type) {
	case float64:
		return c == 0
	case string:
		l := strings.ToLower(strings.TrimSpace(c))
		return l == "" || l == "ok" || l == "success" || l == "0"
	default:
		return false
	}
}

func extractAGGroups(root map[string]any) []any {
	for _, wrapper := range []string{"response", "summary"} {
		if m, ok := root[wrapper].(map[string]any); ok {
			if g, ok := m["groups"].([]any); ok {
				return g
			}
		}
	}
	if g, ok := root["groups"].([]any); ok {
		return g
	}
	return nil
}

type agLane struct {
	rank   int
	window quota.Window
}

func buildAGFromGroups(groups []any) (agParsedUsage, *agProbeError) {
	if len(groups) == 0 {
		return agParsedUsage{}, &agProbeError{kind: "no_buckets"}
	}
	var lanes []agLane
	var detailRows []quota.DetailRow
	seenLabels := map[string]bool{}
	orderCounter := 0
	totalBuckets := 0

	for _, gRaw := range groups {
		g, ok := gRaw.(map[string]any)
		if !ok {
			continue
		}
		groupID := strings.TrimSpace(firstString(g, "id"))
		groupTitle := strings.TrimSpace(firstString(g, "displayName", "display_name", "name", "groupName", "group_name", "title"))
		if groupID == "" && groupTitle == "" {
			continue
		}
		familyKind, familyCustom := classifyAGFamily(groupID, groupTitle)
		buckets, _ := g["buckets"].([]any)
		totalBuckets += len(buckets)

		for _, bRaw := range buckets {
			b, ok := bRaw.(map[string]any)
			if !ok {
				continue
			}
			if disabled, ok := b["disabled"].(bool); ok && disabled {
				continue
			}
			bucketID := strings.TrimSpace(firstString(b, "bucketId", "bucket_id", "id"))
			bucketTitle := strings.TrimSpace(firstString(b, "displayName", "display_name", "name", "title"))
			explicitWin := strings.TrimSpace(firstString(b, "window"))
			if bucketID == "" && bucketTitle == "" && explicitWin == "" {
				continue
			}

			cadenceKind, cadenceCustom := classifyAGCadence(explicitWin, bucketID, bucketTitle)
			label := agWindowLabel(familyKind, familyCustom, cadenceKind, cadenceCustom)
			winKey := agWindowKey(familyKind, familyCustom, cadenceKind, cadenceCustom)

			var resetAt *time.Time
			if rs := strings.TrimSpace(firstString(b, "resetTime", "reset_time")); rs != "" {
				if t, ok := jsonpath.Date(rs); ok {
					resetAt = &t
				}
			}

			if rem, ok := extractAGRemainingFraction(b); ok {
				if seenLabels[label] {
					return agParsedUsage{}, &agProbeError{kind: "malformed"}
				}
				seenLabels[label] = true
				if rem < 0 {
					rem = 0
				} else if rem > 1 {
					rem = 1
				}
				w := quota.NewWindow(winKey, label, (1-rem)*100, resetAt)
				if cadenceKind == "5h" {
					w = w.WithDuration(agFiveHourSeconds)
				} else if cadenceKind == "7d" {
					w = w.WithDuration(agWeeklySeconds)
				}
				rank := agCanonicalRank(familyKind, cadenceKind, orderCounter)
				orderCounter++
				lanes = append(lanes, agLane{rank: rank, window: w})
			} else if resetAt != nil {
				detailRows = append(detailRows, quota.DetailRow{
					Label: label,
					Value: "重置 " + resetAt.Local().Format("2006-01-02 15:04 -07:00"),
				})
			}
		}
	}

	if len(lanes) == 0 && len(detailRows) == 0 {
		return agParsedUsage{}, &agProbeError{kind: "no_buckets"}
	}
	sort.Slice(lanes, func(i, j int) bool { return lanes[i].rank < lanes[j].rank })
	windows := make([]quota.Window, len(lanes))
	for i, l := range lanes {
		windows[i] = l.window
	}
	windows = promoteMostConstrainedWindow(windows)

	richness := 1000 + len(groups)*10 + totalBuckets + len(lanes)*20
	return agParsedUsage{
		windows:       windows,
		detailRows:    detailRows,
		richnessScore: richness,
	}, nil
}

func extractAGRemainingFraction(b map[string]any) (float64, bool) {
	for _, k := range []string{"remainingFraction", "remaining_fraction"} {
		if _, isBool := b[k].(bool); isBool {
			continue
		}
		if n, ok := jsonpath.Number(b[k]); ok {
			return n, true
		}
	}
	if remObj, ok := b["remaining"].(map[string]any); ok {
		for _, k := range []string{"remainingFraction", "remaining_fraction"} {
			if n, ok := jsonpath.Number(remObj[k]); ok {
				return n, true
			}
		}
		if c, ok := stringField(remObj, "case"); ok && (c == "remainingFraction" || c == "remaining_fraction") {
			if n, ok := jsonpath.Number(remObj["value"]); ok {
				return n, true
			}
		}
	}
	return 0, false
}

func classifyAGFamily(id, title string) (string, string) {
	display := title
	if display == "" {
		display = id
	}
	lid := strings.ToLower(id)
	ltitle := strings.ToLower(display)
	if lid == "gemini" || (lid == "" && (ltitle == "gemini" || ltitle == "gemini models")) {
		return "gemini", ""
	}
	if lid == "third-party" || lid == "3p" || (lid == "" && (ltitle == "claude/gpt" || ltitle == "claude and gpt")) {
		return "claude_gpt", ""
	}
	return "custom", display
}

var (
	agSessionAliases = map[string]bool{
		"session": true, "5h": true, "5-hour": true, "five hour": true,
		"five-hour": true, "five-hourly": true, "fivehourly": true,
	}
	agWeeklyAliases = map[string]bool{
		"weekly": true, "week": true, "7d": true, "7-day": true,
	}
)

func classifyAGCadence(explicitWin, id, title string) (string, string) {
	sources := []string{id, title}
	if explicitWin != "" {
		sources = []string{explicitWin}
	}
	cands := map[string]bool{}
	for _, s := range sources {
		norm := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), "_", "-")
		if norm == "" {
			continue
		}
		variants := []string{norm}
		if strings.HasSuffix(norm, " limit") {
			variants = append(variants, strings.TrimSuffix(norm, " limit"))
		}
		for _, v := range variants {
			cands[v] = true
			for a := range agSessionAliases {
				if strings.HasSuffix(v, "-"+a) {
					cands[a] = true
				}
			}
			for a := range agWeeklyAliases {
				if strings.HasSuffix(v, "-"+a) {
					cands[a] = true
				}
			}
		}
	}
	for c := range cands {
		if agSessionAliases[c] {
			return "5h", ""
		}
	}
	for c := range cands {
		if agWeeklyAliases[c] {
			return "7d", ""
		}
	}
	fb := firstNonEmpty(title, id, explicitWin)
	return "custom", fb
}

func agWindowLabel(familyKind, familyCustom, cadenceKind, cadenceCustom string) string {
	switch familyKind {
	case "gemini":
		switch cadenceKind {
		case "5h":
			return "Gemini 5小时"
		case "7d":
			return "Gemini 一周"
		default:
			return "Gemini · " + cadenceCustom
		}
	case "claude_gpt":
		switch cadenceKind {
		case "5h":
			return "Claude/GPT 5小时"
		case "7d":
			return "Claude/GPT 一周"
		default:
			return "Claude/GPT · " + cadenceCustom
		}
	default:
		switch cadenceKind {
		case "5h":
			return familyCustom + " 5小时"
		case "7d":
			return familyCustom + " 一周"
		default:
			return familyCustom + " · " + cadenceCustom
		}
	}
}

func agWindowKey(familyKind, familyCustom, cadenceKind, cadenceCustom string) string {
	fam := familyKind
	if fam == "custom" {
		fam = strings.ToLower(familyCustom)
	}
	cad := cadenceKind
	if cad == "custom" {
		cad = strings.ToLower(cadenceCustom)
	}
	return strings.NewReplacer(" ", "_", "/", "_", ":", "_").Replace("ag_" + fam + "_" + cad)
}

func agCanonicalRank(familyKind, cadenceKind string, fallbackIdx int) int {
	base := 200 + fallbackIdx*10
	switch familyKind {
	case "gemini":
		base = 0
	case "claude_gpt":
		base = 100
	}
	offset := 2 + fallbackIdx
	switch cadenceKind {
	case "5h":
		offset = 0
	case "7d":
		offset = 1
	}
	return base + offset
}

func promoteMostConstrainedWindow(windows []quota.Window) []quota.Window {
	if len(windows) <= 1 {
		return windows
	}
	bestIdx := 0
	for i := 1; i < len(windows); i++ {
		if windows[i].UsedPercent > windows[bestIdx].UsedPercent {
			bestIdx = i
		}
	}
	if bestIdx == 0 || windows[bestIdx].UsedPercent <= 0 {
		return windows
	}
	out := make([]quota.Window, 0, len(windows))
	out = append(out, windows[bestIdx])
	out = append(out, windows[:bestIdx]...)
	out = append(out, windows[bestIdx+1:]...)
	return out
}

// --- Opt-in Experimental `agy` CLI Runner ---

var (
	reAGVersion = regexp.MustCompile(`\b([0-9]+)\.([0-9]+)\.([0-9]+)\b`)
	reAG429     = regexp.MustCompile(`\b429\b`)
)

func (p *Antigravity) fetchViaCLI(ctx context.Context) (agParsedUsage, *agProbeError) {
	bin := resolveAGYBinary(p.homeDir, p.getenv)
	if bin == "" {
		return agParsedUsage{}, &agProbeError{kind: "binary_not_found"}
	}

	tmpDir, err := os.MkdirTemp("", "aiquota-agy-*")
	if err != nil {
		return agParsedUsage{}, &agProbeError{kind: "launch_failed"}
	}
	defer os.RemoveAll(tmpDir)
	_ = os.Chmod(tmpDir, 0o700)

	stubDir := filepath.Join(tmpDir, "bin")
	_ = os.MkdirAll(stubDir, 0o700)
	for _, name := range []string{"open", "xdg-open"} {
		_ = os.WriteFile(filepath.Join(stubDir, name), []byte("#!/bin/sh\nexit 127\n"), 0o700)
	}

	env := buildAGCLIEnv(p.proxy, p.useProxy, stubDir, p.getenv)

	// 1. Version check (require >= 1.1.11).
	vCtx, vCancel := context.WithTimeout(ctx, 2*time.Second)
	vOut, vErrOut, vCode, vErr := p.runCLI(vCtx, bin, []string{"--version"}, env, tmpDir, 64*1024)
	vCancel()
	if vErr != nil {
		return agParsedUsage{}, classifyAGSubprocessErr(vErr, vCode, vErrOut)
	}
	if vCode != 0 {
		return agParsedUsage{}, classifyAGStderr(vErrOut)
	}
	maj, min, pat, ok := parseAGYVersion(vOut)
	if !ok || !agVersionAtLeast(maj, min, pat, 1, 1, 11) {
		return agParsedUsage{}, &agProbeError{kind: "outdated_version"}
	}

	// 2. Run `agy -p /usage --output-format json --print-timeout <secs>s`.
	uCtx, uCancel := context.WithTimeout(ctx, 15*time.Second)
	defer uCancel()
	timeoutSecs := 14
	if dl, hasDL := uCtx.Deadline(); hasDL {
		if rem := int(time.Until(dl).Seconds()); rem > 1 && rem < timeoutSecs {
			timeoutSecs = rem
		}
	}
	stdout, stderr, code, runErr := p.runCLI(uCtx, bin, []string{
		"-p", "/usage", "--output-format", "json",
		"--print-timeout", fmt.Sprintf("%ds", timeoutSecs),
	}, env, tmpDir, agMaxCLIBytes)
	if runErr != nil {
		return agParsedUsage{}, classifyAGSubprocessErr(runErr, code, stderr)
	}
	if code != 0 {
		return agParsedUsage{}, classifyAGStderr(stderr)
	}
	parsed, parseErr := parseAGCLIUsageReport([]byte(stdout))
	if parseErr != nil {
		return agParsedUsage{}, parseErr
	}
	parsed.sourceName = "agy_cli"
	return parsed, nil
}

func resolveAGYBinary(home string, getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if override := strings.TrimSpace(getenv("ANTIGRAVITY_CLI_PATH")); override != "" {
		if isExecutableFile(override) {
			return filepath.Clean(override)
		}
		return ""
	}
	var dirs []string
	if rawPath := getenv("PATH"); rawPath != "" {
		dirs = append(dirs, filepath.SplitList(rawPath)...)
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	dirs = append(dirs, filepath.Join(home, ".local", "bin"), "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin")
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, "agy")
		if isExecutableFile(cand) {
			return filepath.Clean(cand)
		}
	}
	return ""
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}

func buildAGCLIEnv(proxy config.Proxy, useProxy bool, stubDir string, getenv func(string) string) []string {
	if getenv == nil {
		getenv = os.Getenv
	}
	strip := map[string]bool{
		"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true,
		"http_proxy": true, "https_proxy": true, "all_proxy": true, "no_proxy": true,
		"BROWSER": true,
	}
	envMap := map[string]string{}
	for _, kv := range os.Environ() {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		k, v := kv[:idx], kv[idx+1:]
		if strip[k] {
			continue
		}
		envMap[k] = v
	}
	curPath := getenv("PATH")
	if curPath == "" {
		curPath = "/usr/bin:/bin"
	}
	envMap["PATH"] = stubDir + string(os.PathListSeparator) + curPath
	envMap["BROWSER"] = "/usr/bin/false"
	envMap["AGY_CLI_DISABLE_AUTO_UPDATE"] = "true"
	if useProxy {
		for k, v := range proxy.SubprocessEnv(true) {
			envMap[k] = v
		}
	}
	out := make([]string, 0, len(envMap))
	for k, v := range envMap {
		out = append(out, k+"="+v)
	}
	return out
}

func execAGSubprocess(ctx context.Context, binary string, args []string, env []string, dir string, maxBytes int64) (string, string, int, error) {
	cmd := exec.Command(binary, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", "", -1, err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return "", "", -1, err
	}
	if err := cmd.Start(); err != nil {
		return "", "", -1, err
	}

	killGroup := func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			time.AfterFunc(300*time.Millisecond, func() {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			})
		}
	}

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			killGroup()
		case <-done:
		}
	}()

	var outBuf, errBuf bytes.Buffer
	outDone := make(chan error, 1)
	errDone := make(chan error, 1)
	go func() {
		_, e := io.Copy(&outBuf, io.LimitReader(stdoutPipe, maxBytes+1))
		outDone <- e
	}()
	go func() {
		_, e := io.Copy(&errBuf, io.LimitReader(stderrPipe, maxBytes+1))
		errDone <- e
	}()

	<-outDone
	<-errDone
	waitErr := cmd.Wait()
	close(done)
	// Clean up any lingering children in our own process group.
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}

	if ctx.Err() != nil {
		return "", "", -1, context.DeadlineExceeded
	}
	if int64(outBuf.Len()+errBuf.Len()) > maxBytes {
		return "", "", -1, errors.New("output_too_large")
	}
	code := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			return "", "", -1, waitErr
		}
	}
	return outBuf.String(), errBuf.String(), code, nil
}

func parseAGYVersion(stdout string) (int, int, int, bool) {
	firstLine := strings.TrimSpace(strings.SplitN(stdout, "\n", 2)[0])
	m := reAGVersion.FindStringSubmatch(firstLine)
	if len(m) < 4 {
		return 0, 0, 0, false
	}
	a, _ := strconv.Atoi(m[1])
	b, _ := strconv.Atoi(m[2])
	c, _ := strconv.Atoi(m[3])
	return a, b, c, true
}

func agVersionAtLeast(a, b, c, minA, minB, minC int) bool {
	if a != minA {
		return a > minA
	}
	if b != minB {
		return b > minB
	}
	return c >= minC
}

func classifyAGSubprocessErr(err error, code int, stderr string) *agProbeError {
	if errors.Is(err, context.DeadlineExceeded) {
		return &agProbeError{kind: "timed_out"}
	}
	if err.Error() == "output_too_large" {
		return &agProbeError{kind: "malformed"}
	}
	if code != 0 && stderr != "" {
		return classifyAGStderr(stderr)
	}
	return &agProbeError{kind: "launch_failed"}
}

func classifyAGStderr(stderr string) *agProbeError {
	lower := strings.ToLower(stderr)
	if strings.Contains(lower, "rate limit") || strings.Contains(lower, "too many requests") || reAG429.MatchString(lower) {
		return &agProbeError{kind: "rate_limited"}
	}
	for _, m := range []string{
		"not logged in", "not signed in", "unauthenticated", "authentication required",
		"login required", "please log in", "please sign in", "sign in with google",
		"open the following url",
	} {
		if strings.Contains(lower, m) {
			return &agProbeError{kind: "auth_required"}
		}
	}
	elig := false
	for _, m := range []string{"eligibility check failed", "not eligible", "does not support google tos", "unsupported country", "unsupported region"} {
		if strings.Contains(lower, m) {
			elig = true
			break
		}
	}
	netFail := false
	for _, m := range []string{"econnreset", "econnrefused", "enotfound", "timed out", "timeout", "deadline exceeded", "no such host", "dns", "connection refused", "connection reset", "unreachable", "proxy", "certificate", "tls", "ssl"} {
		if strings.Contains(lower, m) {
			netFail = true
			break
		}
	}
	if elig {
		if netFail {
			return &agProbeError{kind: "eligibility_network"}
		}
		return &agProbeError{kind: "ineligible"}
	}
	if netFail {
		return &agProbeError{kind: "network_failed"}
	}
	return &agProbeError{kind: "command_failed"}
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := stringField(m, k); ok {
			return s
		}
	}
	return ""
}

func firstMap(m map[string]any, keys ...string) (map[string]any, bool) {
	for _, k := range keys {
		if sub, ok := m[k].(map[string]any); ok {
			return sub, true
		}
	}
	return nil, false
}
