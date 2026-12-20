package agents

import (
	"maps"
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

const slopRubric = "Score the draft for AI-sounding filler. List each offending phrase with a plainer replacement."

// slopSkill creates the test skill whose preset is a draft review.
func (w *world) slopSkill(presets string) {
	w.t.Helper()
	sk, err := models.CreateSkill(w.ctx, w.pool, w.tenant.ID, "ai-slop-detector", "Rates a draft for AI-sounding filler.", slopRubric, "test", "tenant")
	if err != nil {
		w.t.Fatalf("creating skill: %v", err)
	}
	if presets != "" {
		if _, err := services.NewSkillService(w.pool).AddFile(w.ctx, w.admin, sk.ID, SubagentPresetsFile, presets); err != nil {
			w.t.Fatalf("adding presets file: %v", err)
		}
	}
}

const reviewPreset = `{"review": {"tools": ["load_skill"], "model": "anthropic:haiku", "max_turns": 4}}`

func presetCall(extra map[string]any) map[string]any {
	in := map[string]any{"input": "Draft: we are thrilled to unveil a game-changing Friday.", "preset": map[string]any{"skill": "ai-slop-detector", "name": "review"}}
	maps.Copy(in, extra)
	return in
}

func TestSubagentPreset_ReviewADraftWithTheSkillAsRubric(t *testing.T) {
	w := newWorld(t)
	w.slopSkill(reviewPreset)
	a := w.agent("Delegator", toolRunSubagent)
	w.assign("Review", a.UserID)
	w.llm.script(callTool(toolRunSubagent, presetCall(nil)), say("Score 80: 'thrilled', 'game-changing'."), finishRun())
	w.runDue()

	parent, sub := w.splitCalls()
	if len(sub) != 1 {
		t.Fatalf("subagent calls = %d, want 1 (parent result: %q)", len(sub), lastToolResult(t, parent[1]))
	}
	text := requestText(t, sub[0])
	if !strings.Contains(text, slopRubric) || !strings.Contains(text, "game-changing Friday") {
		t.Error("the subagent should have the skill's body as its instructions and the draft as its input")
	}
	if sub[0].Model != anthropic.ModelHaiku() || len(sub[0].Tools) != 1 || sub[0].Tools[0].Name != "load_skill" {
		t.Errorf("subagent ran on %s with tools %v, want the preset's haiku and load_skill", sub[0].Model, sub[0].Tools)
	}
	if got := lastToolResult(t, parent[1]); !strings.HasPrefix(got, "Score 80") {
		t.Errorf("parent was handed %q", got)
	}
}

func TestSubagentPreset_ExplicitInstructionsWinOverTheSkillBody(t *testing.T) {
	sk := &models.Skill{Name: "s", Content: "body"}
	p, err := presetFromSkill(sk, []models.SkillFile{{Filename: SubagentPresetsFile, Content: `{"a":{"instructions":"mine","tools":["glob"]},"b":{"tools":["glob"]}}`}}, "a")
	if err != nil || p.Instructions != "mine" {
		t.Fatalf("preset a = %+v, %v", p, err)
	}
	if p, err = presetFromSkill(sk, []models.SkillFile{{Filename: SubagentPresetsFile, Content: `{"b":{"tools":["glob"]}}`}}, "b"); err != nil || p.Instructions != "body" {
		t.Fatalf("preset b = %+v, %v", p, err)
	}
}

func TestSubagentPreset_LoadingErrors(t *testing.T) {
	sk := &models.Skill{Name: "s"}
	file := func(c string) []models.SkillFile {
		return []models.SkillFile{{Filename: SubagentPresetsFile, Content: c}}
	}
	for _, c := range []struct {
		name  string
		files []models.SkillFile
		ask   string
		want  string
	}{
		{"no file", nil, "x", "declares no subagent presets"},
		{"not json", file("nope"), "x", "is not valid"},
		{"typo'd key", file(`{"x":{"tool":["glob"]}}`), "x", "unknown field"},
		{"missing preset", file(`{"a":{},"b":{}}`), "x", `no preset "x"; it has: a, b`},
	} {
		if _, err := presetFromSkill(sk, c.files, c.ask); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to say %q", c.name, err, c.want)
		}
	}
}

// A preset gets no way round the rules: its tools, model and cap are
// checked at the call like any other.
func TestSubagentPreset_ValuesAreCheckedLikeFreeOnes(t *testing.T) {
	for _, c := range []struct{ name, presets, want string }{
		{"disallowed tool", `{"review":{"tools":["load_skill","create_task"]}}`, "not allowed for a subagent"},
		{"the tool is run_subagent", `{"review":{"tools":["run_subagent"]}}`, "not allowed for a subagent"},
		{"no tools", `{"review":{}}`, "tools is empty"},
		{"pricier model", `{"review":{"tools":["load_skill"],"model":"anthropic:opus"}}`, "costs more than yours"},
		{"too many turns", `{"review":{"tools":["load_skill"],"max_turns":99}}`, "between 1 and 30"},
		{"a tool the parent lacks", `{"review":{"tools":["list_tasks"]}}`, "you do not hold it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			w.slopSkill(c.presets)
			a := w.agent("Delegator", toolRunSubagent, "create_task")
			w.assign("Review", a.UserID)
			w.llm.script(callTool(toolRunSubagent, presetCall(nil)), finishRun())
			w.runDue()
			parent, sub := w.splitCalls()
			if got := lastToolResult(t, parent[1]); len(sub) != 0 || !strings.Contains(got, c.want) {
				t.Errorf("result %q with %d subagent calls, want a refusal saying %q", got, len(sub), c.want)
			}
		})
	}
}

func TestSubagentPreset_CallShapeAndMissingSkill(t *testing.T) {
	w := newWorld(t)
	w.slopSkill(reviewPreset)
	a := w.agent("Delegator", toolRunSubagent)
	w.assign("Review", a.UserID)
	w.llm.script(
		callTool(toolRunSubagent, presetCall(map[string]any{"instructions": "my own"})),
		callTool(toolRunSubagent, presetCall(map[string]any{"preset": map[string]any{"skill": "no-such", "name": "review"}})),
		callTool(toolRunSubagent, presetCall(map[string]any{"preset": map[string]any{"skill": "ai-slop-detector", "name": "other"}})),
		callTool(toolRunSubagent, presetCall(map[string]any{"preset": map[string]any{"skill": "ai-slop-detector"}})),
		finishRun())
	w.runDue()
	parent, sub := w.splitCalls()
	if len(sub) != 0 {
		t.Fatalf("no subagent should have started, got %d", len(sub))
	}
	for i, want := range []string{"pass only preset and input", `no skill "no-such"`, `no preset "other"; it has: review`, "needs both skill"} {
		if got := lastToolResult(t, parent[i+1]); !strings.Contains(got, want) {
			t.Errorf("call %d: %q, want %q", i+1, got, want)
		}
	}
}
