package menu

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/console"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/prompts"
)

// Drafting a beer description from a few words.
//
// Staff type what they know ("hazy, mango, soft, brewed for the Broncos")
// and get a description in the house style back in the box, unsaved. The
// house style is taught by example: the prompt carries the descriptions
// staff already wrote, so the drafts follow whatever the menu reads like
// today rather than a style guide nobody keeps current. Asking again sends
// the earlier drafts too, with an instruction to differ from them, which is
// what makes a second click worth pressing.
//
// One Sonnet call per click, made by a person, and nothing is stored: the
// draft only reaches paper when someone presses Save on the notes page.

//go:embed prompts/*.tmpl
var promptFS embed.FS

var promptSet = prompts.MustParse(promptFS, "prompts/*.tmpl")

const (
	// maxExamples bounds the house descriptions sent as the style guide.
	maxExamples = 12
	// maxPrevious bounds the earlier drafts sent to be differed from.
	maxPrevious = 5
	// describeMaxTokens is generous for a paragraph and caps a runaway.
	describeMaxTokens = 400
)

// ErrNoModel reports a workspace with no model configured.
var ErrNoModel = errors.New("the model is not configured")

// ConfigureLLM gives the menu app the model it drafts descriptions with.
// Nil leaves drafting switched off.
func ConfigureLLM(llm anthropic.Sender) {
	if instance == nil {
		return
	}
	instance.llm = llm
}

// describeSystem and describeUser fill the two prompt templates.
type describeSystem struct {
	Examples []string
	Words    int
}

type describeUser struct {
	Name, Style, ABV, Note string
	Previous               []string
}

type draftNoteRequest struct {
	Name     string   `json:"name"`
	Style    string   `json:"style"`
	ABV      string   `json:"abv"`
	Note     string   `json:"note"`
	Previous []string `json:"previous"`
}

func registerDescribeRoutes(mux apps.Mux, a *App) {
	mux.Handle("POST /{slug}/api/menu/print/notes/draft",
		console.RequireCapAdmin(a.pool, a.signer, auth.CapMenuPrint, a.handleDraftNote))
}

func (a *App) handleDraftNote(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tenant := auth.TenantFromContext(ctx)
	var req draftNoteRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "could not read the request"})
		return
	}
	text, err := a.draftNote(ctx, tenant.ID, req)
	switch {
	case errors.Is(err, ErrPayloadInvalid):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": userMessage(err)})
	case errors.Is(err, ErrNoModel):
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "drafting is not set up on this server"})
	case err != nil:
		slog.Error("drafting a beer description", "tenant_id", tenant.ID, "beer", req.Name, "error", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "the draft did not come back; try again"})
	default:
		writeJSON(w, http.StatusOK, map[string]string{"text": text})
	}
}

// draftNote asks the model for one description of the beer.
func (a *App) draftNote(ctx context.Context, tenantID uuid.UUID, req draftNoteRequest) (string, error) {
	if a.llm == nil {
		return "", ErrNoModel
	}
	if strings.TrimSpace(req.Name) == "" {
		return "", fmt.Errorf("%w: which beer?", ErrPayloadInvalid)
	}
	state, err := LoadPrintState(ctx, a.pool, tenantID)
	if err != nil {
		return "", err
	}
	examples := houseExamples(state, req.Name)
	system, err := prompts.Render(promptSet, "system_describe.tmpl", describeSystem{
		Examples: examples,
		Words:    typicalWords(examples),
	})
	if err != nil {
		return "", fmt.Errorf("rendering the describe prompt: %w", err)
	}
	user, err := prompts.Render(promptSet, "user_describe.tmpl", describeUser{
		Name:     strings.TrimSpace(req.Name),
		Style:    strings.TrimSpace(req.Style),
		ABV:      strings.TrimSpace(req.ABV),
		Note:     strings.TrimSpace(req.Note),
		Previous: lastNonEmpty(req.Previous, maxPrevious),
	})
	if err != nil {
		return "", fmt.Errorf("rendering the describe request: %w", err)
	}
	resp, err := a.llm.CreateMessage(ctx, &anthropic.Request{
		Model:     anthropic.ModelSonnet(),
		MaxTokens: describeMaxTokens,
		System:    []anthropic.SystemBlock{{Type: "text", Text: system}},
		Messages: []anthropic.Message{{Role: "user", Content: []anthropic.Content{
			{Type: "text", Text: user},
		}}},
	})
	if err != nil {
		return "", fmt.Errorf("asking the model: %w", err)
	}
	text := tidyDraft(resp.TextContent())
	if text == "" {
		return "", errors.New("the model returned no description")
	}
	return text, nil
}

// houseExamples picks the style guide: descriptions staff wrote first, then
// stored ones, skipping the beer being described so a redraft is not
// steered by its own old copy. Sorted, so the same menu sends the same
// prompt.
func houseExamples(state *PrintState, skip string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(m map[string]string) {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := strings.TrimSpace(m[k])
			if v == "" || seen[v] || sameBeer(k, skip) || len(out) >= maxExamples {
				continue
			}
			seen[v] = true
			out = append(out, v)
		}
	}
	add(state.Config.Notes)
	add(state.Notes)
	return out
}

// typicalWords is the median length of the examples, so the draft fits the
// space the menu's layout gives every other beer.
func typicalWords(examples []string) int {
	if len(examples) == 0 {
		return 25
	}
	n := make([]int, len(examples))
	for i, e := range examples {
		n[i] = len(strings.Fields(e))
	}
	sort.Ints(n)
	return n[len(n)/2]
}

func lastNonEmpty(list []string, limit int) []string {
	var out []string
	for _, s := range list {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// tidyDraft strips what a model sometimes wraps a reply in: quotes, and
// em dashes the prompt asked it not to use.
func tidyDraft(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "\"“”")
	s = strings.ReplaceAll(s, " — ", ", ")
	s = strings.ReplaceAll(s, "—", ", ")
	return strings.TrimSpace(s)
}
