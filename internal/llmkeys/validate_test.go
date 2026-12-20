package llmkeys_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/llmkeys"
)

func TestValidateKey(t *testing.T) {
	api := newFakeAPI(t)
	llm := anthropic.NewClientAt(globalKey, api.srv.URL)
	const (
		revoked = "sk-ant-api03-fake-revoked-9999"
		flaky   = "sk-ant-api03-fake-flaky-8888"
	)
	api.setStatus(revoked, http.StatusUnauthorized)
	api.setStatus(flaky, http.StatusInternalServerError)

	cases := []struct {
		name     string
		key      string
		wantErr  string // substring of the message; "" means accepted
		wantLive bool   // whether Anthropic should have been asked
	}{
		{"classic api key", "sk-ant-api03-fake-good-7777", "", true},
		// The owner's real key starts sk-ant-usr: the prefix alone must
		// not decide.
		{"user-scoped api key", "sk-ant-usr-fake-good-6666", "", true},
		{"any other sk-ant key that works", "sk-ant-admin-fake-5555", "", true},
		{"surrounding whitespace", "  sk-ant-usr-fake-good-6666\n", "", true},
		{"subscription oauth token", "sk-ant-oat01-fake-subscription-4444", "Anthropic's terms", false},
		{"not an anthropic key", "sk-proj-fake-openai-3333", "start with sk-ant-", false},
		{"empty", "   ", "Enter the API key", false},
		{"rejected by anthropic", revoked, "did not accept", true},
		{"anthropic unreachable", flaky, "couldn't reach Anthropic", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			trimmed := strings.TrimSpace(tc.key)
			before := api.calls(trimmed)
			err := llmkeys.ValidateKey(context.Background(), llm, tc.key)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("want accepted, got %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("err = %v, want it to mention %q", err, tc.wantErr)
			}
			if err != nil && trimmed != "" && strings.Contains(err.Error(), trimmed) {
				t.Errorf("the message leaked the key: %v", err)
			}
			asked := api.calls(trimmed) - before
			if tc.wantLive && asked != 1 {
				t.Errorf("Anthropic was asked %d times with the candidate key, want 1", asked)
			}
			if !tc.wantLive && trimmed != "" && asked != 0 {
				t.Errorf("a key refused on its shape should never be sent to Anthropic (sent %d times)", asked)
			}
		})
	}
	if n := api.calls(globalKey); n != 0 {
		t.Errorf("validation must check the candidate key, not the global one (%d global requests)", n)
	}
	if err := llmkeys.ValidateKey(context.Background(), llm, "sk-ant-oat01-x"); !errors.Is(err, llmkeys.ErrSubscriptionToken) {
		t.Errorf("oauth refusal should be ErrSubscriptionToken, got %v", err)
	}
	if !strings.Contains(llmkeys.ErrSubscriptionToken.Error(), "https://code.claude.com/docs/en/legal-and-compliance") {
		t.Error("the refusal should cite Anthropic's terms")
	}
	if err := llmkeys.ValidateKey(context.Background(), nil, "sk-ant-api03-fake"); err == nil {
		t.Error("with nothing to check a key against, nothing may be accepted")
	}
}
