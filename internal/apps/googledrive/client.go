package googledrive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mrdon/kit/internal/apps/googlecalendar"
)

const (
	defaultAPIBase    = "https://www.googleapis.com/drive/v3"
	defaultUploadBase = "https://www.googleapis.com/upload/drive/v3"

	folderMime     = "application/vnd.google-apps.folder"
	googleAppsMime = "application/vnd.google-apps."
	fileFields     = "id,name,mimeType,modifiedTime,size,md5Checksum,parents,trashed"
)

// httpClient has a long timeout: a 25 MB download or upload is one call. It
// stays well under the 5 minutes a card has to resolve, so an upload that
// outlives its card cannot happen.
var httpClient = &http.Client{Timeout: 3 * time.Minute}

// apiError is a non-2xx Drive response.
type apiError struct {
	Status int
	Body   string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("google drive API error (status %d): %s", e.Status, e.Body)
}

// errTooBig is a response that went over the byte cap.
var errTooBig = errors.New("response over the size cap")

// fileInfo is the part of a Drive file resource Kit reads.
type fileInfo struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	MimeType     string   `json:"mimeType"`
	ModifiedTime string   `json:"modifiedTime"`
	MD5          string   `json:"md5Checksum"` // binary files only
	Size         string   `json:"size"`        // a string in the API; absent for Google-native files
	Parents      []string `json:"parents"`
	Trashed      bool     `json:"trashed"`
}

func (f fileInfo) bytes() int64 {
	n, _ := strconv.ParseInt(f.Size, 10, 64)
	return n
}

func (f fileInfo) isFolder() bool { return f.MimeType == folderMime }

// isNative says a file is a Google Doc, Sheet or the like: it has no bytes
// of its own and is exported rather than downloaded.
func (f fileInfo) isNative() bool {
	return strings.HasPrefix(f.MimeType, googleAppsMime) && !f.isFolder()
}

// api is one tenant's authenticated view of Drive for one scope.
type api struct {
	base, uploadBase string
	cred             *googlecalendar.Credential
}

// do sends a request, minting a token first and once more after a 401.
// A response over max bytes is errTooBig.
func (c *api) do(ctx context.Context, method, rawURL string, body []byte, ctype string, max int64) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		tok, err := c.cred.Token(ctx)
		if err != nil {
			return nil, fmt.Errorf("getting a Google access token: %w", err)
		}
		out, err := c.once(ctx, method, rawURL, tok, body, ctype, max)
		var ae *apiError
		if errors.As(err, &ae) && ae.Status == http.StatusUnauthorized && attempt == 0 {
			c.cred.Invalidate()
			continue
		}
		return out, err
	}
}

func (c *api) once(ctx context.Context, method, rawURL, tok string, body []byte, ctype string, max int64) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rd)
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("calling Google Drive: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, fmt.Errorf("reading Google Drive response: %w", err)
	}
	if resp.StatusCode >= 400 {
		return nil, &apiError{Status: resp.StatusCode, Body: truncateBody(data)}
	}
	if int64(len(data)) > max {
		return nil, errTooBig
	}
	return data, nil
}

func truncateBody(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 500 {
		s = s[:500] + "..."
	}
	return s
}

const smallResponse = 8 << 20

func (c *api) getJSON(ctx context.Context, rawURL string, out any) error {
	data, err := c.do(ctx, http.MethodGet, rawURL, nil, "", smallResponse)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decoding Google Drive response: %w", err)
	}
	return nil
}

func (c *api) get(ctx context.Context, id string) (*fileInfo, error) {
	q := url.Values{"fields": {fileFields}, "supportsAllDrives": {"true"}}
	var f fileInfo
	if err := c.getJSON(ctx, c.base+"/files/"+url.PathEscape(id)+"?"+q.Encode(), &f); err != nil {
		return nil, err
	}
	return &f, nil
}

// list returns one page of a folder's children, folders first.
func (c *api) list(ctx context.Context, folderID, nameContains string, limit int, pageToken string) ([]fileInfo, string, error) {
	query := fmt.Sprintf("'%s' in parents and trashed = false", escapeQ(folderID))
	if nameContains != "" {
		query += fmt.Sprintf(" and name contains '%s'", escapeQ(nameContains))
	}
	q := url.Values{
		"q":                         {query},
		"pageSize":                  {strconv.Itoa(limit)},
		"orderBy":                   {"folder,name"},
		"fields":                    {"nextPageToken,files(" + fileFields + ")"},
		"supportsAllDrives":         {"true"},
		"includeItemsFromAllDrives": {"true"},
		"corpora":                   {"allDrives"},
	}
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}
	var page struct {
		NextPageToken string     `json:"nextPageToken"`
		Files         []fileInfo `json:"files"`
	}
	if err := c.getJSON(ctx, c.base+"/files?"+q.Encode(), &page); err != nil {
		return nil, "", err
	}
	return page.Files, page.NextPageToken, nil
}

// child finds the folder called name directly under parent. Two with the
// same name is an error rather than a guess.
func (c *api) child(ctx context.Context, parent, name string) (*fileInfo, error) {
	query := fmt.Sprintf("'%s' in parents and trashed = false and mimeType = '%s' and name = '%s'",
		escapeQ(parent), folderMime, escapeQ(name))
	q := url.Values{
		"q": {query}, "pageSize": {"5"}, "fields": {"files(" + fileFields + ")"},
		"supportsAllDrives": {"true"}, "includeItemsFromAllDrives": {"true"}, "corpora": {"allDrives"},
	}
	var page struct {
		Files []fileInfo `json:"files"`
	}
	if err := c.getJSON(ctx, c.base+"/files?"+q.Encode(), &page); err != nil {
		return nil, err
	}
	switch len(page.Files) {
	case 0:
		return nil, fmt.Errorf("no folder named %q there", name)
	case 1:
		return &page.Files[0], nil
	}
	return nil, fmt.Errorf("more than one folder is named %q there; use folder_id", name)
}

// download fetches a binary file's bytes.
func (c *api) download(ctx context.Context, id string, max int64) ([]byte, error) {
	q := url.Values{"alt": {"media"}, "supportsAllDrives": {"true"}}
	return c.do(ctx, http.MethodGet, c.base+"/files/"+url.PathEscape(id)+"?"+q.Encode(), nil, "", max)
}

// export converts a Google-native file to mime and returns the bytes.
func (c *api) export(ctx context.Context, id, mime string, max int64) ([]byte, error) {
	q := url.Values{"mimeType": {mime}}
	return c.do(ctx, http.MethodGet, c.base+"/files/"+url.PathEscape(id)+"/export?"+q.Encode(), nil, "", max)
}

// upload makes data the file's new content. The id, name, location and
// sharing stay as they are: Drive keeps the old content as a revision.
func (c *api) upload(ctx context.Context, id, mime string, data []byte) (*fileInfo, error) {
	q := url.Values{"uploadType": {"media"}, "supportsAllDrives": {"true"}, "fields": {fileFields}}
	out, err := c.do(ctx, http.MethodPatch, c.uploadBase+"/files/"+url.PathEscape(id)+"?"+q.Encode(), data, mime, smallResponse)
	if err != nil {
		return nil, err
	}
	var f fileInfo
	if err := json.Unmarshal(out, &f); err != nil {
		return nil, fmt.Errorf("decoding Google Drive response: %w", err)
	}
	return &f, nil
}

func escapeQ(s string) string {
	return strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s)
}
