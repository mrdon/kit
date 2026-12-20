package googledrive

import (
	"context"
	"crypto/md5" //nolint:gosec // Drive reports md5; this compares content, it is not security
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/googlecalendar"
	"github.com/mrdon/kit/internal/filestore"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scripts"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
	"github.com/mrdon/kit/internal/tools/approval"
)

// drive_replace is gated, and its upload (uploadStaged) is package-private:
// the tool's handler is the only caller, and the handler runs only on an
// approved card's replay. What gets uploaded is not read from the
// arguments or the workspace but from the stage made when the card was
// filed, found by the approved card's id.

// Native Google files that an uploaded file can replace: Drive converts the
// upload in place and the file keeps its id.
var nativeUploads = map[string]struct{ kind, ext, mime string }{
	mimeNativeSheet: {"Google Sheet", ".xlsx", exportMimes[exportXLSX]},
	mimeNativeDoc:   {"Google Doc", ".docx", exportMimes[exportDOCX]},
}

const (
	mimeNativeSheet = "application/vnd.google-apps.spreadsheet"
	mimeNativeDoc   = "application/vnd.google-apps.document"
)

// quote makes another person's text safe to put in a line: one line, no
// control characters, in quotes, so a name cannot pose as a row or a label.
func quote(s string) string { return strconv.Quote(scripts.OneLine(s, 120)) }

