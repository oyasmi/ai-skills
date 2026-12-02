package main

import (
	"context"
	"testing"

	"github.com/oyasmi/ai-skills/tools/aiquota/internal/quota"
)

type stubProvider struct {
	id, brand, name string
}

func (s stubProvider) ID() string                           { return s.id }
func (s stubProvider) BrandID() string                      { return s.brand }
func (s stubProvider) Name() string                         { return s.name }
func (s stubProvider) Fetch(context.Context) quota.Snapshot { return quota.Snapshot{ID: s.id} }

func TestFilterProvidersMatchesBrandAndInstanceID(t *testing.T) {
	all := []quota.Provider{
		stubProvider{"claude", "claude", "Claude"},
		stubProvider{"codex", "codex", "Codex"},
		stubProvider{"codex:work", "codex", "Codex · 工作"},
		stubProvider{"gemini", "gemini", "Gemini"},
		stubProvider{"custom:gw", "custom:gw", "GW"},
	}

	byBrand := filterProviders(all, []string{"codex"})
	if len(byBrand) != 2 || byBrand[0].ID() != "codex" || byBrand[1].ID() != "codex:work" {
		t.Fatalf("expected brand 'codex' to match both codex profiles, got %+v", byBrand)
	}

	byInstance := filterProviders(all, []string{"codex:work", "custom:gw"})
	if len(byInstance) != 2 || byInstance[0].ID() != "codex:work" || byInstance[1].ID() != "custom:gw" {
		t.Fatalf("expected exact instance matches, got %+v", byInstance)
	}
}
