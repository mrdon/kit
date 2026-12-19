package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mrdon/kit/internal/sandbox/proto"
	"github.com/mrdon/kit/internal/services"
)

// runnerTools is the shared metadata for the agent and MCP surfaces. Both
// parse the same argument structs below and return the same text.
var runnerTools = []services.ToolMeta{
	{
		Name: "create_runner_registration_token",
		Description: "Create a single-use registration token for a new sandbox runner (kit-runner on a spare Linux machine " +
			"this workspace owns, where agent code runs). The token expires in one hour and can register one runner. " +
			"Returns the token and the install command to run on that machine.",
		AdminOnly: true,
		Schema: services.Props(map[string]any{
			"name":         services.Field("string", "Name for the runner, e.g. 'office-1'. Lowercase letters, digits and dashes. Generated if omitted."),
			"max_sessions": services.Field("integer", "How many sandbox sessions it may run at once (default 2)."),
			"labels":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional labels."},
		}),
	},
	{
		Name:        "list_runners",
		Description: "List this workspace's sandbox runners: name, host, version, whether each is online, and open sessions.",
		AdminOnly:   true,
		Schema:      services.Props(map[string]any{}),
	},
	{
		Name: "revoke_runner",
		Description: "Revoke sandbox runners. Pass runner (a name or id) to cut one off: its key stops working and its " +
			"connection is closed. Or pass scope: 'registrations' cancels unused registration tokens so no new runner can " +
			"join; 'all' also revokes and disconnects every runner in the workspace.",
		AdminOnly: true,
		Schema: services.Props(map[string]any{
			"runner": services.Field("string", "Name or id of one runner to revoke."),
			"scope":  map[string]any{"type": "string", "enum": []string{ScopeRegistrations, ScopeAll}, "description": "Revoke across the workspace instead of one runner."},
		}),
	},
}

// createTokenArgs is the input of create_runner_registration_token.
type createTokenArgs struct {
	Name        string   `json:"name"`
	MaxSessions int      `json:"max_sessions"`
	Labels      []string `json:"labels"`
}

// revokeArgs is the input of revoke_runner.
type revokeArgs struct {
	Runner string `json:"runner"`
	Scope  string `json:"scope"`
}

// parseArgs decodes tool input; empty input is the zero value.
func parseArgs[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(raw) == 0 {
		return v, nil
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, fmt.Errorf("parsing arguments: %w", err)
	}
	return v, nil
}

// InstallCommand is the one-liner to run on the machine being added.
// uname -m picks the architecture; Kit accepts x86_64 and aarch64 for it.
func InstallCommand(baseURL, token string) string {
	base := strings.TrimRight(baseURL, "/")
	return fmt.Sprintf(`curl -fsSL -o kit-runner "%s%s?arch=$(uname -m)" && chmod +x kit-runner && sudo ./kit-runner install --url %s --token %s`,
		base, proto.PathBinary, base, token)
}

// toolCreateToken runs create_runner_registration_token for either surface.
func (s *Service) toolCreateToken(ctx context.Context, c *services.Caller, raw json.RawMessage) (string, error) {
	args, err := parseArgs[createTokenArgs](raw)
	if err != nil {
		return "", err
	}
	reg, err := s.CreateRegistrationToken(ctx, c, NewRunner(args))
	if errors.Is(err, errNameTaken) {
		return "A runner named '" + strings.ToLower(strings.TrimSpace(args.Name)) + "' already exists. Pick another name, or revoke that one first.", nil
	}
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Registration token for runner '%s' (up to %d sessions). It works once and expires in one hour.\n\n",
		reg.Runner.Name, reg.Runner.MaxSessions)
	fmt.Fprintf(&b, "Token: %s\n\nOn the machine, run:\n%s\n", reg.Token, InstallCommand(s.opts.BaseURL, reg.Token))
	b.WriteString("\nNo sudo? Replace 'sudo ./kit-runner install' with './kit-runner install --user'.")
	if s.presence == nil {
		b.WriteString("\n\nNote: this Kit has no REDIS_URL, so runners cannot connect yet.")
	}
	return b.String(), nil
}

// toolList runs list_runners for either surface.
func (s *Service) toolList(ctx context.Context, c *services.Caller) (string, error) {
	runners, err := s.List(ctx, c)
	if err != nil {
		return "", err
	}
	return FormatRunners(runners), nil
}

// FormatRunners renders a runner listing.
func FormatRunners(runners []RunnerStatus) string {
	if len(runners) == 0 {
		return "No sandbox runners yet. Create a registration token to add one."
	}
	var b strings.Builder
	b.WriteString("Sandbox runners:\n")
	for _, r := range runners {
		fmt.Fprintf(&b, "- %s: %s", r.Name, r.State)
		switch r.State {
		case "online":
			fmt.Fprintf(&b, ", %d/%d sessions", r.Sessions, r.MaxSessions)
			if r.Limits == "none" {
				b.WriteString(", NO resource limits")
			}
			if r.RootMode == "host" {
				b.WriteString(", host-root (dev mode)")
			}
		case "offline":
			if r.LastSeenAt != nil {
				fmt.Fprintf(&b, ", last seen %s", r.LastSeenAt.UTC().Format(time.RFC3339))
			}
		case "pending":
			fmt.Fprintf(&b, ", token expires %s", r.TokenExpiresAt.UTC().Format(time.RFC3339))
		}
		if r.Hostname != "" {
			fmt.Fprintf(&b, " (host %s, version %s)", r.Hostname, r.Version)
		}
		fmt.Fprintf(&b, " [id %s]\n", r.ID)
	}
	return b.String()
}

// toolRevoke runs revoke_runner for either surface.
func (s *Service) toolRevoke(ctx context.Context, c *services.Caller, raw json.RawMessage) (string, error) {
	args, err := parseArgs[revokeArgs](raw)
	if err != nil {
		return "", err
	}
	switch {
	case args.Runner != "" && args.Scope != "":
		return "Pass either runner or scope, not both.", nil
	case args.Runner != "":
		r, err := s.Revoke(ctx, c, args.Runner)
		if errors.Is(err, ErrNoSuchRunner) {
			return "No runner named '" + args.Runner + "'. Use list_runners to see them.", nil
		}
		if err != nil {
			return "", err
		}
		return "Runner '" + r.Name + "' revoked. Its key no longer works and its connection is closed.", nil
	case args.Scope != "":
		n, err := s.RevokeScope(ctx, c, args.Scope)
		if err != nil {
			return "", err
		}
		if args.Scope == ScopeRegistrations {
			return fmt.Sprintf("Cancelled %d unused registration(s). Connected runners are untouched.", n), nil
		}
		return fmt.Sprintf("Revoked %d runner(s) and cancelled all unused registrations.", n), nil
	default:
		return "Pass runner (a name or id) or scope ('registrations' or 'all').", nil
	}
}