// mdQuote is quote for a markdown card: the same text with markdown's
// punctuation escaped, so a name cannot add emphasis, links or headings.
func mdQuote(s string) string {
	return strings.NewReplacer(`\`, `\\`, "`", "\\`", "*", `\*`, "_", `\_`, "[", `\[`, "]", `\]`, "(", `\(`, ")", `\)`,
		"<", `\<`, ">", `\>`, "#", `\#`, "|", `\|`, "~", `\~`, "!", `\!`, "&", `\&`).Replace(quote(s))
}

type replaceInput struct {
	FileID     string `json:"file_id"`
	SourcePath string `json:"source_path"`
}

var extMimes = map[string]string{
	".pdf": "application/pdf", ".csv": "text/csv", ".txt": "text/plain", ".json": "application/json",
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".xlsx": exportMimes[exportXLSX], ".docx": exportMimes[exportDOCX],
}

// uploadKind decides what the upload is and refuses a mismatch. It returns
// the content type to upload and, when the target is a Google file that
// Drive converts in place, its kind ("Google Sheet"), else "".
func uploadKind(target *fileInfo, source string) (mime, converts string, err error) {
	ext := strings.ToLower(path.Ext(source))
	want, ok := extMimes[ext]
	if !ok {
		return "", "", fmt.Errorf("%s has no file extension Kit knows (%s): name it like out/report.pdf", quote(source), knownExts())
	}
	if target.isNative() {
		n, ok := nativeUploads[target.MimeType]
		if !ok {
			return "", "", fmt.Errorf("%s is a Google file of a kind that can't be replaced by an upload (only Sheets from .xlsx and Docs from .docx)", quote(target.Name))
		}
		if want != n.mime {
			return "", "", fmt.Errorf("a %s is replaced from an %s file, and %s is %s", n.kind, n.ext, quote(source), ext)
		}
		return want, n.kind, nil
	}
	known := false
	for _, m := range extMimes {
		known = known || m == target.MimeType
	}
	if !known {
		return "", "", fmt.Errorf("%s is %s, a type Kit can't match to an upload: nothing was staged", quote(target.Name), scripts.OneLine(target.MimeType, 80))
	}
	if target.MimeType != want {
		return "", "", fmt.Errorf("%s is %s and %s looks like %s: replace a file with the same kind of file",
			quote(target.Name), scripts.OneLine(target.MimeType, 80), quote(source), want)
	}
	return want, "", nil
}

func knownExts() string {
	var out []string
	for e := range extMimes {
		out = append(out, e)
	}
	sort.Strings(out)
	return strings.Join(out, " ")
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
		return tools.GatePlan{}, fmt.Errorf("%s is empty: nothing to upload", quote(in.SourcePath))
	}
	// Looking at the target needs read access only; the write scope is
	// asked for when an approved card uploads.
	s, err := a.open(ec.Ctx, ec.Tenant.ID, googlecalendar.ScopeDriveReadonly)
	if err != nil {
		return tools.GatePlan{}, err
	}
	target, folder, err := s.target(ec.Ctx, in.FileID)
	if err != nil {
		return tools.GatePlan{}, err
	}
	mime, converts, err := uploadKind(target, in.SourcePath)
	if err != nil {
		return tools.GatePlan{}, err
	}
	st := &stage{
		FileID: target.ID, FileName: target.Name, MimeType: mime, ModifiedTime: target.ModifiedTime,
		Size: int64(len(data)), SHA256: filestore.Hash(data), Data: data,
	}
	if err := insertStage(ec.Ctx, a.pool, ec.Tenant.ID, st); err != nil {
		return tools.GatePlan{}, err
	}
	tenantID := ec.Tenant.ID
	return tools.GatePlan{
		Preview: tools.GateCardPreview{
			Title:        "Replace " + mdQuote(target.Name) + " in Google Drive?",
			Body:         replaceBody(target, folder, in.SourcePath, converts, st.Size),
			ApproveLabel: "Replace file",
			SkipLabel:    "Don't replace",
			// Only an admin can approve: the replay runs as the approver
			// and the tool is admin-only, so only admins see the card.
			GateScopes: tools.GateScopes{RoleScopes: []string{models.RoleAdmin}},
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
		return nil, "", fmt.Errorf("%s is in the Drive trash", quote(info.Name))
	case info.isFolder():
		return nil, "", fmt.Errorf("%s is a folder", quote(info.Name))
	}
	folder := "(unknown)"
	if len(info.Parents) > 0 {
		if p, err := s.get(ctx, info.Parents[0]); err == nil {
			folder = p.Name
		}
	}
	return info, folder, nil
}

func replaceBody(target *fileInfo, folder, source, converts string, newSize int64) string {
	now := services.FormatBytes(target.bytes())
	what := "replaces the content of the file"
	if converts != "" {
		now = "a " + converts
		what = fmt.Sprintf("converts the %s in place from %s", converts, mdQuote(source))
	}
	return fmt.Sprintf("**File:** %s\n**Id:** %s\n**Link:** https://drive.google.com/file/d/%s\n**Folder:** %s\n"+
		"**Last modified in Drive:** %s\n**Now:** %s\n**New file:** %s (%s)\n\n"+
		"Approving %s. The file keeps its id, name and sharing; Drive keeps the old content as a previous version.",
		mdQuote(target.Name), mdQuote(target.ID), url.PathEscape(target.ID), mdQuote(folder), scripts.OneLine(target.ModifiedTime, 40),
		now, mdQuote(source), services.FormatBytes(newSize), what)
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
// result and uploads nothing. The stage is claimed in a short transaction;
// the upload itself holds no lock. Errors release the claim and leave the
// card to go back to pending.
func (a *App) uploadStaged(ctx context.Context, tenantID, cardID, token uuid.UUID) (string, error) {
	st, done, err := claimStage(ctx, a.pool, tenantID, cardID, token)
	if err != nil {
		return "", err
	}
	if done {
		return st.Result, nil
	}
	result, err := a.sendStaged(ctx, tenantID, st)
	if err != nil {
		releaseStage(ctx, a.pool, tenantID, st.ID)
		return "", err
	}
	if err := finishStage(ctx, a.pool, tenantID, st.ID, token, result); err != nil {
		return "", err
	}
	return result, nil
}

func (a *App) sendStaged(ctx context.Context, tenantID uuid.UUID, st *stage) (string, error) {
	s, err := a.open(ctx, tenantID, googlecalendar.ScopeDrive)
	if err != nil {
		return "", err
	}
	cur, err := s.get(ctx, st.FileID)
	if err != nil {
		return "", s.explain(err)
	}
	if cur.ModifiedTime != st.ModifiedTime {
		// An earlier attempt may have uploaded and crashed before it
		// recorded that: Drive's checksum says whether the content is ours.
		if sum := md5.Sum(st.Data); cur.MD5 != "" && cur.MD5 == hex.EncodeToString(sum[:]) {
			return fmt.Sprintf("Already replaced: %s (id %s) in Google Drive holds exactly this file (modified %s), so nothing was uploaded again.",
				quote(cur.Name), cur.ID, cur.ModifiedTime), nil
		}
		return "", fmt.Errorf("%s changed in Drive after this card was made (it was modified %s, now %s): nothing was uploaded. "+
			"(a converted Google Sheet or Doc has no checksum to compare, so check its version history if an earlier attempt may have run). "+
			"Skip this card and have the agent look at the file again", quote(cur.Name), st.ModifiedTime, cur.ModifiedTime)
	}
	if filestore.Hash(st.Data) != st.SHA256 {
		return "", errors.New("the staged file does not match what the card showed: nothing was uploaded")
	}
	up, err := s.upload(ctx, st.FileID, st.MimeType, st.Data)
	if err != nil {
		return "", s.explain(err)
	}
	return fmt.Sprintf("Replaced %s (id %s) in Google Drive with %s; modified %s. Same id and sharing; the old content is in its version history.",
		quote(up.Name), up.ID, services.FormatBytes(st.Size), up.ModifiedTime), nil
}
