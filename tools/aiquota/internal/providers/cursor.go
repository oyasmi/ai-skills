package providers

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/oyasmi/ai-skills/tools/aiquota/internal/config"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/httpjson"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/quota"
)

const (
	cursorDefaultOrigin       = "https://cursor.com"
	cursorSafeStoragePrefix   = "cursor-safe-storage:v1:"
	cursorMaxTokenBytes       = 256 * 1024
	cursorPaidWeekSeconds     = 604800
	cursorPaidWeekTolerance   = 604800 * 1.02
	cursorDefaultRateCooldown = 60 * time.Second
)

// Cursor queries Cursor subscription usage from the local Cursor desktop
// client's SQLite state (`state.vscdb`) strictly read-only via the system
// `sqlite3` CLI (Route A: zero external Go dependencies, no Keychain access).
type Cursor struct {
	source     string
	mode       string
	client     *httpjson.Client
	origin     string
	homeDir    string
	getenv     func(string) string
	sqliteBin  string
	now        func() time.Time
	readDBFunc func(ctx context.Context, dbPath string) (string, quota.State, string)
}

func NewCursor(cfg config.Config) *Cursor {
	home, _ := os.UserHomeDir()
	src := strings.ToLower(strings.TrimSpace(cfg.CursorSource))
	if src == "" {
		src = "app"
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.CursorPlanMode))
	if mode == "" {
		mode = "auto"
	}
	c := &Cursor{
		source: src,
		mode:   mode,
		client: httpjson.NewWithOptions(cfg.Proxy, cfg.CursorUseProxy, 15*time.Second, httpjson.Options{
			CheckRedirect: httpjson.BlockCrossOriginRedirect("cursor.com"),
		}),
		origin:    cursorDefaultOrigin,
		homeDir:   home,
		getenv:    os.Getenv,
		sqliteBin: "sqlite3",
		now:       time.Now,
	}
	c.readDBFunc = c.readAccessTokenFromDB
	return c
}

func (p *Cursor) ID() string      { return "cursor" }
func (p *Cursor) BrandID() string { return "cursor" }
func (p *Cursor) Name() string    { return "Cursor" }

func (p *Cursor) CacheKey() string {
	return fmt.Sprintf("cursor:%s:%s", p.source, p.mode)
}

