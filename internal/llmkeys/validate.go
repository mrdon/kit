package llmkeys

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/mrdon/kit/internal/anthropic"
)

// KeyChecker is the one live call validation makes; *anthropic.Client
// satisfies it.
type KeyChecker interface {
	CheckKey(ctx context.Context, key string) error
}

const (
	keyPrefix   = "sk-ant-"
	oauthPrefix = "sk-ant-oat"
)

// Refusal is why a key was not accepted, written as sentences for the
// admin on the setup page (which is why it is not an errors.New string).
// It never contains the key.
type Refusal string

func (r Refusal) Error() string { return string(r) }

// ErrSubscriptionToken is the refusal for a Claude subscription token.
const ErrSubscriptionToken = Refusal(
	"That is a Claude subscription sign-in token (sk-ant-oat…), not an API key. Anthropic's terms don't allow a " +
		"product like Kit to run on Pro, Max or Team subscription credentials " +
		"(https://code.claude.com/docs/en/legal-and-compliance). Create an API key in the Claude Console instead; " +
		"Max and Team plans include API credits you can claim there.")

// ValidateKey decides whether key may be stored: it must look like an
// Anthropic key, must not be a subscription OAuth token, and Anthropic
// must accept it right now. The error text is shown to the admin on the
// setup page and never contains the key. The prefix check is deliberately
// loose (any sk-ant- key that isn't sk-ant-oat): Anthropic issues working
// API keys under more than one prefix.
func ValidateKey(ctx context.Context, checker KeyChecker, key string) error {
	key = strings.TrimSpace(key)
	switch {
	case key == "":
		return Refusal("Enter the API key.")
	case strings.HasPrefix(key, oauthPrefix):
		return ErrSubscriptionToken
	case !strings.HasPrefix(key, keyPrefix):
		return Refusal("That doesn't look like an Anthropic API key: they start with sk-ant-.")
	case checker == nil:
		return Refusal("Kit can't check keys with Anthropic right now, so nothing was saved.")
	}
	err := checker.CheckKey(ctx, key)
	if err == nil {
		return nil
	}
	var apiErr *anthropic.APIError
	if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden) {
		return Refusal("Anthropic did not accept that key. Check it was copied in full and is still active, then try again.")
	}
	// The error can't hold the key: it is sent in a header, never the URL.
	slog.Warn("llmkeys: could not check a new Anthropic key", "error", err)
	return Refusal("Kit couldn't reach Anthropic to check the key, so nothing was saved. Try again in a minute.")
}
