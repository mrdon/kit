package agents

// Subagent presets: a skill can ship named, fixed subagent set-ups so an
// agent doesn't improvise the instructions, tools or model of a recurring
// check (a "review this draft against the rubric" pass, say).
//
// Skills keep only a name, a description and a body (the SKILL.md
// frontmatter is split into columns on save, so any other key would be
// lost), so a skill declares its presets in an attached file named
// presets.json: an object mapping a preset name to its settings. Skill
// files are admin-managed, so a preset is as trusted as the skill.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/mrdon/kit/internal/models"
)

// SubagentPresetsFile is the skill file that declares presets.
const SubagentPresetsFile = "presets.json"

// SubagentPreset is one preset. Everything but Instructions is checked at
// call time against the same rules as a free-form call.
type SubagentPreset struct {
	// Instructions is the subagent's brief. Empty means the skill's own
	// body, which is how a rubric skill becomes the checker's rubric.
	Instructions string   `json:"instructions"`
	Tools        []string `json:"tools"`
	Model        string   `json:"model"`
	MaxTurns     int      `json:"max_turns"`
}

// resolvedPreset is a preset with the skill it came from filled in.
type resolvedPreset struct {
	SubagentPreset
	Skill string
}

// parsePresets reads a presets file. Unknown keys are refused, so a typo
// in a preset ("tool") is an error rather than a silently missing list.
func parsePresets(skill, raw string) (map[string]SubagentPreset, error) {
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	var out map[string]SubagentPreset
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("skill %q: %s is not valid: %w (expected an object of preset name to {instructions, tools, model, max_turns})", skill, SubagentPresetsFile, err)
	}
	return out, nil
}

// presetFromSkill finds one preset of a skill whose files are given.
func presetFromSkill(sk *models.Skill, files []models.SkillFile, name string) (*resolvedPreset, error) {
	var raw string
	found := false
	for _, f := range files {
		if f.Filename == SubagentPresetsFile {
			raw, found = f.Content, true
		}
	}
	if !found {
		return nil, fmt.Errorf("skill %q declares no subagent presets (it has no %s file)", sk.Name, SubagentPresetsFile)
	}
	all, err := parsePresets(sk.Name, raw)
	if err != nil {
		return nil, err
	}
	p, ok := all[name]
	if !ok {
		names := make([]string, 0, len(all))
		for n := range all {
			names = append(names, n)
		}
		sort.Strings(names)
		return nil, fmt.Errorf("skill %q has no preset %q; it has: %s", sk.Name, name, strings.Join(names, ", "))
	}
	if strings.TrimSpace(p.Instructions) == "" {
		p.Instructions = sk.Content
	}
	return &resolvedPreset{SubagentPreset: p, Skill: sk.Name}, nil
}