func (p *Cursor) Fetch(ctx context.Context) quota.Snapshot {
	if p.source == "manual" {
		return quota.Fail(p.ID(), p.Name(), quota.StateNoData, "Cursor 手动 Cookie 模式依赖桌面端钥匙链，CLI 仅支持本机 Cursor 登录态（请将 cursorSource 设为 app）")
	}

	dbPath := p.resolveDBPath()
	rawToken, state, msg := p.readDBFunc(ctx, dbPath)
	if state != "" {
		return quota.Fail(p.ID(), p.Name(), state, msg)
	}
	if strings.HasPrefix(rawToken, cursorSafeStoragePrefix) {
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "本机 Cursor 登录态已启用 Safe Storage 加密，CLI 不读取系统钥匙链，无法解密。")
	}

	canonicalID, jwtEmail, state, msg := inspectCursorJWT(rawToken, p.now())
	if state != "" {
		return quota.Fail(p.ID(), p.Name(), state, msg)
	}
	cookieHeader := fmt.Sprintf("WorkosCursorSessionToken=%s%%3A%%3A%s", canonicalID, rawToken)

	// 1. Primary calls: /api/usage-summary + /api/auth/me concurrently.
	var summaryRes, meRes httpjson.Result
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		sCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		summaryRes = p.doJSON(sCtx, "GET", "/api/usage-summary", cookieHeader, nil, false)
	}()
	go func() {
		defer wg.Done()
		mCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		meRes = p.doJSON(mCtx, "GET", "/api/auth/me", cookieHeader, nil, false)
	}()
	wg.Wait()

	// Evaluate /api/auth/me (identity confirmation).
	accountEmail := jwtEmail
	switch meRes.Kind {
	case httpjson.KindSuccess:
		if remoteID, ok := cursorCanonicalIDFromMe(meRes.Body); ok {
			if remoteID != canonicalID {
				return quota.Fail(p.ID(), p.Name(), quota.StateError, "Cursor 账号身份不一致，本轮结果已丢弃。")
			}
		}
		if e := cursorEmailFromMe(meRes.Body); e != "" {
			accountEmail = e
		}
	case httpjson.KindStatus:
		if meRes.StatusCode == 401 || meRes.StatusCode == 403 {
			return quota.Fail(p.ID(), p.Name(), quota.StateError, "Cursor 登录可能已过期，请重新登录后再试。")
		}
	}

	// Evaluate /api/usage-summary.
	switch summaryRes.Kind {
	case httpjson.KindSuccess:
	case httpjson.KindStatus:
		if summaryRes.StatusCode == 401 || summaryRes.StatusCode == 403 {
			return quota.Fail(p.ID(), p.Name(), quota.StateError, "Cursor 登录可能已过期，请重新登录后再试。")
		}
		if summaryRes.StatusCode == 429 {
			return p.rateLimitSnap(summaryRes.RetryAfter)
		}
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "网络暂不可用，请稍后重试。")
	case httpjson.KindNotJSON, httpjson.KindTooLarge:
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "Cursor 用量数据无法解析。")
	default:
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "网络暂不可用，请稍后重试。")
	}

	summaryObj, ok := summaryRes.Body.(map[string]any)
	if !ok {
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "Cursor 用量数据无法解析。")
	}
	signals := cursorSignalsFrom(summaryObj)

	// 2. Optional concurrent calls: sand + v2/usage-status.
	var sandObj map[string]any
	var billingObj map[string]any
	billingFailed := false
	needSand := p.shouldFetchSand(signals)
	needBilling := signals.unifiedPersonalBilling && p.mode != "legacy"

	var optWG sync.WaitGroup
	if needSand {
		optWG.Add(1)
		go func() {
			defer optWG.Done()
			sCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			res := p.doJSON(sCtx, "POST", "/api/dashboard/get-sand-usage-status", cookieHeader, []byte("{}"), true)
			if res.Kind == httpjson.KindSuccess {
				if m, ok := res.Body.(map[string]any); ok {
					sandObj = m
				}
			}
		}()
	}
	if needBilling {
		optWG.Add(1)
		go func() {
			defer optWG.Done()
			bCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			res := p.doJSON(bCtx, "GET", "/api/dashboard/v2/usage-status?scope=user", cookieHeader, nil, false)
			if res.Kind == httpjson.KindSuccess {
				if m, ok := res.Body.(map[string]any); ok {
					billingObj = m
					return
				}
			}
			billingFailed = true
		}()
	}
	optWG.Wait()

	// 3. Optional legacy /api/usage?user=<id> call.
	var requestsBody any
	unifiedPool, hasSandUnified := cursorSandIsUnified(sandObj)
	if p.shouldFetchRequests(signals, hasSandUnified && unifiedPool, canonicalID) {
		rCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		res := p.doJSON(rCtx, "GET", "/api/usage?user="+url.QueryEscape(canonicalID), cookieHeader, nil, false)
		cancel()
		if res.Kind == httpjson.KindSuccess {
			requestsBody = res.Body
		}
	}

	parsed := parseCursorUsage(cursorParseInput{
		mode:          p.mode,
		now:           p.now(),
		summary:       summaryObj,
		requests:      requestsBody,
		sand:          sandObj,
		billing:       billingObj,
		billingFailed: billingFailed,
	})
	account := firstNonEmpty(accountEmail, canonicalID)
	switch parsed.errKind {
	case "":
		return quota.Snapshot{
			ID:         p.ID(),
			BrandID:    p.BrandID(),
			Name:       p.Name(),
			Account:    account,
			Plan:       parsed.planName,
			State:      quota.StateOK,
			Source:     "cursor_app",
			Windows:    parsed.windows,
			DetailRows: parsed.detailRows,
			FetchedAt:  p.now(),
		}
	case "unrecognized":
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "无法识别 Cursor 套餐，请在设置中选择额度模式")
	case "mode_mismatch":
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "所选额度模式与账号不匹配")
	case "weekly_unavailable":
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "共享周额度暂不可用")
	case "no_quota":
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "当前额度模式没有可用额度")
	default:
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "Cursor 用量数据无法解析。")
	}
}

func (p *Cursor) rateLimitSnap(retryAfter *time.Time) quota.Snapshot {
	snap := quota.Fail(p.ID(), p.Name(), quota.StateError, "Cursor 请求过于频繁，请稍后再试。")
	if retryAfter != nil && retryAfter.After(p.now()) {
		snap.RetryAfter = retryAfter
	} else {
		t := p.now().Add(cursorDefaultRateCooldown)
		snap.RetryAfter = &t
	}
	return snap
}

func (p *Cursor) doJSON(ctx context.Context, method, pathAndQuery, cookie string, body []byte, includeOrigin bool) httpjson.Result {
	headers := map[string]string{
		"Accept":     "application/json",
		"Cookie":     cookie,
		"User-Agent": "aiquota",
	}
	if includeOrigin {
		headers["Origin"] = p.origin
		headers["Content-Type"] = "application/json"
	}
	return p.client.Fetch(ctx, method, p.origin+pathAndQuery, headers, body)
}

func (p *Cursor) shouldFetchSand(signals cursorSignals) bool {
	switch p.mode {
	case "legacy":
		return !signals.explicitNewMembership
	case "unified":
		return !signals.knownLegacyMembership
	default:
		return true
	}
}

