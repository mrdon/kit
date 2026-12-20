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
//   - The card shows everything that would be approved, whole: the full
//     source and declaration, and the comparison with the approved
//     version. Text is refused at save if it would not read on a card as
//     what it is (scripts.CheckText), and a card that would have to be
//     cut is not made (scripts_card.go).
//   - The card is bound to the version it was built for (card_id), and
//     the hash of its text is kept (review_sha256). Approve refuses any
//     other card, a card whose text was edited, a card that no longer
//     matches what Kit would write from the stored version, a draft that
//     is no longer the newest, and content that no longer matches its
//     hash.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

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
		"showing who asked, who will be able to run the script, what it reads, what changed since the approved version, the complete source and declaration, " +
		"and the output of a sample run Kit makes in an empty sandbox. The card is never cut: if it would be too large, no card is made. " +
		"The version becomes the one that runs when a person who may approve it answers the card: an admin, or for a role's script a second member of the role " +
		"(not the person who wrote the draft and not the one who asked for the card). A script everyone can run, and a draft an agent wrote, need an admin. " +
		"Needs a sandbox runner online, for the sample run.",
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

// How an approval or a schedule was asked for. A chat with Kit is a
// model acting for the person; over MCP it is the person's own harness.
const (
	ViaChat = "Kit chat"
	ViaMCP  = "MCP"
)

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
	// Withdraw cancels the card when Bind failed, so none is left that
	// could never approve anything.
	Withdraw func(ctx context.Context, cardID uuid.UUID)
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
// shown to the people who can approve it. via says how it was asked for
// (ViaChat, ViaMCP).
//
// The card shows the whole of what would be approved or it is not made:
// nothing on it is ever cut.
func (s *ScriptService) PrepareApproval(ctx context.Context, c *Caller, ref ScriptRef, version int, via string) (*ScriptApprovalPlan, error) {
	if !scriptPerson(c) {
		return nil, refusef("only a person can ask for a script to be approved. Say in your summary that the draft is ready for review")
	}
	sc, v, err := s.draftFor(ctx, c, ref, version)
	if err != nil {
		return nil, err
	}
	if ok, err := s.mayWrite(ctx, c, sc.Scope); err != nil || !ok {
		return nil, errors.Join(err, ErrForbidden)
	}
	title, head, err := s.approvalHead(ctx, sc, v, &c.UserID, via)
	if err != nil {
		return nil, err
	}
	if n := len(head) + sampleRoom; n > scripts.MaxCardBytes {
		return nil, refusef("the approval card for version %d of %q would be %s, more than the %s a card may hold, and Kit does not cut what a person approves. "+
			"Make the change smaller: the card shows the whole source and declaration, and a line-by-line comparison with the approved version",
			v.Number, sc.Name, FormatBytes(int64(n)), FormatBytes(int64(scripts.MaxCardBytes)))
	}
	out, err := s.sample(ctx, c, sc, v)
	if err != nil {
		return nil, fmt.Errorf("the approval card needs a sample run, and it could not be made: %w", err)
	}
	body := head + sampleSection(v, out)
	if strings.Contains(body, scripts.CutMarker) {
		return nil, refusef("the script or its sample output contains the text Kit uses to mark cut output (%q), so a card for it could not be told from a cut one. Remove it", scripts.CutMarker)
	}
	scopes, err := s.approverScopes(ctx, sc)
	if err != nil {
		return nil, err
	}
	cardArgs, err := json.Marshal(map[string]any{"script_id": sc.ID.String(), "version": v.Number})
	if err != nil {
		return nil, fmt.Errorf("encoding approval arguments: %w", err)
	}
	return &ScriptApprovalPlan{
		Title: title, Body: body, RoleScopes: scopes, Args: cardArgs,
		Bind: func(ctx context.Context, cardID uuid.UUID) error {
			return s.store.BindCard(ctx, sc.TenantID, sc.ID, v.ID, cardID, cardHash(title, body), c.UserID, via)
		},
		Withdraw: func(ctx context.Context, cardID uuid.UUID) {
			if err := s.store.WithdrawCard(ctx, sc.TenantID, cardID); err != nil {
				slog.Warn("withdrawing an unbound approval card", "card_id", cardID, "error", err)
			}
		},
	}, nil
}

