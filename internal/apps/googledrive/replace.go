package googledrive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/googlecalendar"
	"github.com/mrdon/kit/internal/filestore"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
	"github.com/mrdon/kit/internal/tools/approval"
)

// drive_replace is gated, and its upload (uploadStaged) is package-private:
// the tool's handler is the only caller, and the handler runs only on an
// approved card's replay. What gets uploaded is not read from the
// arguments or the workspace but from the stage made when the card was
// filed, found by the approved card's id.

type replaceInput struct {
	FileID     string `json:"file_id"`
	SourcePath string `json:"source_path"`
}

var extMimes = map[string]string{
	".pdf": "application/pdf", ".csv": "text/csv", ".txt": "text/plain", ".json": "application/json",
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".xlsx": exportMimes[exportXLSX], ".docx": exportMimes[exportDOCX],
}

// checkKind refuses an upload whose type plainly differs from the file it
// replaces: a PDF over a spreadsheet would corrupt it.
func checkKind(target *fileInfo, source string) error {
	want, ok := extMimes[strings.ToLower(path.Ext(source))]
	if !ok || target.MimeType == "" || target.MimeType == want {
		return nil
	}
	for _, known := range extMimes {
		if known == target.MimeType {
			return fmt.Errorf("%q is %s and %s looks like %s: replace a file with the same kind of file", target.Name, target.MimeType, source, want)
		}
	}
	return nil
}

// prepareReplace is the GatePrepare of drive_replace: it checks the call,
// stages the bytes and writes the card. Any refusal here means no card.
func (a *App) prepareReplace(ec *tools.ExecContext, input json.RawMessage) (tools.GatePlan, error) {
	var in replaceInput
	if err := json.Unmarshal(input, &in); err != nil {
		return tools.GatePlan{}, fmt.Errorf("parsing input: %w", err)
	}
	in.FileID, in.SourcePath = strings.TrimSpace(in.FileID), strings.TrimSpace(in.SourcePath)
	if in.FileID == "" || in.SourcePath == "" {
		return tools.GatePlan{}, errors.New("file_id and source_path are both required")
	}
	if err := permitted(ec.Ctx, ec.Caller()); err != nil {
		return tools.GatePlan{}, err
	}
	data, err := tools.ReadWorkspaceFile(ec, in.SourcePath, maxFileBytes)
	if err != nil {
		return tools.GatePlan{}, fmt.Errorf("drive_replace: %w", err)
	}
	if len(data) == 0 {
		return tools.GatePlan{}, fmt.Errorf("%s is empty: nothing to upload", in.SourcePath)
	}
	s, err := a.open(ec.Ctx, ec.Tenant.ID, googlecalendar.ScopeDrive)
	if err != nil {
		return tools.GatePlan{}, err
	}
	target, folder, err := s.target(ec.Ctx, in.FileID)
	if err != nil {
		return tools.GatePlan{}, err
	}
	if err := checkKind(target, in.SourcePath); err != nil {
		return tools.GatePlan{}, err
	}
	st := &stage{
		FileID: target.ID, FileName: target.Name, MimeType: target.MimeType, ModifiedTime: target.ModifiedTime,
		Size: int64(len(data)), SHA256: filestore.Hash(data), Data: data,
	}
	if err := insertStage(ec.Ctx, a.pool, ec.Tenant.ID, st); err != nil {
		return tools.GatePlan{}, err
	}
	tenantID := ec.Tenant.ID
	return tools.GatePlan{
		Preview: tools.GateCardPreview{
			Title:        fmt.Sprintf("Replace %q in Google Drive?", target.Name),
			Body:         replaceBody(target, folder, in.SourcePath, st.Size),
			ApproveLabel: "Replace file",
			SkipLabel:    "Don't replace",
		},
		Bind: func(ctx context.Context, cardID uuid.UUID) error {
			return bindStage(ctx, a.pool, tenantID, st.ID, cardID)
		},
	}, nil
}