func (p *Cursor) shouldFetchRequests(signals cursorSignals, unifiedPool bool, canonicalID string) bool {
	if canonicalID == "" || signals.explicitNewMembership || unifiedPool || p.mode == "unified" {
		return false
	}
	return p.mode == "legacy" || p.mode == "auto"
}

// --- Route A: Strict Read-Only SQLite via `sqlite3` CLI ---

func (p *Cursor) resolveDBPath() string {
	if p.getenv != nil {
		if override := strings.TrimSpace(p.getenv("CURSOR_STATE_DB")); override != "" {
			return override
		}
	}
	home := p.homeDir
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb")
	}
	return filepath.Join(home, ".config", "Cursor", "User", "globalStorage", "state.vscdb")
}

func (p *Cursor) readAccessTokenFromDB(ctx context.Context, dbPath string) (string, quota.State, string) {
	info, err := os.Stat(dbPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", quota.StateNoData, "未找到本机 Cursor 登录态（state.vscdb 不存在）"
		}
		if os.IsPermission(err) {
			return "", quota.StateError, "没有权限读取 Cursor 登录数据。"
		}
		return "", quota.StateError, "Cursor 本地数据库无法读取，请检查文件权限。"
	}
	if info.IsDir() {
		return "", quota.StateError, "Cursor 本地数据库路径无效。"
	}
	bin, err := exec.LookPath(p.sqliteBin)
	if err != nil {
		return "", quota.StateError, "读取本机 Cursor 登录态需要系统安装 sqlite3 命令行工具"
	}

	for attempt := 0; attempt < 2; attempt++ {
		sidecars := cursorSidecarState(dbPath)
		if sidecars == "inconsistent" {
			return "", quota.StateError, "Cursor 登录数据暂时无法读取，请稍后重试。"
		}
		immutable := sidecars == "absent"
		var beforeMod time.Time
		var beforeSize int64
		if immutable {
			st, err := os.Stat(dbPath)
			if err != nil {
				return "", quota.StateError, "Cursor 登录数据暂时无法读取，请稍后重试。"
			}
			beforeMod = st.ModTime()
			beforeSize = st.Size()
		}

		tok, state, msg := runSQLiteCursorQuery(ctx, bin, dbPath, immutable)
		if immutable {
			after, err := os.Stat(dbPath)
			if err != nil || after.Size() != beforeSize || !after.ModTime().Equal(beforeMod) || cursorSidecarState(dbPath) != "absent" {
				continue // DB changed concurrently under immutable read; retry once.
			}
		}
		return tok, state, msg
	}
	return "", quota.StateError, "Cursor 登录数据暂时无法读取，请稍后重试。"
}

func cursorSidecarState(dbPath string) string {
	walPath := dbPath + "-wal"
	shmPath := dbPath + "-shm"
	_, walErr := os.Stat(walPath)
	_, shmErr := os.Stat(shmPath)
	walExists := walErr == nil
	shmExists := shmErr == nil
	if !walExists && !shmExists {
		return "absent"
	}
	if walExists && shmExists && isFileReadable(walPath) && isFileReadable(shmPath) {
		return "ready"
	}
	return "inconsistent"
}

func isFileReadable(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	f.Close()
	return true
}

func runSQLiteCursorQuery(ctx context.Context, sqliteBin, dbPath string, immutable bool) (string, quota.State, string) {
	qCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	// Build strict read-only SQLite URI so sqlite3 never writes WAL/SHM or creates files.
	uri := "file:" + url.PathEscape(dbPath) + "?mode=ro"
	// url.PathEscape escapes '/', restore path separators for SQLite URI.
	uri = strings.ReplaceAll(uri, "%2F", "/")
	if immutable {
		uri += "&immutable=1"
	}

	const query = "SELECT typeof(value), hex(value) FROM ItemTable WHERE key='cursorAuth/accessToken' LIMIT 1;"
	cmd := exec.CommandContext(qCtx, sqliteBin, "-readonly", "-noheader", "-batch", "-cmd", ".timeout 1000", uri, query)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		errText := strings.ToLower(stderr.String())
		if strings.Contains(errText, "locked") || strings.Contains(errText, "busy") {
			return "", quota.StateError, "Cursor 登录数据正被占用，请稍后重试。"
		}
		if strings.Contains(errText, "no such table") {
			return "", quota.StateNoData, "未检测到本机 Cursor 登录态，请先在 Cursor 客户端登录。"
		}
		return "", quota.StateError, "Cursor 本地数据库无法读取（可能损坏或被占用），请重启 Cursor 后重试。"
	}

	line := strings.TrimSpace(stdout.String())
	if line == "" {
		return "", quota.StateNoData, "未检测到本机 Cursor 登录态，请先在 Cursor 客户端登录。"
	}
	parts := strings.SplitN(line, "|", 2)
	if len(parts) != 2 {
		return "", quota.StateError, "本机 Cursor 登录态无效。"
	}
	valType := strings.ToLower(strings.TrimSpace(parts[0]))
	hexVal := strings.TrimSpace(parts[1])
	if valType == "null" || hexVal == "" {
		return "", quota.StateNoData, "未检测到本机 Cursor 登录态，请先在 Cursor 客户端登录。"
	}
	if len(hexVal)/2 > cursorMaxTokenBytes {
		return "", quota.StateError, "本机 Cursor 登录态无效。"
	}
	rawBytes, err := hex.DecodeString(hexVal)
	if err != nil {
		return "", quota.StateError, "本机 Cursor 登录态无效。"
	}
	token := decodeCursorTokenBytes(rawBytes)
	token = strings.TrimSpace(token)
	if token == "" {
		return "", quota.StateNoData, "未检测到本机 Cursor 登录态，请先在 Cursor 客户端登录。"
	}
	return token, "", ""
}

