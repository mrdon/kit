package services

// Approving a script version. This is the only way anything becomes
// runnable, and it is built so that what a person approves is what they
// were shown:
//
//   - approve_script is a gated tool (tools.PolicyGate): a call makes a
//     decision card and stops. Approve below runs only on a context
//     carrying the approval token of a resolved card.
//   - Kit writes the card itself, from the stored versions: the diff
//     against the approved version, the spec, and a sample run it makes
//     in an empty sandbox. The caller supplies only which draft.
//   - The card is bound to the version it was built for (card_id), and
//     the hash of its text is kept (review_sha256). Approve refuses any
//     other card, a card whose text was edited, a draft that is no
//     longer the newest, and content that no longer matches its hash.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scripts"
	"github.com/mrdon/kit/internal/tools/approval"
)

// ApproveScriptTool is the metadata for approve_script. It is not in
// ScriptTools: it is gated, each surface registers it in its own way,
// and it has no Effect, so no agent can be granted it.
var ApproveScriptTool = ToolMeta{
	Name: "approve_script",
	Description: "Ask for a script's draft version to be approved so it can run. This never approves anything by itself: it files a decision card " +
		"showing what changed since the approved version, the script's arguments and files, and the output of a sample run Kit makes in an empty sandbox. " +
		"The version becomes the one that runs when a person who may approve it answers the card: an admin, or for a role's script another member of the role " +
		"(not the person who wrote the draft, unless they are an admin). Needs a sandbox runner online, for the sample run.",
	Schema: propsReq(map[string]any{
		"script_id": field("string", "The script's UUID from list_scripts. Use this, or script (and scope)."),
		"script":    field("string", "The script's name."),
		"scope":     field("string", scriptScopeDesc),
		"version":   field("integer", "The draft version number to approve, as save_script reported it. Only the newest draft can be approved."),
	}, "version"),
}

// ErrScriptNeedsApproval is returned by Approve when it is reached any
// other way than through an approved decision card.
var ErrScriptNeedsApproval = errors.New("approving a script needs an approved decision card")

// ErrScriptApproval is returned when an approval is refused for what it
// is: the wrong card, a stale draft, an approver who may not.
var ErrScriptApproval = errors.New("script not approved")

func refusef(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrScriptApproval, fmt.Sprintf(format, args...))
}

// ScriptApprovalPlan is the card Kit will file for one draft version.
type ScriptApprovalPlan struct {
	Title string
	Body  string
	// RoleScopes are the roles whose members see the card: the script's
	// own role, or admins. Never wider than who can see the script.
	RoleScopes []string
	// Args are the arguments the card stores and replays on approval:
	// the script's id and the version, and nothing else the caller sent.
	Args json.RawMessage
	// Bind ties the card, once created, to the version it was built for.
	Bind func(ctx context.Context, cardID uuid.UUID) error
}

// draftFor finds the draft a caller named and checks it is the script's
// newest one.
func (s *ScriptService) draftFor(ctx context.Context, c *Caller, ref ScriptRef, version int) (*scripts.Script, *scripts.Version, error) {
	t, err := s.resolve(ctx, c, ref)
	if err != nil {
		return nil, nil, err
	}
	if t.Builtin != nil {
		return nil, nil, refusef("built-in scripts ship with Kit, already approved")
	}
	sc := t.Script
	if sc.DraftVersionID == nil {
		return nil, nil, refusef("script %q has no draft waiting for approval", sc.Name)
	}
	v, err := s.store.Version(ctx, sc.TenantID, sc.ID, *sc.DraftVersionID)
	if err != nil {
		return nil, nil, err
	}
	if v.Number != version {
		return nil, nil, refusef("version %d is not the newest draft of %q (that is version %d). Only the newest draft can be approved", version, sc.Name, v.Number)
	}
	if !v.Intact() {
		return nil, nil, refusef("version %d of %q does not match its recorded hash; save it again", version, sc.Name)
	}
	return sc, v, nil
}

