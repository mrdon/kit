package agents

// The review digest: once a week Kit looks at what each active agent's
// runs led to since its last review, asks a model what (if anything)
// should change, and puts the answer in front of the admins as a briefing
// card. It never changes an agent. A proposal that maps onto one setting
// can be opened in the console as a ready-made edit, which a person then
// saves or does not, through the same path as any other edit.
//
// What the model is shown: the agent's setup, counts, and short notes
// from runs that had no subject, fenced as data. Of a run about one
// person it is shown that the run happened and how it ended, and nothing
// the run read or wrote.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scheduler"
	"github.com/mrdon/kit/internal/services"
)

const (
	digestTaskKey = "agents.review_digest"
	// digestMinRuns is how many finished runs an agent needs since its
	// last review before it is worth another.
	digestMinRuns = 3
	// digestMaxProposals bounds what one review may propose.
	digestMaxProposals = 3
	// digestFirstWindow is how far back an agent's first review looks;
	// digestMaxWindow is as far back as any does.
	digestFirstWindow = 7 * 24 * time.Hour
	digestMaxWindow   = 30 * 24 * time.Hour
	digestMaxNotes    = 14
	digestNoteLen     = 240
	digestMaxTokens   = 1500
	digestToolName    = "propose_changes"
)

// Fields a proposal can map onto.
const (
	ProposalCharterAppend = "charter_append"
	ProposalMaxTurns      = "max_turns_per_run"
	ProposalMaxRuns       = "max_runs_per_task"
	ProposalBudget        = "daily_budget_usd"
	ProposalModel         = "model"
	ProposalRevokeTool    = "revoke_tool"
)

// Proposal is one suggested change. Field and Value are set only when it
// maps onto a single setting; otherwise it is advice in words.
type Proposal struct {
	Title string `json:"title"`
	Why   string `json:"why"`
	Field string `json:"field,omitempty"`
	Value string `json:"value,omitempty"`
}

// Digest is one stored review of one agent.
type Digest struct {
	ID           uuid.UUID
	AgentUserID  uuid.UUID
	AgentName    string
	WindowStart  time.Time
	WindowEnd    time.Time
	Stats        services.AgentSignalReport
	Observations string
	Proposals    []Proposal
	CardID       *uuid.UUID
	Model        string
	CostUSD      float64
	KeySource    string
	CreatedAt    time.Time
}

// DigestResult is what one pass over a tenant did.
type DigestResult struct {
	Digests []Digest
	// Skipped names the agents with too little activity to review.
	Skipped []string
	CardID  *uuid.UUID
}

func (a *AgentsApp) registerDigest() {
	scheduler.RegisterScheduledTask(scheduler.ScheduledTask{
		Key:         digestTaskKey,
		Description: "Review what each agent's runs led to and propose changes for admins to decide on",
		DefaultCron: "23 8 * * 1",
		LLMBound:    true,
		AppliesTo:   a.hasLiveAgents,
		Run: func(ctx context.Context, job models.Job) error {
			_, err := a.RunReviewDigest(ctx, job.TenantID)
			return err
		},
	})
}