func decodeCursorTokenBytes(b []byte) string {
	// Detect UTF-16LE (BOM or NUL-interleaved ASCII) matching CursorCredentialStore.
	if len(b) >= 2 && b[0] == 0xFF && b[1] == 0xFE {
		return decodeUTF16LE(b[2:])
	}
	if len(b) >= 4 && len(b)%2 == 0 && b[1] == 0 && b[3] == 0 {
		return decodeUTF16LE(b)
	}
	return string(b)
}

func decodeUTF16LE(b []byte) string {
	n := len(b) / 2
	u16 := make([]uint16, n)
	for i := 0; i < n; i++ {
		u16[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
	}
	return string(utf16.Decode(u16))
}

// --- JWT & Identity Inspection ---

func inspectCursorJWT(jwt string, now time.Time) (canonicalID, email string, state quota.State, msg string) {
	parts := strings.Split(jwt, ".")
	if len(parts) < 3 || parts[0] == "" || parts[1] == "" {
		return "", "", quota.StateError, "本机 Cursor 登录态无效。"
	}
	payload, ok := parseJWT(jwt)
	if !ok {
		return "", "", quota.StateError, "本机 Cursor 登录态无效。"
	}
	sub, ok := stringField(payload, "sub")
	if !ok {
		return "", "", quota.StateError, "本机 Cursor 登录态无效。"
	}
	cid, ok := cursorCanonicalID(sub)
	if !ok {
		return "", "", quota.StateError, "本机 Cursor 登录态无效。"
	}
	rawExp, hasExp := payload["exp"]
	if !hasExp {
		return "", "", quota.StateError, "本机 Cursor 登录态无效。"
	}
	if _, isBool := rawExp.(bool); isBool {
		return "", "", quota.StateError, "本机 Cursor 登录态无效。"
	}
	expFloat, ok := rawExp.(float64)
	if !ok || math.IsNaN(expFloat) || math.IsInf(expFloat, 0) {
		return "", "", quota.StateError, "本机 Cursor 登录态无效。"
	}
	expiresAt := time.Unix(int64(expFloat), 0)
	if expiresAt.Sub(now) <= 60*time.Second {
		return "", "", quota.StateError, "Cursor 登录已过期，请重新登录后再试。"
	}
	if rawEmail, ok := stringField(payload, "email"); ok {
		email = strings.ToLower(strings.TrimSpace(rawEmail))
	}
	return cid, email, "", ""
}

func cursorCanonicalID(subject string) (string, bool) {
	trimmed := strings.TrimSpace(subject)
	if trimmed == "" {
		return "", false
	}
	segs := strings.Split(trimmed, "|")
	last := ""
	for i := len(segs) - 1; i >= 0; i-- {
		if segs[i] != "" {
			last = segs[i]
			break
		}
	}
	if last == "" {
		return "", false
	}
	for _, r := range last {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-') {
			return "", false
		}
	}
	return last, true
}

func cursorCanonicalIDFromMe(body any) (string, bool) {
	m, ok := body.(map[string]any)
	if !ok {
		return "", false
	}
	sub, ok := stringField(m, "sub")
	if !ok {
		return "", false
	}
	return cursorCanonicalID(sub)
}

func cursorEmailFromMe(body any) string {
	m, ok := body.(map[string]any)
	if !ok {
		return ""
	}
	if e, ok := stringField(m, "email"); ok {
		if t := strings.TrimSpace(e); t != "" {
			return strings.ToLower(t)
		}
	}
	if n, ok := stringField(m, "name"); ok {
		return strings.TrimSpace(n)
	}
	return ""
}

// --- Cursor Usage Parser (port of CursorUsageParser.swift) ---

var cursorKnownLegacyMemberships = map[string]bool{
	"enterprise": true, "express": true, "free": true, "free_trial": true, "hobby": true,
	"pro": true, "pro_student": true, "pro_plus": true, "team": true, "ultra": true,
	"business": true, "teams": true,
}

