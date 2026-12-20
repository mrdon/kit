package services

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/filestore"
	"github.com/mrdon/kit/internal/gatecheck"
	"github.com/mrdon/kit/internal/tools/approval"
)

// PurgeFileTool is the metadata for purge_kept_file. It is not in
// FileTools: it is gated (tools.PolicyGate), so each surface registers it
// in its own way, and it has no Effect because no agent may be granted
// it.
var PurgeFileTool = ToolMeta{
	Name:      "purge_kept_file",
	AdminOnly: true,
	Description: "Remove a kept file for good: the file, every version of it and the space they take. There is no undo, " +
		"so this asks for approval first. With history_only, the file and its current version stay and only its older versions go. " +
		"Works on a deleted file by file_id (get_file_history shows it). Use delete_kept_file for an ordinary delete, which keeps 90 days of history. Admins only.",
	Schema: props(fileRefFields(map[string]any{
		"history_only": field("boolean", "Keep the file and its current version; remove only the older versions."),
	})),
}

// ErrNeedsApproval is returned by Purge when it is reached any other way
// than through an approved decision card.
var ErrNeedsApproval = errors.New("purging a kept file needs an approved decision card")

// Purge removes a file for good; see filestore.Store.Purge. Admins only.
//
// It is the operation behind a gated tool, so it guards itself: it runs
// only on a context carrying the approval token that tools.Registry
// attaches when a person has approved the tool's decision card. A call
// from anywhere else, an MCP handler or another package, is refused.
func (s *FileService) Purge(ctx context.Context, a FileActor, ref FileRef, historyOnly bool) (string, error) {
	cardID, _, ok := approval.FromCtx(ctx)
	if !ok {
		return "", ErrNeedsApproval
	}
	if !usable(a) || !a.Caller.IsAdmin || a.Caller.AgentUser {
		return "", ErrForbidden
	}
	// Only the card the registry's gate built counts: not one a caller
	// wrote with create_decision naming this tool.
	if err := gatecheck.Built(ctx, s.pool, a.Caller.TenantID, cardID, PurgeFileTool.Name); err != nil {
		return "", fmt.Errorf("%w: %w", ErrNeedsApproval, err)
	}
	if strings.TrimSpace(ref.FileID) != "" {
		if id, err := uuid.Parse(strings.TrimSpace(ref.FileID)); err == nil {
			if _, err := s.store.GetByID(ctx, a.Caller.TenantID, id); errors.Is(err, filestore.ErrFileNotFound) {
				// An approved card can be resolved twice (a retry after
				// a wedged resolve): the second finds the work done.
				return "That file is already gone.", nil
			}
		}
	}
	f, err := s.find(ctx, a, ref, true)
	if err != nil {
		return "", err
	}
	// An admin cannot read an agent's files about one person, and so
	// cannot name them here either: find refuses.
	label := s.newNamer(f.TenantID).scope(ctx, f.Scope)
	n, err := s.store.Purge(ctx, f.TenantID, f.ID, historyOnly)
	if err != nil {
		return "", notFound(err)
	}
	if historyOnly {
		return fmt.Sprintf("Removed %d old version(s) of %s (%s) for good. The file and its current version are untouched.", n, f.Path, label), nil
	}
	return fmt.Sprintf("Purged %s (%s): the file and its %d version(s) are gone for good.", f.Path, label, n), nil
}

// PurgeToolCall runs purge_kept_file. The agent registry calls it from
// the gated tool's handler; nothing else can make it do anything (see
// Purge).
func (s *FileService) PurgeToolCall(ctx context.Context, a FileActor, args map[string]any) (string, error) {
	ref := FileRef{
		FileID: argStr(args, "file_id"), Scope: argStr(args, "scope"), Agent: argStr(args, "agent"),
		User: argStr(args, "user"), Role: argStr(args, "role"), Path: argStr(args, "path"),
	}
	historyOnly, _ := args["history_only"].(bool)
	out, err := s.Purge(ctx, a, ref, historyOnly)
	if err != nil {
		return "", errors.New(fileToolError(err))
	}
	return out, nil
}

// DeleteRoleFiles soft-deletes the kept files of a role that is being
// deleted, so they do not live on in a scope nobody can list. They stay
// recoverable by an admin, by file id, for the usual 90 days.
func DeleteRoleFiles(ctx context.Context, s *FileService, c *Caller, roleID uuid.UUID) error {
	_, err := s.store.DeleteScope(ctx, c.TenantID, filestore.Scope{Kind: filestore.ScopeRole, ID: roleID}, &c.UserID)
	return err
}