// PrepareApproval builds the approval card for a draft: it runs the
// sample and writes the card's text. Nothing is approved. People only,
// and only those who could save to the script's scope: the card is then
// shown to the people who can approve it.
func (s *ScriptService) PrepareApproval(ctx context.Context, c *Caller, ref ScriptRef, version int) (*ScriptApprovalPlan, error) {
	if !scriptPerson(c) {
		return nil, refusef("only a person can ask for a script to be approved. Say in your summary that the draft is ready for review")
	}
	sc, v, err := s.draftFor(ctx, c, ref, version)
	if err != nil {
		return nil, err
	}
	if !personWrite(c, sc.Scope) {
		return nil, ErrForbidden
	}
	var prior *scripts.Version
	if sc.ApprovedVersionID != nil {
		if prior, err = s.store.Version(ctx, sc.TenantID, sc.ID, *sc.ApprovedVersionID); err != nil {
			return nil, fmt.Errorf("loading the approved version: %w", err)
		}
	}
	out, err := s.sample(ctx, c, sc, v)
	if err != nil {
		return nil, fmt.Errorf("the approval card needs a sample run, and it could not be made: %w", err)
	}
	label := s.ScopeLabel(ctx, sc.TenantID, sc.Scope)
	body := approvalBody(sc, v, prior, out, label, s.userName(ctx, sc.TenantID, v.CreatedBy))
	scopes := []string{models.RoleAdmin}
	if sc.Scope.Kind == scripts.ScopeRole {
		names, err := s.files.RoleNames(ctx, sc.TenantID, []uuid.UUID{sc.Scope.ID})
		if err != nil || names[sc.Scope.ID] == "" {
			return nil, errors.Join(err, errors.New("the script's role could not be found"))
		}
		scopes = []string{names[sc.Scope.ID]}
	}
	title := fmt.Sprintf("Approve script %s (%s) version %d?", sc.Name, scripts.OneLine(label, 80), v.Number)
	cardArgs, err := json.Marshal(map[string]any{"script_id": sc.ID.String(), "version": v.Number})
	if err != nil {
		return nil, fmt.Errorf("encoding approval arguments: %w", err)
	}
	return &ScriptApprovalPlan{
		Title:      title,
		Body:       body,
		RoleScopes: scopes,
		Args:       cardArgs,
		Bind: func(ctx context.Context, cardID uuid.UUID) error {
			return s.store.BindCard(ctx, sc.TenantID, sc.ID, v.ID, cardID, cardHash(title, body), c.UserID)
		},
	}, nil
}

// sample runs a draft once in a sandbox of its own, with the sample
// arguments and sample files stored in that version and nothing else: no
// kept file, no caller's data.
func (s *ScriptService) sample(ctx context.Context, c *Caller, sc *scripts.Script, v *scripts.Version) (*scripts.Outcome, error) {
	files := map[string][]byte{}
	for name, body := range v.Spec.SampleFiles {
		files[name] = []byte(body)
	}
	inv := scripts.Invocation{
		Source: []byte(v.Source), Args: v.Spec.SampleArgs, Files: files,
		Outputs: v.Spec.Outputs, OutputSchema: v.Spec.OutputSchema,
		Timeout: min(v.Spec.Timeout(), scripts.SampleTimeout),
	}
	start := scripts.RunStart{
		TenantID: sc.TenantID, ScriptID: &sc.ID, ScriptName: sc.Name, VersionID: &v.ID, SHA256: v.SHA256,
		Trigger: scripts.TriggerSample, RunBy: c.UserID, Args: string(v.Spec.SampleArgs),
	}
	ex, _, err := s.execute(ctx, ScriptCall{Caller: c}, start, inv, false)
	if err != nil {
		return nil, err
	}
	return ex.outcome, nil
}