var cursorPlanNames = map[string]string{
	"enterprise":  "Enterprise",
	"express":     "Start",
	"free":        "Free",
	"free_trial":  "Pro Trial",
	"hobby":       "Hobby",
	"pro":         "Pro",
	"pro_student": "Pro",
	"pro_plus":    "Pro+",
	"team":        "Team",
	"ultra":       "Ultra",
	"business":    "Business",
	"teams":       "Teams",
}

type cursorSignals struct {
	membership             string
	isUnlimited            bool
	explicitNewMembership  bool
	knownLegacyMembership  bool
	unifiedPersonalBilling bool
}

type cursorParseInput struct {
	mode          string // auto | legacy | unified
	now           time.Time
	summary       map[string]any
	requests      any
	sand          map[string]any
	billing       map[string]any
	billingFailed bool
}

type cursorParseOutput struct {
	planName   string
	windows    []quota.Window
	detailRows []quota.DetailRow
	errKind    string // "" on success; unrecognized | mode_mismatch | weekly_unavailable | no_quota | malformed
}

func cursorSignalsFrom(summary map[string]any) cursorSignals {
	var s cursorSignals
	if m, state := jsonStrictString(summary, "membershipType"); state == "valid" {
		if t := strings.TrimSpace(m); t != "" {
			s.membership = t
		}
	}
	key := strings.ToLower(s.membership)
	s.explicitNewMembership = strings.HasPrefix(key, "unified_")
	if key != "" && !s.explicitNewMembership && cursorKnownLegacyMemberships[key] {
		s.knownLegacyMembership = true
	}
	if lt, state := jsonStrictString(summary, "limitType"); state == "valid" {
		s.unifiedPersonalBilling = s.explicitNewMembership && strings.EqualFold(lt, "user")
	}
	if unlim, state := jsonStrictBool(summary, "isUnlimited"); state == "valid" && unlim {
		s.isUnlimited = true
	}
	return s
}

func cursorSandIsUnified(sand map[string]any) (bool, bool) {
	if sand == nil {
		return false, false
	}
	v, state := jsonStrictBool(sand, "isUnified")
	if state != "valid" {
		return false, false
	}
	return v, true
}

func parseCursorUsage(in cursorParseInput) cursorParseOutput {
	if in.summary == nil {
		return cursorParseOutput{errKind: "malformed"}
	}
	signals := cursorSignalsFrom(in.summary)
	sandUnifiedVal, hasSandUnified := cursorSandIsUnified(in.sand)
	newSignal := signals.explicitNewMembership || (hasSandUnified && sandUnifiedVal)
	oldSignal := signals.knownLegacyMembership || (hasSandUnified && !sandUnifiedVal)
	conflict := newSignal && oldSignal

	weekly := cursorWeeklyPool(in.sand, in.now)
	reqWin, reqBlocked := cursorRequestWindow(in.requests)
	monthlyWins, monthlyBlocked := cursorMonthlyWindows(in.summary)
	planName := cursorBeautifyPlan(signals.membership)
	resetAt, resetDur := cursorCycleReset(in.summary, in.now)

	stamp := func(w quota.Window) quota.Window {
		w.ResetAt = resetAt
		if resetDur > 0 {
			w = w.WithDuration(resetDur)
		}
		return w
	}

	family := ""
	switch in.mode {
	case "legacy":
		if newSignal {
			return cursorParseOutput{errKind: "mode_mismatch"}
		}
		if reqWin != nil && !reqBlocked {
			family = "requests"
		} else if len(monthlyWins) > 0 {
			family = "monthly"
		} else if signals.isUnlimited && !monthlyBlocked && !reqBlocked {
			family = "unlimited"
		} else {
			return cursorParseOutput{errKind: "no_quota"}
		}
	case "unified":
		if signals.knownLegacyMembership || (hasSandUnified && !sandUnifiedVal) {
			return cursorParseOutput{errKind: "mode_mismatch"}
		}
		if weekly != nil {
			family = "weekly"
		} else {
			return cursorParseOutput{errKind: "weekly_unavailable"}
		}
	default: // auto
		if conflict {
			return cursorParseOutput{errKind: "unrecognized"}
		}
		if newSignal {
			if weekly != nil {
				family = "weekly"
			} else {
				return cursorParseOutput{errKind: "weekly_unavailable"}
			}
		} else if reqWin != nil && !reqBlocked {
			family = "requests"
		} else if oldSignal && len(monthlyWins) > 0 {
			family = "monthly"
		} else if signals.isUnlimited && len(monthlyWins) == 0 && reqWin == nil && !reqBlocked && !monthlyBlocked {
			family = "unlimited"
		} else if oldSignal {
			return cursorParseOutput{errKind: "no_quota"}
		} else {
			return cursorParseOutput{errKind: "unrecognized"}
		}
	}

	switch family {
	case "requests":
		wins := []quota.Window{stamp(*reqWin)}
		wins = appendCursorGrokBot(wins, in.sand, in.now)
		return cursorParseOutput{
			planName:   planName,
			windows:    wins,
			detailRows: cursorLegacyExtraRows(in.summary),
		}
	case "monthly":
		wins := make([]quota.Window, len(monthlyWins))
		for i, w := range monthlyWins {
			wins[i] = stamp(w)
		}
		wins = appendCursorGrokBot(wins, in.sand, in.now)
		return cursorParseOutput{
			planName:   planName,
			windows:    wins,
			detailRows: cursorLegacyExtraRows(in.summary),
		}
	case "weekly":
		return cursorParseOutput{
			planName:   planName,
			windows:    []quota.Window{*weekly},
			detailRows: cursorBillingRows(signals, in.billing, in.billingFailed, in.now),
		}
	case "unlimited":
		rows := append([]quota.DetailRow{{Label: "额度", Value: "无固定上限"}}, cursorLegacyExtraRows(in.summary)...)
		wins := appendCursorGrokBot(nil, in.sand, in.now)
		return cursorParseOutput{
			planName:   planName,
			windows:    wins,
			detailRows: rows,
		}
	default:
		return cursorParseOutput{errKind: "unrecognized"}
	}
}

