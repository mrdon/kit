package agents

// Configuration history. Every change to what an agent is (charter, model,
// limits, roles, tools, schedules, on or off) writes one row holding the
// whole configuration afterwards, so any two can be compared and an old
// one put back. The row is written by the service method that made the
// change, whichever surface called it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// Where a change was made, recorded on its version.
const (
	SourceKit     = "kit"     // a tool call in Kit's own loop (Slack, chat)
	SourceMCP     = "mcp"     // a tool call over MCP
	SourceConsole = "console" // the web console
	SourceRestore = "restore" // putting an old version back
	SourceSystem  = "system"  // Kit itself
)

const maxNoteLen = 500

type changeKey struct{}

// changeInfo rides on the context from the surface to the service: where
// the change came from, the note the person gave, and whether an outer
// operation will write the one version for several inner changes.
type changeInfo struct {
	source string
	note   string
	batch  bool
}

func changeFrom(ctx context.Context) changeInfo {
	info, _ := ctx.Value(changeKey{}).(changeInfo)
	return info
}

// WithChangeSource marks where a configuration change is being made.
func WithChangeSource(ctx context.Context, source string) context.Context {
	info := changeFrom(ctx)
	info.source = source
	return context.WithValue(ctx, changeKey{}, info)
}

// WithChangeNote attaches the person's note to the version a change writes.
func WithChangeNote(ctx context.Context, note string) context.Context {
	info := changeFrom(ctx)
	info.note = strings.TrimSpace(note)
	if len(info.note) > maxNoteLen {
		info.note = info.note[:maxNoteLen]
	}
	return context.WithValue(ctx, changeKey{}, info)
}

// asBatch makes the changes made under ctx write no version of their own:
// the caller writes one for all of them when it is done.
func asBatch(ctx context.Context) context.Context {
	info := changeFrom(ctx)
	info.batch = true
	return context.WithValue(ctx, changeKey{}, info)
}

// ConfigVersion is one agent_config_versions row.
type ConfigVersion struct {
	ID            uuid.UUID
	Version       int
	Config        services.AgentConfig
	Summary       string
	Note          string
	Source        string
	ChangedBy     *uuid.UUID
	ChangedByName string
	RestoredFrom  *int
	CreatedAt     time.Time
}

// snapshot reads an agent's whole configuration as it stands.
func (s *AgentService) snapshot(ctx context.Context, tenantID, agentID uuid.UUID) (services.AgentConfig, error) {
	var cfg services.AgentConfig
	a, err := getAgent(ctx, s.pool, tenantID, agentID)
	if err != nil {
		return cfg, err
	}
	if a == nil {
		return cfg, ErrAgentNotFound
	}
	_, roles, err := agentRoles(ctx, s.pool, tenantID, agentID)
	if err != nil {
		return cfg, err
	}
	tools, err := listGrantedTools(ctx, s.pool, tenantID, agentID)
	if err != nil {
		return cfg, err
	}
	jobs, err := models.ListAgentCronJobs(ctx, s.pool, tenantID, &agentID)
	if err != nil {
		return cfg, err
	}
	cfg = services.AgentConfig{
		Name: a.Name, Charter: a.Description, Model: a.DefaultModel, IconEmoji: a.IconEmoji,
		HomeChannel: a.HomeChannel, Enabled: a.Enabled, MaxTurnsPerRun: a.MaxTurnsPerRun,
		MaxRunsPerTask: a.MaxRunsPerTask, DailyBudgetUSD: a.DailyBudgetUSD,
		Roles: roles, Tools: tools,
	}
	for i := range jobs {
		sc := scheduleFromJob(&jobs[i], a.Name)
		cfg.Schedules = append(cfg.Schedules, services.AgentConfigSchedule{
			ID: sc.ID.String(), Name: sc.Name, CronExpr: sc.CronExpr,
			Instructions: sc.Instructions, Subjects: sc.Subjects, Paused: sc.Paused,
		})
	}
	return normalConfig(cfg), nil
}

// normalConfig sorts the lists and makes empty ones non-nil, so two
// configurations compare equal whichever way they were built and encode
// as [] rather than null.
func normalConfig(cfg services.AgentConfig) services.AgentConfig {
	cfg.Roles = append([]string{}, cfg.Roles...)
	cfg.Tools = append([]string{}, cfg.Tools...)
	slices.Sort(cfg.Roles)
	slices.Sort(cfg.Tools)
	if cfg.Schedules == nil {
		cfg.Schedules = []services.AgentConfigSchedule{}
	}
	return cfg
}