// approverScopes is who sees an approval card: the script's role, or the
// admins for a script that everyone, or one agent, can run. A role's
// card goes to the role even when only an admin may answer it (an
// agent's draft): admins see every card, the card says who may approve,
// and a member asking could not file a card for a role they do not hold.
func (s *ScriptService) approverScopes(ctx context.Context, sc *scripts.Script) ([]string, error) {
	everyone, err := s.everyone(ctx, sc.TenantID, sc.Scope)
	if err != nil {
		return nil, err
	}
	if sc.Scope.Kind != scripts.ScopeRole || everyone {
		return []string{models.RoleAdmin}, nil
	}
	names, err := s.files.RoleNames(ctx, sc.TenantID, []uuid.UUID{sc.Scope.ID})
	if err != nil || names[sc.Scope.ID] == "" {
		return nil, errors.Join(err, errors.New("the script's role could not be found"))
	}
	return []string{names[sc.Scope.ID]}, nil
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

// person is what a card says of a user.
type person struct {
	name    string
	isAgent bool
	gone    bool
}

func (s *ScriptService) person(ctx context.Context, tenantID uuid.UUID, id *uuid.UUID) person {
	if id == nil {
		return person{name: "someone no longer here", gone: true}
	}
	u, err := models.GetUserByID(ctx, s.pool, tenantID, *id)
	if err != nil || u == nil {
		return person{name: "someone no longer here", gone: true}
	}
	p := person{name: "user " + ShortID(id.String()), isAgent: u.IsAgent}
	if u.DisplayName != nil && scripts.OneLine(*u.DisplayName, 60) != "" {
		p.name = scripts.OneLine(*u.DisplayName, 60)
	}
	if u.IsAgent {
		p.name += " (an agent)"
	}
	return p
}

// askedBy is the line every approval and schedule card carries: who
// asked, and whether a model did the asking for them.
func askedBy(name, via string) string {
	if via == ViaChat {
		return fmt.Sprintf("Requested by Kit chat on behalf of %q. A model wrote this request: check it is what you meant.", name)
	}
	return fmt.Sprintf("Requested by %q (over %s).", name, scripts.OneLine(via, 20))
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
// card PrepareApproval built for this exact version (the store checks
// the binding in the transaction that approves). Before that it reads
// the card back and checks it still shows, whole, what is stored.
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
	everyone, err := s.everyone(ctx, sc.TenantID, sc.Scope)
	if err != nil {
		return "", err
	}
	author := s.person(ctx, sc.TenantID, v.CreatedBy)
	r := review{everyone: everyone, author: v.CreatedBy, authorIsAgent: author.isAgent, requester: v.RequestedBy}
	if author.gone {
		r.author = nil
	}
	if ok, reason := canApprove(c, sc.Scope, r); !ok {
		return "", refusef("%s", reason)
	}
	if err := s.checkCard(ctx, sc, v, cardID); err != nil {
		return "", err
	}
	err = s.store.Approve(ctx, sc.TenantID, sc.ID, v.ID, v.SHA256, c.UserID)
	switch {
	case errors.Is(err, scripts.ErrStale):
		return "", refusef("a newer draft of %q was saved while this card waited. Call approve_script for the newest version", sc.Name)
	case errors.Is(err, scripts.ErrWrongCard):
		return "", wrongCard(sc.Name, version)
	case errors.Is(err, scripts.ErrNoApproval):
		return "", ErrScriptNeedsApproval
	case err != nil:
		return "", err
	}
	return approvedText(sc.Name, v.Number, v.SHA256), nil
}

func wrongCard(name string, version int) error {
	return refusef("this card was not built by approve_script for version %d of %q, so it cannot approve it. Call approve_script to get the real card", version, name)
}

// checkCard reads an approval card back and refuses it unless it is
// still what Kit wrote for this version: the same text as when it was
// filed, nothing cut, and the same as Kit would write now from what is
// stored (the version, the approved version it is compared with, who
// wrote it and who asked).
func (s *ScriptService) checkCard(ctx context.Context, sc *scripts.Script, v *scripts.Version, cardID uuid.UUID) error {
	fresh := "Call approve_script again for a fresh card"
	title, body, err := s.store.CardText(ctx, sc.TenantID, cardID)
	if err != nil {
		return refusef("the approval card could not be read back")
	}
	if v.ReviewSHA256 == "" {
		return wrongCard(sc.Name, v.Number)
	}
	if cardHash(title, body) != v.ReviewSHA256 {
		return refusef("the card's text was changed after Kit wrote it, so it no longer shows what would be approved. %s", fresh)
	}
	if strings.Contains(body, scripts.CutMarker) {
		return refusef("the card does not show the whole script. %s", fresh)
	}
	wantTitle, head, err := s.approvalHead(ctx, sc, v, v.RequestedBy, v.RequestedVia)
	if err != nil {
		return err
	}
	if title != wantTitle || !strings.HasPrefix(body, head) {
		return refusef("the card no longer matches what is stored (the approved version, a name or a role changed since it was written). %s", fresh)
	}
	return nil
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
func (s *ScriptService) ApprovalToolPlan(ctx context.Context, c *Caller, args map[string]any, via string) (*ScriptApprovalPlan, error) {
	ref, version, err := approvalArgs(args)
	if err == nil {
		var plan *ScriptApprovalPlan
		if plan, err = s.PrepareApproval(ctx, c, ref, version, via); err == nil {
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