func cursorRequestWindow(body any) (*quota.Window, bool) {
	if body == nil {
		return nil, false
	}
	root, ok := body.(map[string]any)
	if !ok {
		return nil, true
	}
	rawModel, exists := root["gpt-4"]
	if !exists || rawModel == nil {
		return nil, false
	}
	obj, ok := rawModel.(map[string]any)
	if !ok {
		return nil, true
	}
	usedVal, usedState := jsonStrictNumber(obj, "numRequestsTotal")
	if usedState == "invalid" {
		return nil, true
	}
	if usedState == "missing" {
		usedVal, usedState = jsonStrictNumber(obj, "numRequests")
	}
	limitVal, limitState := jsonStrictNumber(obj, "maxRequestUsage")
	if usedState == "invalid" || limitState == "invalid" {
		return nil, true
	}
	if usedState == "valid" && limitState == "valid" && limitVal > 0 {
		pct := usedVal / limitVal * 100
		w := quota.NewWindow("requests", "请求额度", pct, nil)
		w.Detail = fmt.Sprintf("%s / %s 次", formatCursorCount(usedVal), formatCursorCount(limitVal))
		return &w, false
	}
	return nil, false
}

func cursorMonthlyWindows(summary map[string]any) ([]quota.Window, bool) {
	indiv, _ := summary["individualUsage"].(map[string]any)
	team, _ := summary["teamUsage"].(map[string]any)

	planState, planFields := readCursorMetricBlock(mapVal(indiv, "plan"))
	overallState, overallFields := readCursorMetricBlock(mapVal(indiv, "overall"))
	pooledState, pooledFields := readCursorMetricBlock(mapVal(team, "pooled"))

	switch planState {
	case "invalid":
		return nil, true
	case "missing", "disabled":
		if overallState == "ready" {
			if pct, state := cursorTotalPercent(overallFields); state == "percent" {
				return []quota.Window{quota.NewWindow("personal", "个人额度", pct, nil)}, false
			}
		}
		if overallState == "invalid" {
			return nil, true
		}
		if pooledState == "ready" {
			if pct, state := cursorTotalPercent(pooledFields); state == "percent" {
				return []quota.Window{quota.NewWindow("team_pool", "团队共享额度", pct, nil)}, false
			}
		}
		if pooledState == "invalid" {
			return nil, true
		}
		return nil, false
	case "ready":
		var wins []quota.Window
		blocked := false
		pct, state := cursorTotalPercent(planFields)
		switch state {
		case "percent":
			wins = append(wins, quota.NewWindow("plan", "套餐额度", pct, nil))
		case "blocked":
			blocked = true
		}
		if planFields.autoState == "valid" {
			wins = append(wins, quota.NewWindow("cursor_models", "Cursor 模型", planFields.autoPct, nil))
		}
		if planFields.apiState == "valid" {
			wins = append(wins, quota.NewWindow("third_party", "第三方模型", planFields.apiPct, nil))
		}
		if len(wins) == 0 && blocked {
			return nil, true
		}
		return wins, false
	}
	return nil, false
}

type cursorMetricFields struct {
	usedVal, limitVal     float64
	usedState, limitState string
	totalPct              float64
	totalState            string
	autoPct               float64
	autoState             string
	apiPct                float64
	apiState              string
}