// target loads the file to replace and the name of its folder, refusing
// what can't be replaced by content.
func (s *session) target(ctx context.Context, id string) (*fileInfo, string, error) {
	info, err := s.get(ctx, id)
	if err != nil {
		return nil, "", s.explain(err)
	}
	switch {
	case info.Trashed:
		return nil, "", fmt.Errorf("%q is in the Drive trash", info.Name)
	case info.isFolder():
		return nil, "", fmt.Errorf("%q is a folder", info.Name)
	case info.isNative():
		return nil, "", fmt.Errorf("%q is a Google Doc, Sheet or Slides file: its content can't be replaced with an uploaded file. "+
			"Replace the uploaded .xlsx or .pdf copy instead", info.Name)
	}
	folder := "(unknown)"
	if len(info.Parents) > 0 {
		if p, err := s.get(ctx, info.Parents[0]); err == nil {
			folder = p.Name
		}
	}
	return info, folder, nil
}

func replaceBody(target *fileInfo, folder, source string, newSize int64) string {
	return fmt.Sprintf("**File:** %s\n**Folder:** %s\n**Last modified in Drive:** %s\n**Now:** %s\n**New file:** %s (%s)\n\n"+
		"The file keeps its id, name and sharing; Drive keeps the old content as a previous version.",
		target.Name, folder, target.ModifiedTime, services.FormatBytes(target.bytes()), source, services.FormatBytes(newSize))
}

// handleReplace is the tool's handler, run on an approved card's replay. It
// does the upload and is its only caller.
func handleReplace(a *App) tools.HandlerFunc {
	return func(ec *tools.ExecContext, _ json.RawMessage) (string, error) {
		cardID, token, ok := approval.FromCtx(ec.Ctx)
		if !ok {
			return "", errors.New("drive_replace uploads only after a person approves its card")
		}
		if err := permitted(ec.Ctx, ec.Caller()); err != nil {
			return "", err
		}
		return a.uploadStaged(ec.Ctx, ec.Tenant.ID, cardID, token)
	}
}

// uploadStaged puts a stage's bytes in Drive. It is idempotent on the
// approval's resolve token: a retried approval answers with the first
// result and uploads nothing. Errors leave the card to go back to pending.
func (a *App) uploadStaged(ctx context.Context, tenantID, cardID, token uuid.UUID) (string, error) {
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("starting upload: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	st, err := lockStage(ctx, tx, tenantID, cardID)
	if err != nil {
		return "", err
	}
	if st.AppliedToken != nil {
		if *st.AppliedToken == token {
			return st.Result, nil
		}
		return "", errors.New("this upload was already done by another approval")
	}
	s, err := a.open(ctx, tenantID, googlecalendar.ScopeDrive)
	if err != nil {
		return "", err
	}
	cur, err := s.get(ctx, st.FileID)
	if err != nil {
		return "", s.explain(err)
	}
	if cur.ModifiedTime != st.ModifiedTime {
		return "", fmt.Errorf("%q changed in Drive after this card was made (it was modified %s, now %s): nothing was uploaded. "+
			"Skip this card and have the agent look at the file again", cur.Name, st.ModifiedTime, cur.ModifiedTime)
	}
	if filestore.Hash(st.Data) != st.SHA256 {
		return "", errors.New("the staged file does not match what the card showed: nothing was uploaded")
	}
	up, err := s.upload(ctx, st.FileID, st.MimeType, st.Data)
	if err != nil {
		return "", s.explain(err)
	}
	result := fmt.Sprintf("Replaced %q (id %s) in Google Drive with %s; modified %s. Same id and sharing; the old content is in its version history.",
		up.Name, up.ID, services.FormatBytes(st.Size), up.ModifiedTime)
	if err := markApplied(ctx, tx, tenantID, st.ID, token, result); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("recording upload: %w", err)
	}
	return result, nil
}
