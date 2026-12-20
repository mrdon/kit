package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mrdon/kit/internal/scripts"
)

// SaveScriptInput is one save_script call.
type SaveScriptInput struct {
	Ref          ScriptRef
	Description  string
	Source       string
	InputSchema  json.RawMessage
	OutputSchema json.RawMessage
	Inputs       []scripts.Input
	Outputs      []string
	TimeoutSecs  int
	SampleArgs   json.RawMessage
	SampleFiles  map[string]string
}

// ErrScriptInvalid is returned for a draft that cannot be saved as
// written: too large, a schema outside the supported subset, and so on.
var ErrScriptInvalid = errors.New("script can't be saved")

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrScriptInvalid, fmt.Sprintf(format, args...))
}

// SavedScript is the result of a save.
type SavedScript struct {
	Script  *scripts.Script
	Version *scripts.Version
	// Unchanged is set when the draft saved is identical to the one
	// already there: nothing was written.
	Unchanged bool
}

// Save stores a draft: a new script, or a new draft version of an
// existing one. It never changes what runs. An approved script keeps
// running its approved version until a person approves the new draft.
func (s *ScriptService) Save(ctx context.Context, c *Caller, in SaveScriptInput) (*SavedScript, error) {
	if !scriptUsable(c) {
		return nil, ErrForbidden
	}
	spec, err := s.buildSpec(in)
	if err != nil {
		return nil, err
	}
	draft := scripts.Draft{TenantID: c.TenantID, By: c.UserID, Source: in.Source, Spec: spec}
	existing, name, scope, err := s.saveTarget(ctx, c, in.Ref)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		sc, v, err := s.store.Create(ctx, name, scope, draft)
		if errors.Is(err, scripts.ErrNameTaken) {
			// Lost a race with another save of the same new name.
			return nil, invalidf("a script named %q was just created there; save again to add a draft to it", name)
		}
		if err != nil {
			return nil, err
		}
		return &SavedScript{Script: sc, Version: v}, nil
	}
	if same, v := s.sameAsDraft(ctx, existing, draft); same {
		return &SavedScript{Script: existing, Version: v, Unchanged: true}, nil
	}
	sc, v, err := s.store.AddDraft(ctx, existing.ID, draft)
	if err != nil {
		return nil, err
	}
	return &SavedScript{Script: sc, Version: v}, nil
}

// saveTarget works out what a save is for: an existing script the caller
// may save to, or a free name in a scope it may save to. The access
// check comes before any lookup by name, so a caller with no right to a
// scope learns nothing about what is in it.
func (s *ScriptService) saveTarget(ctx context.Context, c *Caller, ref ScriptRef) (*scripts.Script, string, scripts.Scope, error) {
	if strings.TrimSpace(ref.ID) != "" {
		t, err := s.resolve(ctx, c, ScriptRef{ID: ref.ID})
		if err != nil {
			return nil, "", scripts.Scope{}, err
		}
		if ok, err := s.canSave(ctx, c, t.Script.Scope); err != nil || !ok {
			return nil, "", scripts.Scope{}, errors.Join(err, ErrForbidden)
		}
		return t.Script, t.Script.Name, t.Script.Scope, nil
	}
	name, err := scripts.CleanName(ref.Name)
	if err != nil {
		return nil, "", scripts.Scope{}, invalidf("%s", err)
	}
	word := strings.TrimSpace(ref.Scope)
	switch {
	case word == "" && c.AgentUser:
		word = string(scripts.ScopeAgent)
	case word == "":
		return nil, "", scripts.Scope{}, invalidf(`say where the script lives with scope: "tenant" (admins) or a role name`)
	case word == string(scripts.ScopeBuiltin):
		return nil, "", scripts.Scope{}, invalidf("built-in scripts ship with Kit and can't be saved over")
	}
	scope, err := s.scopeFor(ctx, c, word)
	if errors.Is(err, ErrNotFound) {
		return nil, "", scripts.Scope{}, ErrForbidden
	}
	if err != nil {
		return nil, "", scripts.Scope{}, invalidf("%s", err)
	}
	if ok, err := s.canSave(ctx, c, scope); err != nil || !ok {
		return nil, "", scripts.Scope{}, errors.Join(err, ErrForbidden)
	}
	existing, err := s.store.Find(ctx, c.TenantID, scope, name)
	if errors.Is(err, scripts.ErrNotFound) {
		return nil, name, scope, nil
	}
	return existing, name, scope, err
}