func (s *ScriptService) userName(ctx context.Context, tenantID uuid.UUID, id *uuid.UUID) string {
	if id == nil {
		return "someone no longer here"
	}
	u, err := models.GetUserByID(ctx, s.pool, tenantID, *id)
	if err != nil || u == nil || u.DisplayName == nil {
		return "user " + ShortID(id.String())
	}
	name := scripts.OneLine(*u.DisplayName, 60)
	if u.IsAgent {
		name += " (an agent)"
	}
	return name
}

// approvalBody is the text of the approval card. Everything a script
// author wrote (source, description, schemas, sample) and everything the
// sample run printed is shown inside code fences it cannot close.
func approvalBody(sc *scripts.Script, v, prior *scripts.Version, out *scripts.Outcome, label, author string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Script `%s` (%s), draft version %d, written by %q.\nContent hash: `%s`\n\n", sc.Name, label, v.Number, author, v.SHA256)
	spec := specText(v.Spec)
	if prior == nil {
		b.WriteString("This script has never been approved: everything below is new.\n\n")
		fmt.Fprintf(&b, "**What it declares** (description, arguments, files, time limit, sample):\n%s\n\n", scripts.Fence(spec, 2*scripts.MaxSchemaBytes+scripts.MaxSampleBytes))
		fmt.Fprintf(&b, "**Source:**\n%s\n\n", scripts.Fence(v.Source, scripts.MaxSourceBytes))
	} else {
		fmt.Fprintf(&b, "Version %d is approved and keeps running until this one is approved. Lines marked `-` are removed, `+` added.\n\n", prior.Number)
		fmt.Fprintf(&b, "**What it declares, compared with version %d:**\n%s\n\n", prior.Number,
			scripts.Fence(scripts.Diff(specText(prior.Spec), spec), 4*scripts.MaxSchemaBytes+2*scripts.MaxSampleBytes))
		fmt.Fprintf(&b, "**Source, compared with version %d:**\n%s\n\n", prior.Number,
			scripts.Fence(scripts.Diff(prior.Source, v.Source), 3*scripts.MaxSourceBytes))
	}
	b.WriteString("**Sample run** (made by Kit just now, in an empty sandbox with no network, given only the sample arguments and sample files above):\n")
	if out.OK() {
		fmt.Fprintf(&b, "Succeeded in %s.\n", out.Duration.Round(10*time.Millisecond))
	} else {
		fmt.Fprintf(&b, "FAILED: %s.\n", out.Failure())
	}
	const part = 4 << 10
	if strings.TrimSpace(out.Stdout) != "" {
		fmt.Fprintf(&b, "Printed:\n%s\n", scripts.Fence(out.Stdout, part))
	}
	if strings.TrimSpace(out.Stderr) != "" {
		fmt.Fprintf(&b, "Errors printed:\n%s\n", scripts.Fence(out.Stderr, part))
	}
	if out.Result != "" {
		fmt.Fprintf(&b, "Result (out/result.json):\n%s\n", scripts.Fence(out.Result, part))
	}
	for _, name := range v.Spec.Outputs {
		if body, ok := out.Outputs[name]; ok {
			fmt.Fprintf(&b, "Wrote out/%s:\n%s\n", name, scripts.Fence(body, part))
		}
	}
	b.WriteString("\nApproving makes exactly this version the one that runs for everyone who can see the script, and for any job scheduled on it.")
	return b.String()
}

// cardHash is the hash kept of an approval card's text: its title and
// its body.
func cardHash(title, body string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(title) + "\x00" + strings.TrimSpace(body)))
	return hex.EncodeToString(sum[:])
}

// specText renders a spec for reading and for diffing.
func specText(spec scripts.Spec) string {
	out, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return ""
	}
	return string(out)
}

