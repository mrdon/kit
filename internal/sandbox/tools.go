package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/sandbox/proto"
	"github.com/mrdon/kit/internal/services"
)

// runnerTools is the shared metadata for the agent and MCP surfaces. Both
// parse the same argument structs below and return the same text.
var runnerTools = []services.ToolMeta{
	{
		Name: "add_runner",
		Description: "How to add a sandbox runner (kit-runner on a spare Linux machine this workspace owns, where agent " +
			"code runs). Returns the link to the console's Sandbox runners page, where an admin creates the single-use " +
			"registration token and copies the install command. The token is a credential, so it is only ever shown " +
			"there: this tool cannot create or reveal one.",
		AdminOnly: true,
		Schema:    services.Props(map[string]any{}),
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
// The token is piped in on standard input (printf is a shell builtin), so
// it is never an argument of a process other users of the machine can list.
func InstallCommand(baseURL, token string) string {
	base := strings.TrimRight(baseURL, "/")
	return fmt.Sprintf(`curl -fsSL -o kit-runner "%s%s?arch=$(uname -m)" && chmod +x kit-runner && printf %%s '%s' | sudo ./kit-runner install --url %s --token-file -`,
		base, proto.PathBinary, token, base)
}

// toolAddRunner runs add_runner for either surface. It deliberately
// mints nothing: a registration token in a tool result would sit in the
// conversation transcript and in session_events in plaintext. The console
// page shows it once, to the admin, over their own session.
func (s *Service) toolAddRunner(ctx context.Context, c *services.Caller) (string, error) {
	if err := requireAdmin(c); err != nil {
		return "", err
	}
	tenant, err := models.GetTenantByID(ctx, s.pool, c.TenantID)
	if err != nil || tenant == nil {
		return "", fmt.Errorf("loading workspace: %w", err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "To add a sandbox runner, open %s and choose \"Add a runner\".\n\n", RunnersPageURL(s.opts.BaseURL, tenant.Slug))
	b.WriteString("That page creates a registration token (single use, valid for one hour) and shows the command to run on the machine. ")
	b.WriteString("The token is shown only there, never in chat. Afterwards, list_runners shows whether the runner came online.")
	if s.presence == nil {
		b.WriteString("\n\nNote: this Kit has no REDIS_URL, so runners cannot connect yet.")
	}
	return b.String(), nil
}

// RunnersPageURL is the console page where runners are added.
func RunnersPageURL(baseURL, slug string) string {
	return strings.TrimRight(baseURL, "/") + "/" + slug + "/web/admin/runners"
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
		return "No sandbox runners yet. Use add_runner to see how to add one."
	}
	var b strings.Builder
	b.WriteString("Sandbox runners:\n")
	for _, r := range runners {
		fmt.Fprintf(&b, "- %s: %s", r.Name, r.State)
		switch r.State {
		case StateOnline:
			fmt.Fprintf(&b, ", %d/%d sessions", r.Sessions, r.MaxSessions)
			if r.RootMode == "host" {
				b.WriteString(", host-root (dev mode)")
			}
			switch {
			case r.Limits == "systemd":
			case r.RootMode == "host":
				b.WriteString(", NO resource limits")
			case r.Limits == "none":
				b.WriteString(", NOT USED: it cannot limit a session's memory and CPU (run it as the installed service)")
			}
		case StateUnknown:
			b.WriteString(" (Kit could not check which runners are connected; try again shortly)")
			fallthrough
		case StateOffline:
			if r.LastSeenAt != nil {
				fmt.Fprintf(&b, ", last seen %s", r.LastSeenAt.UTC().Format(time.RFC3339))
			}
		case "pending":
			fmt.Fprintf(&b, ", token expires %s", r.TokenExpiresAt.UTC().Format(time.RFC3339))
		}
		if r.Hostname != "" {
			// Both come from the runner; safeLabel keeps them to the
			// characters of a hostname and a version.
			fmt.Fprintf(&b, " (host %s, version %s)", safeLabel(r.Hostname, proto.MaxHostnameBytes), safeLabel(r.Version, proto.MaxVersionBytes))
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