func readCursorMetricBlock(v any) (string, cursorMetricFields) {
	if v == nil {
		return "missing", cursorMetricFields{}
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return "invalid", cursorMetricFields{}
	}
	enVal, enState := jsonStrictBool(obj, "enabled")
	if enState == "invalid" {
		return "invalid", cursorMetricFields{}
	}
	if enState == "valid" && !enVal {
		return "disabled", cursorMetricFields{}
	}
	var f cursorMetricFields
	f.usedVal, f.usedState = jsonStrictNumber(obj, "used")
	f.limitVal, f.limitState = jsonStrictNumber(obj, "limit")
	f.totalPct, f.totalState = jsonStrictNumber(obj, "totalPercentUsed")
	f.autoPct, f.autoState = jsonStrictNumber(obj, "autoPercentUsed")
	f.apiPct, f.apiState = jsonStrictNumber(obj, "apiPercentUsed")
	return "ready", f
}

func cursorTotalPercent(f cursorMetricFields) (float64, string) {
	switch f.totalState {
	case "valid":
		return f.totalPct, "percent"
	case "invalid":
		return 0, "blocked"
	default:
		if f.usedState == "valid" && f.limitState == "valid" && f.limitVal > 0 {
			return f.usedVal / f.limitVal * 100, "percent"
		}
		if f.usedState == "invalid" || f.limitState == "invalid" {
			return 0, "blocked"
		}
		return 0, "absent"
	}
}

func cursorWeeklyPool(sand map[string]any, now time.Time) *quota.Window {
	if sand == nil {
		return nil
	}
	pct, pState := jsonStrictNumber(sand, "usagePercent")
	if pState != "valid" {
		return nil
	}
	paid, hasPaid := cursorPaidAllowance(sand)
	if !hasPaid || !paid {
		return nil
	}
	rawReset, rState := jsonStrictString(sand, "nextResetTimestampUtc")
	if rState != "valid" {
		return nil
	}
	reset, ok := parseCursorISO8601(rawReset)
	if !ok {
		return nil
	}
	rem := reset.Sub(now).Seconds()
	if rem <= 0 || rem > cursorPaidWeekTolerance {
		return nil
	}
	w := quota.NewWindow("weekly", "共享周额度", pct, &reset).WithDuration(cursorPaidWeekSeconds)
	return &w
}

func appendCursorGrokBot(windows []quota.Window, sand map[string]any, now time.Time) []quota.Window {
	g := cursorGrokBotWindow(sand, now)
	if g == nil {
		return windows
	}
	return append(windows, *g)
}

func cursorGrokBotWindow(sand map[string]any, now time.Time) *quota.Window {
	if sand == nil {
		return nil
	}
	if isUnif, ok := cursorSandIsUnified(sand); ok && isUnif {
		return nil
	}
	pct, pState := jsonStrictNumber(sand, "usagePercent")
	if pState != "valid" {
		return nil
	}
	if paid, hasPaid := cursorPaidAllowance(sand); hasPaid && paid {
		rawReset, rState := jsonStrictString(sand, "nextResetTimestampUtc")
		if rState != "valid" {
			return nil
		}
		reset, ok := parseCursorISO8601(rawReset)
		if !ok {
			return nil
		}
		rem := reset.Sub(now).Seconds()
		if rem <= 0 || rem > cursorPaidWeekTolerance {
			return nil
		}
		w := quota.NewWindow("grok_bot", "Grok Bot", pct, &reset).WithDuration(cursorPaidWeekSeconds)
		return &w
	}
	rawTrial, tState := jsonStrictString(sand, "sandTrialExpiresAt")
	if tState != "valid" {
		return nil
	}
	exp, ok := parseCursorISO8601(rawTrial)
	if !ok || !exp.After(now) {
		return nil
	}
	w := quota.NewWindow("grok_bot", "Grok Bot", pct, nil)
	return &w
}

func cursorPaidAllowance(sand map[string]any) (bool, bool) {
	zero, state := jsonStrictBool(sand, "includedLimitZero")
	switch state {
	case "valid":
		return !zero, true
	case "invalid":
		return false, false
	default:
		nonZero, st2 := jsonStrictBool(sand, "hasNonZeroIncludedLimit")
		if st2 == "valid" {
			return nonZero, true
		}
		return false, false
	}
}

func cursorCycleReset(summary map[string]any, now time.Time) (*time.Time, int64) {
	rawEnd, eState := jsonStrictString(summary, "billingCycleEnd")
	if eState != "valid" {
		return nil, 0
	}
	end, ok := parseCursorISO8601(rawEnd)
	if !ok || !end.After(now) {
		return nil, 0
	}
	if rawStart, sState := jsonStrictString(summary, "billingCycleStart"); sState == "valid" {
		if start, ok := parseCursorISO8601(rawStart); ok {
			if start.After(end) {
				return nil, 0
			}
			if !start.After(now) {
				return &end, int64(end.Sub(start).Seconds())
			}
		}
	}
	return &end, 0
}

func cursorBeautifyPlan(membership string) string {
	if membership == "" {
		return ""
	}
	key := strings.ToLower(membership)
	key = strings.TrimPrefix(key, "unified_")
	if nice, ok := cursorPlanNames[key]; ok {
		return "Cursor " + nice
	}
	return "Cursor " + membership
}

