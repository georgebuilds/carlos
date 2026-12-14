package agent

import (
	"strings"
	"testing"
)

func TestSystemPromptWithFrame_VaultFormatGuidance(t *testing.T) {
	okfPrompt := SystemPromptWithFrame("Boss", "/tmp", "", FrameInfo{
		Name:         "personal",
		VaultPath:    "/home/boss/.carlos/notes",
		VaultFormat:  "okf",
		VaultSubtree: "personal",
	})
	if !strings.Contains(okfPrompt, "(format: okf)") {
		t.Errorf("expected OKF format tag in prompt:\n%s", okfPrompt)
	}
	if !strings.Contains(okfPrompt, "CommonMark") || !strings.Contains(okfPrompt, "never `[[wikilinks]]`") {
		t.Errorf("expected OKF authoring instructions in prompt:\n%s", okfPrompt)
	}

	obsPrompt := SystemPromptWithFrame("Boss", "/tmp", "", FrameInfo{
		Name:         "personal",
		VaultPath:    "/home/boss/Obsidian",
		VaultFormat:  "obsidian",
		VaultSubtree: "",
	})
	if !strings.Contains(obsPrompt, "(format: obsidian)") || !strings.Contains(obsPrompt, "legacy Obsidian") {
		t.Errorf("expected legacy Obsidian format guidance in prompt:\n%s", obsPrompt)
	}
}
