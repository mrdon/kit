package googledrive

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/mrdon/kit/internal/apps/googlecalendar"
	"github.com/mrdon/kit/internal/filestore"
	"github.com/mrdon/kit/internal/scripts"
	"github.com/mrdon/kit/internal/services"
)

// maxFileBytes is the cap on a downloaded or uploaded file: the same
// 25 MB as one file in the sandbox.
const maxFileBytes = filestore.MaxFileBytes

const (
	defaultListLimit = 100
	maxListLimit     = 200
)

// ListInput is drive_list's input.
type ListInput struct {
	FolderID     string `json:"folder_id"`
	Path         string `json:"path"`
	NameContains string `json:"name_contains"`
	Limit        int    `json:"limit"`
	PageToken    string `json:"page_token"`
}

// allowed says who may use the tools: admins, and named agents (which are
// clamped to what an admin granted them before they get here).
func allowed(c *services.Caller) bool { return c != nil && (c.IsAdmin || c.AgentUser) }

// permitted is allowed plus the AgentByGrant rule: a named agent may use
// the tools only on work an admin asked for (services.CheckAgentByGrant).
func permitted(ctx context.Context, c *services.Caller) error {
	if !allowed(c) {
		return errForbidden
	}
	return services.CheckAgentByGrant(ctx, c)
}

var errForbidden = errors.New("Google Drive tools are for admins, and for agents an admin has granted them to") //nolint:staticcheck // shown to people

// ListFolder is drive_list for both surfaces.
func (a *App) ListFolder(ctx context.Context, caller *services.Caller, in ListInput) (string, error) {
	if err := permitted(ctx, caller); err != nil {
		return "", err
	}
	s, err := a.open(ctx, caller.TenantID, googlecalendar.ScopeDriveReadonly)
	if err != nil {
		return "", err
	}
	folderID, err := s.resolveFolder(ctx, in.FolderID, in.Path)
	if err != nil {
		return "", s.explain(err)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	limit = min(limit, maxListLimit)
	files, next, err := s.list(ctx, folderID, in.NameContains, limit, in.PageToken)
	if err != nil {
		return "", s.explain(err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Folder %s: %d item(s) shown.\n", quote(folderID), len(files))
	for _, f := range files {
		b.WriteString(formatFile(f) + "\n")
	}
	if len(files) == 0 {
		b.WriteString("(nothing here)\n")
	}
	if next != "" {
		fmt.Fprintf(&b, "More files remain. Pass page_token=%s for the next page.\n", next)
	}
	return b.String(), nil
}

func formatFile(f fileInfo) string {
	kind := f.MimeType
	size := "-"
	switch {
	case f.isFolder():
		kind = "folder"
	case f.Size != "":
		size = services.FormatBytes(f.bytes())
	}
	return fmt.Sprintf("%s | id=%s | %s | modified %s | %s", quote(f.Name), f.ID, scripts.OneLine(kind, 80), scripts.OneLine(f.ModifiedTime, 40), size)
}

// resolveFolder turns folder_id or a path under the configured root into a
// folder id. With neither, it is the root.
func (s *session) resolveFolder(ctx context.Context, folderID, path string) (string, error) {
	if id := strings.TrimSpace(folderID); id != "" {
		return id, nil
	}
	if s.root == "" {
		return "", errors.New("no Drive root folder is configured for this workspace, so give folder_id " + //nolint:staticcheck // shown to people
			"(an admin can set a root in the Google integration)")
	}
	cur := s.root
	for seg := range strings.SplitSeq(strings.Trim(path, "/ "), "/") {
		if seg = strings.TrimSpace(seg); seg == "" {
			continue
		}
		f, err := s.child(ctx, cur, seg)
		if err != nil {
			return "", err
		}
		cur = f.ID
	}
	return cur, nil
}

// explain turns a Drive error into what a person can act on.
func (s *session) explain(err error) error {
	var ae *apiError
	if !errors.As(err, &ae) {
		return err
	}
	switch {
	case ae.Status == http.StatusNotFound:
		return fmt.Errorf("Drive can't find that, or it isn't shared with Kit: share the file or its folder with %s", s.email) //nolint:staticcheck // shown to people
	case ae.Status == http.StatusForbidden && strings.Contains(ae.Body, "accessNotConfigured"):
		return errors.New("the Google Drive API isn't enabled in the Google Cloud project of Kit's service account: enable it, then try again") //nolint:staticcheck // shown to people
	case ae.Status == http.StatusForbidden:
		return fmt.Errorf("Kit's Google service account isn't allowed to do that (share the file or folder with %s, as Editor to change it): %s", s.email, ae.Body) //nolint:staticcheck // shown to people
	}
	return err
}

// Download is what drive_download fetched.
type Download struct {
	Name, Mime, Note string
	Data             []byte
}

// FetchFile is drive_download's read half, for both surfaces' tests and the
// agent handler: bytes of a binary file, or the export of a native one.
func (a *App) FetchFile(ctx context.Context, caller *services.Caller, fileID, exportAs string) (*Download, error) {
	if err := permitted(ctx, caller); err != nil {
		return nil, err
	}
	s, err := a.open(ctx, caller.TenantID, googlecalendar.ScopeDriveReadonly)
	if err != nil {
		return nil, err
	}
	info, err := s.get(ctx, strings.TrimSpace(fileID))
	if err != nil {
		return nil, s.explain(err)
	}
	if info.isFolder() {
		return nil, fmt.Errorf("%s is a folder: use drive_list to see what is in it", quote(info.Name))
	}
	d, err := s.fetch(ctx, info, exportAs)
	if err != nil {
		return nil, s.explain(err)
	}
	return d, nil
}

func (s *session) fetch(ctx context.Context, info *fileInfo, exportAs string) (*Download, error) {
	if info.isNative() {
		format, mime, err := pickExport(info.MimeType, exportAs)
		if err != nil {
			return nil, err
		}
		data, err := s.export(ctx, info.ID, mime, maxFileBytes)
		if err != nil {
			return nil, exportErr(info.Name, err)
		}
		return &Download{Name: info.Name, Mime: mime, Data: data, Note: "exported as " + format}, nil
	}
	if exportAs != "" {
		return nil, fmt.Errorf("%s is a regular file (%s), not a Google Doc or Sheet, so export_as doesn't apply: leave it out", quote(info.Name), scripts.OneLine(info.MimeType, 80))
	}
	if info.bytes() > maxFileBytes {
		return nil, tooBig(info.Name, info.bytes())
	}
	data, err := s.download(ctx, info.ID, maxFileBytes)
	if err != nil {
		return nil, exportErr(info.Name, err)
	}
	return &Download{Name: info.Name, Mime: info.MimeType, Data: data, Note: "downloaded as it is"}, nil
}

func exportErr(name string, err error) error {
	if errors.Is(err, errTooBig) {
		return tooBig(name, maxFileBytes+1)
	}
	return err
}

func tooBig(name string, n int64) error {
	return fmt.Errorf("%s is %s or more, over the %d MB cap: nothing was downloaded", quote(name), services.FormatBytes(n), maxFileBytes>>20)
}