func cursorLegacyExtraRows(summary map[string]any) []quota.DetailRow {
	indiv, _ := summary["individualUsage"].(map[string]any)
	team, _ := summary["teamUsage"].(map[string]any)
	row, state := cursorSpendRow(mapVal(indiv, "onDemand"), "额外用量")
	switch state {
	case "row":
		return []quota.DetailRow{row}
	case "blocked":
		return nil
	default:
		if tRow, tState := cursorSpendRow(mapVal(team, "onDemand"), "团队额外用量"); tState == "row" {
			return []quota.DetailRow{tRow}
		}
		return nil
	}
}

func cursorSpendRow(v any, label string) (quota.DetailRow, string) {
	if v == nil {
		return quota.DetailRow{}, "absent"
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return quota.DetailRow{}, "blocked"
	}
	enVal, enState := jsonStrictBool(obj, "enabled")
	if enState == "invalid" {
		return quota.DetailRow{}, "blocked"
	}
	if enState == "valid" && !enVal {
		return quota.DetailRow{}, "absent"
	}
	used, uState := jsonStrictNumber(obj, "used")
	switch uState {
	case "missing":
		return quota.DetailRow{}, "absent"
	case "invalid":
		return quota.DetailRow{}, "blocked"
	}
	lim, lState := jsonStrictNumber(obj, "limit")
	if lState == "invalid" {
		return quota.DetailRow{}, "blocked"
	}
	var capPtr *float64
	if lState == "valid" && lim > 0 {
		capPtr = &lim
	}
	return quota.DetailRow{Label: label, Value: cursorMoneyPair(used, capPtr)}, "row"
}

func cursorBillingRows(signals cursorSignals, billing map[string]any, failed bool, now time.Time) []quota.DetailRow {
	if !signals.unifiedPersonalBilling {
		return nil
	}
	unavail := []quota.DetailRow{{Label: "额外用量", Value: "暂不可用"}}
	if failed || billing == nil {
		return unavail
	}
	avail, aState := jsonStrictString(billing, "availability")
	if aState != "valid" || avail != "available" {
		return unavail
	}
	monthly, ok := billing["monthlyUsage"].(map[string]any)
	if !ok {
		return unavail
	}
	used, uState := jsonStrictNumber(monthly, "usedCents")
	if uState != "valid" {
		return unavail
	}
	lim, lState := jsonStrictNumber(monthly, "limitCents")
	if lState == "invalid" {
		return unavail
	}
	var capPtr *float64
	if lState == "valid" && lim > 0 {
		capPtr = &lim
	}
	startRaw, sState := jsonStrictString(monthly, "periodStart")
	resetRaw, rState := jsonStrictString(monthly, "resetsAt")
	if sState != "valid" || rState != "valid" {
		return unavail
	}
	start, ok1 := parseCursorISO8601(startRaw)
	reset, ok2 := parseCursorISO8601(resetRaw)
	if !ok1 || !ok2 || start.After(now) || !now.Before(reset) {
		return unavail
	}
	return []quota.DetailRow{{Label: "额外用量", Value: cursorMoneyPair(used, capPtr)}}
}

func cursorMoneyPair(usedCents float64, limitCents *float64) string {
	used := formatCursorCents(usedCents)
	if limitCents == nil {
		return used + " · 未提供上限"
	}
	return used + " / " + formatCursorCents(*limitCents)
}

func formatCursorCents(cents float64) string {
	v := int(math.Round(cents))
	return fmt.Sprintf("$%d.%02d", v/100, v%100)
}

func formatCursorCount(v float64) string {
	if math.Abs(math.Round(v)-v) < 1e-6 {
		return fmt.Sprintf("%d", int(math.Round(v)))
	}
	return fmt.Sprintf("%.2f", v)
}

func parseCursorISO8601(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// Strict JSON field helpers matching CursorUsageParser.swift (distinguishing
// missing vs invalid vs valid, never turning booleans or negatives into numbers).

func jsonStrictNumber(obj map[string]any, key string) (float64, string) {
	val, exists := obj[key]
	if !exists || val == nil {
		return 0, "missing"
	}
	n, ok := val.(float64)
	if !ok || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
		return 0, "invalid"
	}
	return n, "valid"
}

func jsonStrictBool(obj map[string]any, key string) (bool, string) {
	val, exists := obj[key]
	if !exists || val == nil {
		return false, "missing"
	}
	b, ok := val.(bool)
	if !ok {
		return false, "invalid"
	}
	return b, "valid"
}

func jsonStrictString(obj map[string]any, key string) (string, string) {
	val, exists := obj[key]
	if !exists || val == nil {
		return "", "missing"
	}
	s, ok := val.(string)
	if !ok {
		return "", "invalid"
	}
	return s, "valid"
}

func mapVal(m map[string]any, key string) any {
	if m == nil {
		return nil
	}
	return m[key]
}
