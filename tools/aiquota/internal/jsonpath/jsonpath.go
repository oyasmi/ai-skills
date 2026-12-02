// Package jsonpath pokes at arbitrary decoded JSON (map[string]any /
// []any / scalars): dotted keypath lookup, loose numeric/date coercion, and
// the heuristic field detection used by the custom-provider auto-detect path.
// It mirrors QuotaList's JSONUtil.swift so the two tools agree on what a
// config's keypaths and auto-detect mean.
package jsonpath

import (
	"math"
	"strconv"
	"strings"
	"time"
)

// Value resolves a keypath like "a.b[0].c" against decoded JSON.
func Value(path string, root any) any {
	cur := root
	for _, tok := range tokens(path) {
		if idx, err := strconv.Atoi(tok); err == nil {
			arr, ok := cur.([]any)
			if !ok || idx < 0 || idx >= len(arr) {
				return nil
			}
			cur = arr[idx]
			continue
		}
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur, ok = m[tok]
		if !ok {
			return nil
		}
	}
	return cur
}

func tokens(path string) []string {
	path = strings.ReplaceAll(path, "[", ".")
	path = strings.ReplaceAll(path, "]", "")
	parts := strings.Split(path, ".")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Number coerces a decoded JSON value (float64 from encoding/json, or a
// numeric-looking string with optional "%") to a finite float64.
func Number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case string:
		s := strings.Trim(strings.TrimSpace(n), "% ")
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

// Date parses an ISO-8601 string or a unix epoch (seconds or milliseconds).
func Date(v any) (time.Time, bool) {
	if v == nil {
		return time.Time{}, false
	}
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return time.Time{}, false
		}
		return epoch(n), true
	case int64:
		return epoch(float64(n)), true
	case string:
		s := strings.TrimSpace(n)
		if s == "" {
			return time.Time{}, false
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return epoch(f), true
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
			if t, err := time.Parse(layout, s); err == nil {
				return t, true
			}
		}
		return time.Time{}, false
	default:
		return time.Time{}, false
	}
}

func epoch(raw float64) time.Time {
	if raw > 2_000_000_000 {
		return time.UnixMilli(int64(raw))
	}
	return time.Unix(int64(raw), 0)
}

// Detected is a best-effort guess of a usage percentage and reset time from an
// unknown JSON shape.
type Detected struct {
	UsedPercent float64
	ResetAt     *time.Time
}

const (
	maxDetectionDepth = 32
	maxDetectionNodes = 10_000
)

type detectAcc struct {
	hasBest bool
	best    struct {
		score int
		value float64
	}
	reset   *time.Time
	visited int
}

// DetectUsage performs a single-pass bounded traversal of `root` and scores
// each 0–100 numeric leaf by how much its key looks like a usage field.
// Returns false when nothing plausible is found.
func DetectUsage(root any) (Detected, bool) {
	var acc detectAcc
	visitDetect(root, "", 0, &acc)
	if !acc.hasBest {
		return Detected{}, false
	}
	return Detected{UsedPercent: acc.best.value, ResetAt: acc.reset}, true
}

func visitDetect(v any, prefix string, depth int, acc *detectAcc) {
	if depth > maxDetectionDepth || acc.visited >= maxDetectionNodes {
		return
	}
	acc.visited++

	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if acc.visited >= maxDetectionNodes {
				break
			}
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			visitDetect(val, p, depth+1, acc)
		}
		return
	case []any:
		for i, val := range t {
			if acc.visited >= maxDetectionNodes {
				break
			}
			visitDetect(val, prefix+"["+strconv.Itoa(i)+"]", depth+1, acc)
		}
		return
	}

	key := strings.ToLower(prefix)
	if acc.reset == nil && strings.Contains(key, "reset") {
		if t, ok := Date(v); ok {
			acc.reset = &t
		}
	}
	if n, ok := Number(v); ok && n >= 0 && n <= 100 {
		score := 0
		if containsAny(key, "percent", "usage", "used") {
			score += 3
		}
		if containsAny(key, "5h", "session", "primary") {
			score += 4
		}
		if containsAny(key, "rate", "limit", "quota") {
			score += 2
		}
		if containsAny(key, "weekly", "7d") {
			score += 1
		}
		if score > 0 && (!acc.hasBest || score > acc.best.score) {
			acc.hasBest = true
			acc.best.score = score
			acc.best.value = n
		}
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
