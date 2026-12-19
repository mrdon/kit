package agents

import (
	"fmt"
	"strings"

	"github.com/mrdon/kit/internal/anthropic"
)

// DefaultModelRef is the model a new agent runs on.
const DefaultModelRef = "anthropic:sonnet"

// providerAnthropic is the only provider there is so far. The ref format
// names it anyway so a second one doesn't need a data migration.
const providerAnthropic = "anthropic"

// ModelRef is a parsed "provider:model" reference.
type ModelRef struct {
	Provider string
	// Model is the tier name ("sonnet") or a literal model ID.
	Model string
}

// ParseModelRef parses a model reference such as "anthropic:sonnet". A
// bare "sonnet" means the default provider. An unknown provider is an
// error, which is what refuses it when an agent is saved.
func ParseModelRef(ref string) (ModelRef, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ModelRef{}, fmt.Errorf("model is empty; use something like %q", DefaultModelRef)
	}
	provider, model, found := strings.Cut(ref, ":")
	if !found {
		provider, model = providerAnthropic, ref
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	model = strings.TrimSpace(model)
	if provider != providerAnthropic {
		return ModelRef{}, fmt.Errorf("unknown model provider %q; only %q is supported", provider, providerAnthropic)
	}
	if model == "" {
		return ModelRef{}, fmt.Errorf("model %q names no model; use something like %q", ref, DefaultModelRef)
	}
	return ModelRef{Provider: provider, Model: model}, nil
}

// String renders the canonical "provider:model" form.
func (m ModelRef) String() string { return m.Provider + ":" + m.Model }

// ModelID resolves the reference to the ID sent to the API. Tier names
// follow whatever release Kit currently maps them to; anything else is
// taken as a literal model ID.
func (m ModelRef) ModelID() string {
	switch strings.ToLower(m.Model) {
	case "haiku":
		return anthropic.ModelHaiku()
	case "sonnet":
		return anthropic.ModelSonnet()
	case "opus":
		return anthropic.ModelOpus()
	}
	return m.Model
}
