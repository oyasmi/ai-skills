package providers

import (
	"context"
	"os"
	"sync"

	"github.com/oyasmi/ai-skills/tools/aiquota/internal/cache"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/config"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/quota"
)

const maxConcurrentFetches = 4

// Build returns the enabled providers in QuotaList's stable display order:
// Claude → Codex (profiles) → Antigravity → Gemini → Cursor → z.ai → Custom.
func Build(cfg config.Config) []quota.Provider {
	home, _ := os.UserHomeDir()
	return buildWithEnv(cfg, home, os.Getenv)
}

func buildWithEnv(cfg config.Config, userHome string, getenv func(string) string) []quota.Provider {
	var list []quota.Provider
	if cfg.ClaudeEnabled {
		list = append(list, NewClaude(cfg))
	}
	if cfg.CodexEnabled {
		seenIDs := map[string]bool{}
		seenHomes := map[string]bool{}
		for _, prof := range cfg.CodexProfiles {
			if !prof.IsEnabled() {
				continue
			}
			pid := prof.ProviderID()
			if seenIDs[pid] {
				continue
			}
			seenIDs[pid] = true
			if resolved, err := resolveCodexHome(prof, userHome, getenv); err == nil {
				if seenHomes[resolved] {
					continue
				}
				seenHomes[resolved] = true
			}
			list = append(list, NewCodexProfile(prof, cfg, userHome, getenv))
		}
	}
	if cfg.AntigravityEnabled {
		list = append(list, NewAntigravity(cfg))
	}
	if cfg.GeminiEnabled {
		list = append(list, NewGemini(cfg))
	}
	if cfg.CursorEnabled {
		list = append(list, NewCursor(cfg))
	}
	if cfg.ZaiEnabled && cfg.ZaiToken != "" {
		list = append(list, NewZai(cfg))
	}
	for _, c := range cfg.CustomProviders {
		if !c.IsEnabled() {
			continue
		}
		list = append(list, NewCustom(c, cfg))
	}
	return list
}

// FetchAll runs every provider concurrently (bounded to maxConcurrentFetches)
// and returns snapshots in the same order as `list`. Each provider's actual
// upstream call is throttled by `cache` (see internal/cache): back-to-back
// invocations of this CLI reuse the last result instead of re-querying every
// time, unless `force` is set.
func FetchAll(ctx context.Context, list []quota.Provider, force bool) []quota.Snapshot {
	c := cache.New("")
	results := make([]quota.Snapshot, len(list))
	sem := make(chan struct{}, maxConcurrentFetches)
	var wg sync.WaitGroup
	for i, p := range list {
		wg.Add(1)
		go func(i int, p quota.Provider) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			cacheKey := p.ID()
			if ck, ok := p.(quota.CacheKeyer); ok {
				cacheKey = ck.CacheKey()
			}
			results[i] = c.Fetch(cacheKey, force, func() quota.Snapshot { return p.Fetch(ctx) })
		}(i, p)
	}
	wg.Wait()
	return results
}