func (a *AgentsApp) hasLiveAgents(ctx context.Context, tenantID uuid.UUID) bool {
	if a.pool == nil {
		return false
	}
	var ok bool
	err := a.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agent_profiles
		WHERE tenant_id = $1 AND deleted_at IS NULL AND enabled)`, tenantID).Scan(&ok)
	return err == nil && ok
}

// RunReviewDigest reviews every active agent of a tenant that has done
// enough since its last review, and files one briefing card for the
// admins if any review was written. It changes no agent.
func (a *AgentsApp) RunReviewDigest(ctx context.Context, tenantID uuid.UUID) (*DigestResult, error) {
	if a.agent == nil {
		return nil, errors.New("agents app is not configured")
	}
	tenant, err := models.GetTenantByID(ctx, a.pool, tenantID)
	if err != nil || tenant == nil {
		return nil, fmt.Errorf("loading tenant: %w", errors.Join(err, services.ErrNotFound))
	}
	ctx = llmkeys.Stamp(ctx, a.pool, a.enc, tenantID)
	if err := a.svc.CollectSignals(ctx, tenantID); err != nil {
		return nil, err
	}
	agents, err := listAgents(ctx, a.pool, tenantID)
	if err != nil {
		return nil, err
	}
	res := &DigestResult{}
	var errs []error
	for i := range agents {
		ag := &agents[i]
		if !ag.Enabled {
			continue
		}
		d, err := a.reviewAgent(ctx, ag)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("reviewing %s: %w", ag.Name, err))
		case d == nil:
			res.Skipped = append(res.Skipped, ag.Name)
		default:
			res.Digests = append(res.Digests, *d)
		}
	}
	if len(res.Digests) > 0 {
		if err := a.fileDigestCard(ctx, tenant, res); err != nil {
			errs = append(errs, err)
		}
	}
	return res, errors.Join(errs...)
}

// reviewAgent writes one agent's review, or returns nil when it has not
// done enough since the last one.
func (a *AgentsApp) reviewAgent(ctx context.Context, ag *Agent) (*Digest, error) {
	now := time.Now()
	since := now.Add(-digestFirstWindow)
	last, err := latestDigest(ctx, a.pool, ag.TenantID, ag.UserID)
	if err != nil {
		return nil, err
	}
	if last != nil {
		since = last.WindowEnd
	}
	if floor := now.Add(-digestMaxWindow); since.Before(floor) {
		since = floor
	}
	report, err := a.svc.signalReport(ctx, ag, since, now)
	if err != nil {
		return nil, err
	}
	if report.Runs-report.LiveRuns < digestMinRuns {
		return nil, nil //nolint:nilnil // too little to review is not an error
	}
	d := &Digest{
		AgentUserID: ag.UserID, AgentName: ag.Name, WindowStart: since, WindowEnd: now, Stats: *report,
	}
	if err := a.askForProposals(ctx, ag, d); err != nil {
		return nil, err
	}
	return d, insertDigest(ctx, a.pool, ag.TenantID, d)
}

// askForProposals makes the one model call of a review and fills in the
// digest's observations and proposals from the answer.
func (a *AgentsApp) askForProposals(ctx context.Context, ag *Agent, d *Digest) error {
	detail, err := a.svc.detail(ctx, ag.TenantID, ag.UserID)
	if err != nil {
		return err
	}
	marker, err := dataMarker()
	if err != nil {
		return err
	}
	user := mustRender("user_review_digest.tmpl", map[string]any{
		"Name": ag.Name, "Model": ag.DefaultModel, "MaxTurns": ag.MaxTurnsPerRun, "MaxRuns": ag.MaxRunsPerTask,
		"Budget": ag.DailyBudgetUSD, "Tools": strings.Join(detail.Granted, ", "), "Roles": strings.Join(detail.Roles, ", "),
		"Charter": ag.Description,
		"Since":   d.WindowStart.UTC().Format("2006-01-02"), "Until": d.WindowEnd.UTC().Format("2006-01-02"),
		"Counts": services.FormatSignalCounts(d.Stats), "Marker": marker, "Notes": digestNotes(d.Stats.Notes, marker),
	})
	llm := a.agent.LLM()
	d.Model = anthropic.ModelSonnet()
	d.KeySource = string(llm.KeyInfo(ctx).Source)
	resp, err := llm.CreateMessage(ctx, &anthropic.Request{
		Model: d.Model, MaxTokens: digestMaxTokens,
		System: []anthropic.SystemBlock{{Type: "text", Text: mustRender("system_review_digest.tmpl",
			map[string]any{"MaxProposals": digestMaxProposals})}},
		Messages: []anthropic.Message{{Role: "user", Content: []anthropic.Content{{Type: "text", Text: user}}}},
		Tools:    []anthropic.Tool{{Name: digestToolName, Description: "Report the review.", InputSchema: digestSchema}},
	})
	if err != nil {
		return fmt.Errorf("asking for the review: %w", err)
	}
	d.CostUSD, _ = anthropic.EstimateCostOrMax(d.Model, resp.Usage)
	d.Observations, d.Proposals = parseReview(resp, detail)
	return nil
}

var digestSchema = services.PropsReq(map[string]any{
	"observations": services.Field("string", "Two to four sentences on how the agent did."),
	"proposals": map[string]any{
		"type": "array", "maxItems": digestMaxProposals,
		"items": services.PropsReq(map[string]any{
			"title": services.Field("string", "The change, in a few words."),
			"why":   services.Field("string", "The evidence for it."),
			"field": services.Field("string", "Optional: the one setting this changes."),
			"value": services.Field("string", "Optional: the new value for that setting."),
		}, "title", "why"),
	},
}, "observations", "proposals")

// dataMarker makes the line that fences run data in the prompt. It is
// random per call, so nothing inside the data can close the fence.
func dataMarker() (string, error) {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("making a data marker: %w", err)
	}
	return "=== run data " + hex.EncodeToString(raw) + " ===", nil
}

// digestNotes renders signal details for the prompt: quoted, clipped, on
// one line each, and with the fence marker removed should it appear.
func digestNotes(notes []services.SignalNote, marker string) []string {
	out := make([]string, 0, digestMaxNotes)
	for _, n := range notes {
		if len(out) == digestMaxNotes {
			break
		}
		text := strings.ReplaceAll(oneLine(n.Detail, digestNoteLen), marker, "")
		out = append(out, fmt.Sprintf("%s: %q", services.SignalLabel(n.Kind), text))
	}
	return out
}

// parseReview reads the model's answer: the propose_changes call, or the
// same JSON written as text. Anything else becomes observations with no
// proposals. Proposals are cut to the limit and checked (checkProposal).
func parseReview(resp *anthropic.Response, d *AgentDetail) (string, []Proposal) {
	var raw []byte
	for _, use := range resp.ToolUses() {
		if use.Name == digestToolName {
			raw, _ = json.Marshal(use.Input)
			break
		}
	}
	text := strings.TrimSpace(resp.TextContent())
	if raw == nil {
		if i, j := strings.Index(text, "{"), strings.LastIndex(text, "}"); i >= 0 && j > i {
			raw = []byte(text[i : j+1])
		}
	}
	var out struct {
		Observations string     `json:"observations"`
		Proposals    []Proposal `json:"proposals"`
	}
	if raw == nil || json.Unmarshal(raw, &out) != nil {
		return clip(text, 1200), []Proposal{}
	}
	proposals := make([]Proposal, 0, digestMaxProposals)
	for _, p := range out.Proposals {
		if len(proposals) == digestMaxProposals {
			break
		}
		if p, ok := checkProposal(p, d); ok {
			proposals = append(proposals, p)
		}
	}
	return clip(strings.TrimSpace(out.Observations), 1200), proposals
}

// checkProposal bounds a proposal and keeps its field and value only when
// they name a setting a review may touch with a value that setting can
// take. A proposal that fails that check is kept as advice in words. One
// with no title is dropped.
func checkProposal(p Proposal, d *AgentDetail) (Proposal, bool) {
	p.Title, p.Why = clip(oneLine(p.Title, 140), 140), clip(strings.TrimSpace(p.Why), 600)
	p.Field, p.Value = strings.TrimSpace(p.Field), strings.TrimSpace(seenText(p.Value))
	if p.Title == "" {
		return p, false
	}
	ok := false
	switch p.Field {
	case ProposalCharterAppend:
		p.Value = clip(p.Value, 1000)
		ok = p.Value != "" && len(d.Description)+len(p.Value)+2 <= maxDescriptionLen
	case ProposalMaxTurns:
		n, err := strconv.Atoi(p.Value)
		ok = err == nil && n >= 1 && n <= maxTurnsCeiling
	case ProposalMaxRuns:
		n, err := strconv.Atoi(p.Value)
		ok = err == nil && n >= 1 && n <= maxRunsCeiling
	case ProposalBudget:
		f, err := strconv.ParseFloat(strings.TrimPrefix(p.Value, "$"), 64)
		ok = err == nil && f >= 0 && f <= maxBudgetUSD
		p.Value = strings.TrimPrefix(p.Value, "$")
	case ProposalModel:
		ref, err := ParseModelRef(p.Value)
		if ok = err == nil; ok {
			p.Value = ref.String()
		}
	case ProposalRevokeTool:
		for _, t := range d.Granted {
			ok = ok || t == p.Value
		}
	}
	if !ok {
		p.Field, p.Value = "", ""
	}
	return p, true
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := s[:n]
	for len(cut) > 0 && cut[len(cut)-1]&0xC0 == 0x80 {
		cut = cut[:len(cut)-1]
	}
	if len(cut) > 0 && cut[len(cut)-1] >= 0xC0 {
		cut = cut[:len(cut)-1]
	}
	return cut + "…"
}

// fileDigestCard puts the pass's reviews on one briefing card for the
// admins and records the card on each review.
func (a *AgentsApp) fileDigestCard(ctx context.Context, tenant *models.Tenant, res *DigestResult) error {
	svc := cards.ServiceForGating()
	if svc == nil {
		return errors.New("cards app not initialised")
	}
	title := fmt.Sprintf("Agent review: %d agents", len(res.Digests))
	if len(res.Digests) == 1 {
		title = "Agent review: " + res.Digests[0].AgentName
	}
	card, err := svc.CreateSystemBriefing(ctx, tenant.ID, cards.CardCreateInput{
		Kind: cards.CardKindBriefing, Title: title, Body: a.digestCardBody(tenant, res.Digests),
		RoleScopes: []string{models.RoleAdmin},
		Briefing:   &cards.BriefingCreateInput{Severity: cards.BriefingSeverityInfo},
	})
	if err != nil {
		return fmt.Errorf("filing the agent review card: %w", err)
	}
	res.CardID = &card.ID
	ids := make([]uuid.UUID, 0, len(res.Digests))
	for i := range res.Digests {
		res.Digests[i].CardID = &card.ID
		ids = append(ids, res.Digests[i].ID)
	}
	if _, err := a.pool.Exec(ctx, `UPDATE agent_review_digests SET card_id = $3 WHERE tenant_id = $1 AND id = ANY($2)`,
		tenant.ID, ids, card.ID); err != nil {
		slog.Warn("recording the agent review card", "tenant_id", tenant.ID, "error", err)
	}
	return nil
}

func (a *AgentsApp) digestCardBody(tenant *models.Tenant, digests []Digest) string {
	var b strings.Builder
	b.WriteString("What each agent's runs led to since its last review, and what might be worth changing. Nothing here has been changed: open a proposal to look at it as an edit, and save it only if you agree.\n")
	for i := range digests {
		d := &digests[i]
		fmt.Fprintf(&b, "\n**%s**: %d runs, $%.2f", d.AgentName, d.Stats.Runs, d.Stats.CostUSD)
		if rate, answered, ok := d.Stats.RejectionRate(); ok {
			fmt.Fprintf(&b, ", %.0f%% of %d cards declined", rate*100, answered)
		}
		b.WriteString("\n")
		if d.Observations != "" {
			b.WriteString(d.Observations + "\n")
		}
		if len(d.Proposals) == 0 {
			b.WriteString("No changes proposed.\n")
		}
		for n, p := range d.Proposals {
			fmt.Fprintf(&b, "%d. **%s**: %s", n+1, p.Title, p.Why)
			if link := a.proposalLink(tenant, d, n); link != "" {
				label := "Look at it in the console"
				if p.Field != "" {
					label = "Open as an edit"
				}
				fmt.Fprintf(&b, " [%s](%s)", label, link)
			}
			b.WriteString("\n")
			if p.Field != "" {
				// What saving it would change, in full: a person decides
				// on what they have read, not on the title.
				fmt.Fprintf(&b, "Proposed change to %s:\n%s\n", p.Field, fenced(p.Value))
			}
		}
	}
	return b.String()
}

// seenText drops what a reader cannot see in a proposal's value:
// invisible and direction-changing characters and control characters
// other than line feed and tab.
func seenText(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), unicode.Is(unicode.Zl, r), unicode.Is(unicode.Zp, r):
			return -1
		}
		return r
	}, s)
}

// fenced quotes text in a code fence longer than any run of backticks
// in it, so it shows exactly as it is and cannot close its own fence.
func fenced(s string) string {
	longest, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", max(3, longest+1))
	return fence + "\n" + strings.TrimRight(s, "\n") + "\n" + fence
}

// proposalLink is the console address that opens a proposal beside the
// agent it is about. Empty when Kit does not know its own address.
func (a *AgentsApp) proposalLink(tenant *models.Tenant, d *Digest, n int) string {
	if a.baseURL == "" {
		return ""
	}
	return fmt.Sprintf("%s/%s/web/admin/agents/%s?review=%s&proposal=%d",
		strings.TrimRight(a.baseURL, "/"), tenant.Slug, d.AgentUserID, d.ID, n)
}