// sameAsDraft reports whether a draft is byte for byte the script's
// current draft.
func (s *ScriptService) sameAsDraft(ctx context.Context, sc *scripts.Script, d scripts.Draft) (bool, *scripts.Version) {
	if sc.DraftVersionID == nil {
		return false, nil
	}
	cur, err := s.store.Version(ctx, sc.TenantID, sc.ID, *sc.DraftVersionID)
	if err != nil {
		return false, nil
	}
	sum, err := scripts.ContentHash(d.Source, d.Spec)
	return err == nil && sum == cur.SHA256, cur
}

// buildSpec validates a save and puts it in the canonical form that is
// hashed, stored and later approved.
func (s *ScriptService) buildSpec(in SaveScriptInput) (scripts.Spec, error) {
	var spec scripts.Spec
	if err := checkSource(in.Source); err != nil {
		return spec, err
	}
	if err := scripts.CheckText("description", in.Description, false); err != nil {
		return spec, invalidf("%s (one plain line)", err)
	}
	spec.Description = scripts.OneLine(in.Description, scripts.MaxDescriptionRunes)
	if spec.Description == "" {
		return spec, invalidf("description is required: one line saying what the script does")
	}
	if what := secretInText(in.Description); what != "" {
		return spec, invalidf("the description looks like it holds a secret (%s)", what)
	}
	var err error
	if spec.InputSchema, err = scripts.ParseSchema(in.InputSchema, "input_schema"); err != nil {
		return spec, invalidf("%s", err)
	}
	if len(in.OutputSchema) > 0 && string(in.OutputSchema) != "null" {
		if spec.OutputSchema, err = scripts.ParseSchema(in.OutputSchema, "output_schema"); err != nil {
			return spec, invalidf("%s", err)
		}
	}
	if in.TimeoutSecs < 0 || in.TimeoutSecs > int(scripts.MaxTimeout.Seconds()) {
		return spec, invalidf("timeout_seconds must be between 1 and %d", int(scripts.MaxTimeout.Seconds()))
	}
	spec.TimeoutSecs = in.TimeoutSecs
	if spec.Inputs, err = s.cleanInputs(in.Inputs, spec.InputSchema); err != nil {
		return spec, err
	}
	if spec.Outputs, err = cleanOutputs(in.Outputs); err != nil {
		return spec, err
	}
	if err := fillSample(&spec, in); err != nil {
		return spec, err
	}
	if err := scripts.CheckSpec(spec); err != nil {
		return spec, invalidf("%s", err)
	}
	// The cap that keeps an approval card whole is on the declaration as
	// a reviewer reads it, not on the compact JSON that is stored.
	if n := len(specText(spec)); n > scripts.MaxDeclarationBytes {
		return spec, invalidf("the script's declaration (description, schemas, inputs, outputs and sample) is %s as a reviewer reads it; the most is %s. Shorten the schemas or the sample",
			FormatBytes(int64(n)), FormatBytes(scripts.MaxDeclarationBytes))
	}
	return spec, nil
}

func checkSource(src string) error {
	switch {
	case strings.TrimSpace(src) == "":
		return invalidf("source is required: the script's Python")
	case len(src) > scripts.MaxSourceBytes:
		return invalidf("source is %s; the most is %s", FormatBytes(int64(len(src))), FormatBytes(scripts.MaxSourceBytes))
	case strings.Count(src, "\n") >= scripts.MaxSourceLines:
		return invalidf("source has more than %d lines", scripts.MaxSourceLines)
	}
	// What a person approves is what they can read: nothing that makes
	// the source look different on a card from what Python runs.
	if err := scripts.CheckText("source", src, true); err != nil {
		return invalidf("%s", err)
	}
	if err := scripts.CheckSource(src); err != nil {
		return invalidf("%s", err)
	}
	if what := secretIn("script.py", []byte(src)); what != "" {
		return invalidf("the source looks like it holds a secret (%s). Kit does not keep secrets in scripts", what)
	}
	return nil
}

