package runtime

import (
	"github.com/georgebuilds/carlos/internal/agent"
	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/frame"
	"github.com/georgebuilds/carlos/internal/skills"
	"github.com/georgebuilds/carlos/internal/tools"
)

// FrameInput captures the precedence inputs for resolving the active frame.
type FrameInput struct {
	Env  string
	Flag string
	Cwd  string
}

// ResolveFrame resolves the active frame from cfg using CARLOS_FRAME, flag,
// cwd_hints, persisted active, and default. Returns the matched *frame.Frame
// (or nil when frames are unconfigured or the resolved name does not exist in
// cfg.Frames.List), the full frame.Resolution, and whether resolution matched.
func ResolveFrame(cfg *config.Config, in FrameInput) (*frame.Frame, frame.Resolution, bool) {
	if cfg == nil {
		return nil, frame.Resolution{}, false
	}
	res, ok := frame.ResolveActive(&cfg.Frames, frame.Input{
		Env:  in.Env,
		Flag: in.Flag,
		Cwd:  in.Cwd,
	})
	if !ok {
		return nil, frame.Resolution{}, false
	}
	return cfg.Frames.Find(res.Frame), res, true
}

// ExtractCapabilityBackends flattens a frame's Capabilities map into
// capability -> backend pairs.
func ExtractCapabilityBackends(f frame.Frame) map[string]string {
	if len(f.Capabilities) == 0 {
		return nil
	}
	out := make(map[string]string, len(f.Capabilities))
	for name, settings := range f.Capabilities {
		if settings == nil {
			continue
		}
		if v, ok := settings["backend"].(string); ok && v != "" {
			out[name] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SummariseSkills projects frame-applicable skills from lib into lightweight
// agent.SkillSummary values for the system prompt.
func SummariseSkills(lib *skills.Library, frameName string) []agent.SkillSummary {
	if lib == nil {
		return nil
	}
	applicable := lib.ForFrame(frameName)
	if len(applicable) == 0 {
		return nil
	}
	out := make([]agent.SkillSummary, 0, len(applicable))
	for _, s := range applicable {
		if s == nil {
			continue
		}
		out = append(out, agent.SkillSummary{
			Name:        s.Name,
			Description: s.Description,
		})
	}
	return out
}

// BuildFrameInfo constructs the agent.FrameInfo block from cfg, the resolved
// active frame f, and loaded skills library lib.
func BuildFrameInfo(cfg *config.Config, f *frame.Frame, lib *skills.Library) agent.FrameInfo {
	if cfg == nil || f == nil {
		return agent.FrameInfo{}
	}
	return agent.FrameInfo{
		Name:         f.Name,
		Append:       f.SystemPromptAppend,
		Mode:         frame.EffectiveMode(*f),
		VaultPath:    cfg.Vault.Path,
		VaultFormat:  tools.ResolveVaultFormat(cfg.Vault),
		VaultSubtree: f.VaultSubtree,
		CwdHints:     f.CwdHints,
		Capabilities: ExtractCapabilityBackends(*f),
		Skills:       SummariseSkills(lib, f.Name),
	}
}

// FrameSubtrees builds the frame-name -> on-disk root map used by
// agent.LayeredApprover for cross-frame write detection.
func FrameSubtrees(home string, cfg frame.Config) map[string]string {
	if home == "" || len(cfg.List) == 0 {
		return nil
	}
	subtrees := make(map[string]string, len(cfg.List))
	for _, f := range cfg.List {
		subtrees[f.Name] = frame.PathsFor(home, f.Name).Root
	}
	return subtrees
}