// Approve makes a draft the version that runs.
//
// It is the operation behind a gated tool, so it guards itself: it runs
// only on a context carrying the approval token that tools.Registry
// attaches when a person has approved a decision card, and only for the
// card PrepareApproval built for this exact version.
func (s *ScriptService) Approve(ctx context.Context, c *Caller, ref ScriptRef, version int) (string, error) {
	cardID, token, ok := approval.FromCtx(ctx)
	if !ok {
		return "", ErrScriptNeedsApproval
	}
	if !scriptPerson(c) {
		return "", refusef("an agent can never approve a script")
	}
	if done, msg := s.alreadyApproved(ctx, c, ref, version, token); done {
		return msg, nil
	}
	sc, v, err := s.draftFor(ctx, c, ref, version)
	if err != nil {
		return "", err
	}
	if v.CardID == nil || *v.CardID != cardID {
		return "", refusef("this card was not built by approve_script for version %d of %q, so it cannot approve it. Call approve_script to get the real card", version, sc.Name)
	}
	if !canApprove(c, sc.Scope, v.CreatedBy) {
		if v.CreatedBy != nil && *v.CreatedBy == c.UserID {
			return "", refusef("you wrote this draft, so someone else has to approve it: an admin, or another member of the role")
		}
		return "", refusef("you may not approve scripts in that scope")
	}
	title, body, err := s.store.CardText(ctx, sc.TenantID, cardID)
	if err != nil {
		return "", refusef("the approval card could not be read back")
	}
	if cardHash(title, body) != v.ReviewSHA256 {
		return "", refusef("the card's text was changed after Kit wrote it, so it no longer shows what would be approved. Call approve_script again for a fresh card")
	}
	err = s.store.Approve(ctx, sc.TenantID, sc.ID, v.ID, cardID, v.SHA256, c.UserID, token)
	if errors.Is(err, scripts.ErrStale) {
		return "", refusef("a newer draft of %q was saved while this card waited. Call approve_script for the newest version", sc.Name)
	}
	if err != nil {
		return "", err
	}
	return approvedText(sc.Name, v.Number, v.SHA256), nil
}

func approvedText(name string, version int, sha string) string {
	return fmt.Sprintf("Approved: version %d of script %q (content hash %s) is now the one that runs.", version, name, ShortID(sha))
}

// alreadyApproved answers a card resolved twice (a retry after a wedged
// resolve): the second attempt finds the work done under the same token.
func (s *ScriptService) alreadyApproved(ctx context.Context, c *Caller, ref ScriptRef, version int, token uuid.UUID) (bool, string) {
	t, err := s.resolve(ctx, c, ref)
	if err != nil || t.Script == nil {
		return false, ""
	}
	v, err := s.store.VersionNumber(ctx, c.TenantID, t.Script.ID, version)
	if err != nil || v.ApprovedAt == nil || v.ResolveToken == nil || *v.ResolveToken != token {
		return false, ""
	}
	return true, approvedText(t.Script.Name, v.Number, v.SHA256)
}

// approvalArgs reads an approve_script call.
func approvalArgs(args map[string]any) (ScriptRef, int, error) {
	ref := ScriptRef{ID: argStr(args, "script_id"), Name: argStr(args, "script"), Scope: argStr(args, "scope")}
	version := argInt(args, "version")
	if version <= 0 {
		return ref, 0, refusef("say which draft version to approve (version), as save_script reported it")
	}
	return ref, version, nil
}

// ApprovalToolPlan is approve_script before approval, for both tool
// surfaces: the card to file. Its error is what the tool says.
func (s *ScriptService) ApprovalToolPlan(ctx context.Context, c *Caller, args map[string]any) (*ScriptApprovalPlan, error) {
	ref, version, err := approvalArgs(args)
	if err == nil {
		var plan *ScriptApprovalPlan
		if plan, err = s.PrepareApproval(ctx, c, ref, version); err == nil {
			return plan, nil
		}
	}
	return nil, errors.New(scriptToolError(err))
}

// ApproveToolCall is approve_script's handler body, reached only
// through tools.Registry with an approved card.
func (s *ScriptService) ApproveToolCall(ctx context.Context, c *Caller, args map[string]any) (string, error) {
	ref, version, err := approvalArgs(args)
	if err == nil {
		var out string
		if out, err = s.Approve(ctx, c, ref, version); err == nil {
			return out, nil
		}
	}
	return "", errors.New(scriptToolError(err))
}
