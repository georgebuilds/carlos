package runtime

import (
	"errors"
	"fmt"
	"sort"

	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/frame"
	"github.com/georgebuilds/carlos/internal/providers"
	"github.com/georgebuilds/carlos/internal/providers/anthropic"
	"github.com/georgebuilds/carlos/internal/providers/gemini"
	"github.com/georgebuilds/carlos/internal/providers/ollama"
	"github.com/georgebuilds/carlos/internal/providers/openai"
	"github.com/georgebuilds/carlos/internal/providers/openrouter"
)

// Dispatch bundles a constructed provider client with its resolved provider
// name and model id.
type Dispatch struct {
	Provider providers.Provider
	Name     string
	Model    string
}

// DispatchOptions carries optional explicit provider/model overrides (e.g. CLI
// flags or /model arguments).
type DispatchOptions struct {
	Provider string
	Model    string
}

// BuildProvider constructs a providers.Provider client from a provider name
// and resolved credentials. Shared across TUI, headless, web, and daemon.
func BuildProvider(name, apiKey, baseURL string) (providers.Provider, error) {
	switch name {
	case "anthropic":
		return anthropic.New(apiKey), nil
	case "openai":
		return openai.New(apiKey), nil
	case "gemini":
		return gemini.New(apiKey), nil
	case "openrouter":
		return openrouter.New(apiKey), nil
	case "ollama":
		return ollama.New(baseURL), nil
	default:
		return nil, fmt.Errorf("unknown provider %q (expected anthropic | openai | gemini | openrouter | ollama)", name)
	}
}

// BuildProviderFromResolved constructs a providers.Provider from a
// frame.ResolvedProvider result (used by the daemon per-fire builder).
func BuildProviderFromResolved(r frame.ResolvedProvider) (providers.Provider, error) {
	return BuildProvider(r.Provider, r.APIKey, r.BaseURL)
}

// ResolveProviderCreds returns (apiKey, baseURL, defaultModel) for providerName
// with the active frame's provider_override applied on top of cfg.Providers.
func ResolveProviderCreds(cfg *config.Config, providerName string, activeFrame *frame.Frame) (apiKey, baseURL, defaultModel string) {
	if cfg != nil {
		if pc, ok := cfg.Providers[providerName]; ok {
			apiKey = pc.APIKey
			baseURL = pc.BaseURL
			defaultModel = pc.DefaultModel
		}
	}
	if activeFrame == nil {
		return apiKey, baseURL, defaultModel
	}
	if ov, ok := activeFrame.ProviderOverride[providerName]; ok {
		if ov.APIKey != "" {
			apiKey = ov.APIKey
		}
		if ov.BaseURL != "" {
			baseURL = ov.BaseURL
		}
		if ov.DefaultModel != "" {
			defaultModel = ov.DefaultModel
		}
	}
	return apiKey, baseURL, defaultModel
}

// ProviderDefaultModel returns the last-resort default model id for a provider
// when neither explicit options nor config specify one.
func ProviderDefaultModel(name string) string {
	switch name {
	case "anthropic":
		return "claude-3-5-sonnet-latest"
	case "openai":
		return "gpt-4o"
	case "gemini":
		return "gemini-3.5-flash"
	case "openrouter":
		return "anthropic/claude-3.5-sonnet"
	case "ollama":
		return "llama3.1:latest"
	default:
		return ""
	}
}

// BuildDispatch resolves provider name, credentials, provider client, and model
// id from opts, activeFrame, and cfg.
func BuildDispatch(cfg *config.Config, opts DispatchOptions, activeFrame *frame.Frame) (*Dispatch, error) {
	if cfg == nil {
		return nil, errors.New("no provider configured - run `carlos onboard`")
	}
	name := opts.Provider
	if name == "" && activeFrame != nil {
		name = activeFrame.Provider
	}
	if name == "" {
		name = cfg.DefaultProvider
	}
	if name == "" && len(cfg.Providers) > 0 {
		names := make([]string, 0, len(cfg.Providers))
		for n := range cfg.Providers {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			pc := cfg.Providers[n]
			if pc.APIKey != "" || pc.BaseURL != "" {
				name = n
				break
			}
		}
	}
	if name == "" {
		return nil, errors.New("no provider configured - run `carlos onboard`")
	}

	apiKey, baseURL, frameDefaultModel := ResolveProviderCreds(cfg, name, activeFrame)
	if apiKey == "" && baseURL == "" {
		return nil, fmt.Errorf("provider %q not configured - run `carlos onboard`", name)
	}

	p, err := BuildProvider(name, apiKey, baseURL)
	if err != nil {
		return nil, err
	}

	model := opts.Model
	if model == "" && activeFrame != nil {
		model = activeFrame.Model
	}
	if model == "" {
		model = frameDefaultModel
	}
	if model == "" {
		model = ProviderDefaultModel(name)
	}
	return &Dispatch{Provider: p, Name: name, Model: model}, nil
}

// PersistModelChoice updates either activeFrame's pinned provider/model or the
// top-level config defaults when no frame is active.
func PersistModelChoice(cfg *config.Config, activeFrame *frame.Frame, provider, model string) {
	if cfg == nil {
		return
	}
	if activeFrame != nil {
		activeFrame.Provider = provider
		activeFrame.Model = model
		return
	}
	cfg.DefaultProvider = provider
	if pc, ok := cfg.Providers[provider]; ok {
		pc.DefaultModel = model
		cfg.Providers[provider] = pc
	}
}