// cleanInputs checks the declared input files: plain names, a known
// source, and an argument the schema declares.
func (s *ScriptService) cleanInputs(inputs []scripts.Input, schema json.RawMessage) ([]scripts.Input, error) {
	if len(inputs) > scripts.MaxInputs {
		return nil, invalidf("a script may declare at most %d inputs", scripts.MaxInputs)
	}
	var sch struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	_ = json.Unmarshal(schema, &sch)
	seen := map[string]bool{}
	out := make([]scripts.Input, 0, len(inputs))
	for _, in := range inputs {
		name, err := scripts.CleanFileName(in.Name)
		if err != nil {
			return nil, invalidf("inputs: %s", err)
		}
		if seen[name] {
			return nil, invalidf("inputs: %q is declared twice", name)
		}
		seen[name] = true
		if in.Source == "" {
			in.Source = scripts.SourceKeptFile
		}
		if _, ok := s.fetchers[in.Source]; !ok {
			return nil, invalidf("inputs: %q has source %q; the only source is %q", name, in.Source, scripts.SourceKeptFile)
		}
		if _, ok := sch.Properties[in.Arg]; !ok || in.Arg == "" {
			return nil, invalidf("inputs: %q is loaded from argument %q, which input_schema does not declare", name, in.Arg)
		}
		out = append(out, scripts.Input{Name: name, Arg: in.Arg, Source: in.Source, Optional: in.Optional})
	}
	return out, nil
}

func cleanOutputs(outputs []string) ([]string, error) {
	if len(outputs) > scripts.MaxOutputs {
		return nil, invalidf("a script may declare at most %d outputs", scripts.MaxOutputs)
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(outputs))
	for _, o := range outputs {
		name, err := scripts.CleanFileName(o)
		if err != nil {
			return nil, invalidf("outputs: %s", err)
		}
		if seen[name] {
			return nil, invalidf("outputs: %q is declared twice", name)
		}
		seen[name] = true
		out = append(out, name)
	}
	return out, nil
}

// fillSample checks the sample a version carries: the arguments and
// input files of the one run an approver is shown. They are stored with
// the version and are all that run is given.
func fillSample(spec *scripts.Spec, in SaveScriptInput) error {
	args := in.SampleArgs
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage(`{}`)
	}
	if len(args) > scripts.MaxArgsBytes {
		return invalidf("sample_args is too large")
	}
	if err := scripts.Validate(spec.InputSchema, args); err != nil {
		return invalidf("sample_args must be valid arguments for the script: %s", err)
	}
	var canon map[string]any
	if err := json.Unmarshal(args, &canon); err != nil {
		return invalidf("sample_args must be a JSON object")
	}
	spec.SampleArgs, _ = json.Marshal(canon)
	declared := map[string]scripts.Input{}
	for _, i := range spec.Inputs {
		declared[i.Name] = i
	}
	total := 0
	for name, body := range in.SampleFiles {
		if _, ok := declared[name]; !ok {
			return invalidf("sample_files: %q is not one of the script's declared inputs", name)
		}
		total += len(body)
	}
	if total > scripts.MaxSampleBytes {
		return invalidf("sample_files are %s together; the most is %s", FormatBytes(int64(total)), FormatBytes(scripts.MaxSampleBytes))
	}
	for name, i := range declared {
		if _, ok := in.SampleFiles[name]; !ok && !i.Optional {
			return invalidf("sample_files needs %q: the sample run an approver sees gets only the sample, never a real kept file", name)
		}
	}
	if len(in.SampleFiles) > 0 {
		spec.SampleFiles = in.SampleFiles
	}
	return nil
}

// Retire stops a script running: run_script refuses it and every job
// scheduled on it is paused. Saving and approving a new version brings
// the script back; the jobs stay paused until someone resumes them.
func (s *ScriptService) Retire(ctx context.Context, c *Caller, ref ScriptRef) (*scripts.Script, int64, error) {
	t, err := s.resolve(ctx, c, ref)
	if err != nil {
		return nil, 0, err
	}
	if t.Builtin != nil {
		return nil, 0, invalidf("built-in scripts ship with Kit and can't be retired")
	}
	if ok, err := s.mayWrite(ctx, c, t.Script.Scope); err != nil || !ok {
		return nil, 0, errors.Join(err, ErrForbidden)
	}
	paused, err := s.store.Retire(ctx, c.TenantID, t.Script.ID, c.UserID)
	if err != nil {
		return nil, 0, err
	}
	return t.Script, paused, nil
}