// recordVersion writes a version for a change that has just been made,
// unless an outer operation is going to write one for a batch. The change
// is already saved when this runs, so a failure here is reported as that:
// the next version written will still hold everything.
func (s *AgentService) recordVersion(ctx context.Context, c *services.Caller, agentID uuid.UUID) error {
	if changeFrom(ctx).batch {
		return nil
	}
	_, err := s.writeVersion(ctx, c, agentID, nil)
	return err
}

// writeVersion snapshots the agent and adds a version if anything differs
// from the last one. It returns nil when nothing does. Writers for one
// agent are serialised on its profile row.
func (s *AgentService) writeVersion(ctx context.Context, c *services.Caller, agentID uuid.UUID, restoredFrom *int) (*ConfigVersion, error) {
	info := changeFrom(ctx)
	var out *ConfigVersion
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var locked bool
		err := tx.QueryRow(ctx, `SELECT true FROM agent_profiles WHERE tenant_id = $1 AND user_id = $2 FOR UPDATE`,
			c.TenantID, agentID).Scan(&locked)
		if err != nil {
			return fmt.Errorf("locking agent for its history: %w", err)
		}
		cfg, err := s.snapshot(ctx, c.TenantID, agentID)
		if err != nil {
			return err
		}
		last, err := latestVersion(ctx, tx, c.TenantID, agentID)
		if err != nil {
			return err
		}
		v := &ConfigVersion{Version: 1, Config: cfg, Summary: "created", Note: info.note, Source: info.source, RestoredFrom: restoredFrom}
		if c.UserID != uuid.Nil {
			v.ChangedBy = &c.UserID
		}
		if last != nil {
			if reflect.DeepEqual(last.Config, cfg) {
				return nil
			}
			v.Version = last.Version + 1
			v.Summary = services.SummarizeConfigChanges(services.DiffAgentConfig(last.Config, cfg))
			if restoredFrom != nil {
				v.Summary = fmt.Sprintf("restored v%d: %s", *restoredFrom, v.Summary)
			}
		}
		if err := insertVersion(ctx, tx, c.TenantID, agentID, v); err != nil {
			return err
		}
		out = v
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("the change was saved, but its history entry was not: %w", err)
	}
	return out, nil
}

// onRolesChanged is services.OnAgentRolesChanged: a role given to or taken
// from an agent outside the agents tools (assign_role, the roles page)
// is a configuration change like any other.
func (s *AgentService) onRolesChanged(ctx context.Context, c *services.Caller, agentID uuid.UUID) error {
	a, err := getAgent(ctx, s.pool, c.TenantID, agentID)
	if err != nil || a == nil || a.DeletedAt != nil {
		return err
	}
	return s.recordVersion(ctx, c, agentID)
}

// ListVersions returns an agent's configuration history, newest first.
// Admin only.
func (s *AgentService) ListVersions(ctx context.Context, c *services.Caller, ref string) (*Agent, []ConfigVersion, error) {
	a, err := s.resolveForAdmin(ctx, c, ref)
	if err != nil {
		return nil, nil, err
	}
	versions, err := listVersions(ctx, s.pool, c.TenantID, a.UserID)
	return a, versions, err
}

// ErrVersionNotFound is returned for a version number an agent has none of.
var ErrVersionNotFound = errors.New("no such version; get_config_history lists the ones there are")

// GetVersion returns one version and what it changed from the one before.
// Admin only.
func (s *AgentService) GetVersion(ctx context.Context, c *services.Caller, ref string, version int) (*Agent, *ConfigVersion, []services.ConfigChange, error) {
	a, err := s.resolveForAdmin(ctx, c, ref)
	if err != nil {
		return nil, nil, nil, err
	}
	v, err := getVersion(ctx, s.pool, c.TenantID, a.UserID, version)
	if err != nil {
		return nil, nil, nil, err
	}
	if v == nil {
		return nil, nil, nil, ErrVersionNotFound
	}
	var changes []services.ConfigChange
	if version > 1 {
		prev, err := getVersion(ctx, s.pool, c.TenantID, a.UserID, version-1)
		if err != nil {
			return nil, nil, nil, err
		}
		if prev != nil {
			changes = services.DiffAgentConfig(prev.Config, v.Config)
		}
	}
	return a, v, changes, nil
}

func versionView(v *ConfigVersion) services.AgentVersionView {
	out := services.AgentVersionView{
		Version: v.Version, At: v.CreatedAt, By: v.ChangedByName, Source: v.Source,
		Note: v.Note, Summary: v.Summary,
	}
	if v.RestoredFrom != nil {
		out.RestoredFrom = *v.RestoredFrom
	}
	return out
}

func decodeConfig(raw []byte) (services.AgentConfig, error) {
	var cfg services.AgentConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("decoding stored configuration: %w", err)
	}
	return normalConfig(cfg), nil
}
