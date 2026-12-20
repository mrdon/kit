package googledrive

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/apps/googlecalendar"
	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/testdb"
	"github.com/mrdon/kit/internal/tools"
)

const (
	mimeXLSX  = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	mimeSheet = "application/vnd.google-apps.spreadsheet"
	mimeDoc   = "application/vnd.google-apps.document"
	mimePDF   = "application/pdf"
	oldTime   = "2026-12-01T10:00:00.000Z"
)

// dfile is one file in the fake Drive.
type dfile struct {
	ID, Name, Mime, Parent, Modified string
	Data                             []byte
	SizeOverride                     int64 // reported size, for a file too big to build
	Shared                           bool  // lives in a shared drive: only visible with the all-drives flags
	Exports                          map[string][]byte
}

// upload is one PATCH the fake received.
type upload struct {
	ID, ContentType, Auth string
	Body                  []byte
}

// fakeDrive answers the Drive API and Google's token endpoint.
type fakeDrive struct {
	srv     *httptest.Server
	mu      sync.Mutex
	files   map[string]*dfile
	scopes  []string // scope of every token minted
	auths   []string // Authorization header of every Drive call
	uploads []upload
	pageSz  []int
	// onUpload runs inside an upload request, before it is answered.
	onUpload func()
}

func newFakeDrive(t *testing.T) *fakeDrive {
	t.Helper()
	f := &fakeDrive{files: map[string]*dfile{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeDrive) add(d *dfile) *dfile {
	if d.Modified == "" {
		d.Modified = oldTime
	}
	f.files[d.ID] = d
	return d
}

func (f *fakeDrive) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/token" {
		f.token(w, r)
		return
	}
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	p := r.URL.Path
	switch {
	case r.Method == http.MethodPatch && strings.HasPrefix(p, "/upload/drive/v3/files/"):
		f.patch(w, r, strings.TrimPrefix(p, "/upload/drive/v3/files/"))
	case p == "/drive/v3/files":
		f.list(w, r)
	case strings.HasSuffix(p, "/export"):
		f.export(w, r, strings.TrimSuffix(strings.TrimPrefix(p, "/drive/v3/files/"), "/export"))
	case strings.HasPrefix(p, "/drive/v3/files/"):
		f.get(w, r, strings.TrimPrefix(p, "/drive/v3/files/"))
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeDrive) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	parts := strings.Split(r.Form.Get("assertion"), ".")
	if len(parts) != 3 {
		http.Error(w, "bad assertion", http.StatusBadRequest)
		return
	}
	raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct{ Scope string }
	_ = json.Unmarshal([]byte(strings.ReplaceAll(string(raw), `"scope"`, `"Scope"`)), &claims)
	f.scopes = append(f.scopes, claims.Scope)
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok:" + claims.Scope, "expires_in": 3600})
}

func meta(d *dfile) map[string]any {
	m := map[string]any{"id": d.ID, "name": d.Name, "mimeType": d.Mime, "modifiedTime": d.Modified}
	if d.Parent != "" {
		m["parents"] = []string{d.Parent}
	}
	if !strings.HasPrefix(d.Mime, "application/vnd.google-apps.") {
		size := int64(len(d.Data))
		if d.SizeOverride > 0 {
			size = d.SizeOverride
		}
		m["size"] = strconv.FormatInt(size, 10)
		sum := md5.Sum(d.Data)
		m["md5Checksum"] = hex.EncodeToString(sum[:])
	}
	return m
}

var (
	reParent = regexp.MustCompile(`'([^']+)' in parents`)
	reName   = regexp.MustCompile(`name = '([^']+)'`)
	reHas    = regexp.MustCompile(`name contains '([^']+)'`)
)

func (f *fakeDrive) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	size, _ := strconv.Atoi(r.URL.Query().Get("pageSize"))
	f.pageSz = append(f.pageSz, size)
	var match []*dfile
	allDrives := r.URL.Query().Get("supportsAllDrives") == "true" &&
		r.URL.Query().Get("includeItemsFromAllDrives") == "true" && r.URL.Query().Get("corpora") == "allDrives"
	for _, d := range f.files {
		if d.Shared && !allDrives {
			continue
		}
		if m := reParent.FindStringSubmatch(q); m == nil || d.Parent != m[1] {
			continue
		}
		if m := reName.FindStringSubmatch(q); m != nil && d.Name != m[1] {
			continue
		}
		if m := reHas.FindStringSubmatch(q); m != nil && !strings.Contains(d.Name, m[1]) {
			continue
		}
		if strings.Contains(q, "mimeType = 'application/vnd.google-apps.folder'") && d.Mime != "application/vnd.google-apps.folder" {
			continue
		}
		match = append(match, d)
	}
	sort.Slice(match, func(i, j int) bool { return match[i].Name < match[j].Name })
	start, _ := strconv.Atoi(r.URL.Query().Get("pageToken"))
	end := min(len(match), start+size)
	out := map[string]any{}
	var page []map[string]any
	for _, d := range match[min(start, end):end] {
		page = append(page, meta(d))
	}
	out["files"] = page
	if end < len(match) {
		out["nextPageToken"] = strconv.Itoa(end)
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (f *fakeDrive) get(w http.ResponseWriter, r *http.Request, id string) {
	d := f.files[id]
	if d != nil && d.Shared && r.URL.Query().Get("supportsAllDrives") != "true" {
		d = nil
	}
	if d == nil {
		http.Error(w, `{"error":{"code":404}}`, http.StatusNotFound)
		return
	}
	if r.URL.Query().Get("alt") == "media" {
		_, _ = w.Write(d.Data)
		return
	}
	_ = json.NewEncoder(w).Encode(meta(d))
}

func (f *fakeDrive) export(w http.ResponseWriter, r *http.Request, id string) {
	d := f.files[id]
	if d == nil {
		http.Error(w, "{}", http.StatusNotFound)
		return
	}
	data, ok := d.Exports[r.URL.Query().Get("mimeType")]
	if !ok {
		http.Error(w, `{"error":"exportFormatNotSupported"}`, http.StatusBadRequest)
		return
	}
	_, _ = w.Write(data)
}

func (f *fakeDrive) patch(w http.ResponseWriter, r *http.Request, id string) {
	d := f.files[id]
	if d == nil {
		http.Error(w, "{}", http.StatusNotFound)
		return
	}
	if f.onUpload != nil {
		f.onUpload()
	}
	body, _ := io.ReadAll(r.Body)
	f.uploads = append(f.uploads, upload{ID: id, ContentType: r.Header.Get("Content-Type"), Auth: r.Header.Get("Authorization"), Body: body})
	d.Data = body
	d.Modified = "2026-12-20T09:00:00.000Z"
	_ = json.NewEncoder(w).Encode(meta(d))
}

func (f *fakeDrive) uploadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.uploads)
}

func (f *fakeDrive) touch(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[id].Modified = "2026-12-10T08:00:00.000Z"
}

var (
	keyOnce sync.Once
	keyPEM  string
)

func testKeyPEM(t *testing.T) string {
	t.Helper()
	keyOnce.Do(func() {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		der, _ := x509.MarshalPKCS8PrivateKey(k)
		keyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	})
	return keyPEM
}

// world is one workspace connected to a fake Drive, with an admin, a plain
// member and a named agent.
type world struct {
	t      *testing.T
	pool   *pgxpool.Pool
	enc    *crypto.Encryptor
	app    *App
	fake   *fakeDrive
	tenant *models.Tenant
	admin  *models.User
	member *models.User
	agent  *models.User
}

func newWorld(t *testing.T) *world {
	allowAgentRequests(t)
	t.Helper()
	pool := testdb.Open(t)
	enc, err := crypto.NewEncryptor(strings.Repeat("cd", 32))
	if err != nil {
		t.Fatal(err)
	}
	googlecalendar.Instance().Init(pool)
	googlecalendar.Configure(enc)
	f := newFakeDrive(t)
	w := &world{t: t, pool: pool, enc: enc, fake: f}
	// The registry builds its tools from the registered singleton, so the
	// singleton is what points at the fake.
	w.app = Instance()
	saved := *w.app
	w.app.pool, w.app.apiBase, w.app.uploadBase = pool, f.srv.URL+"/drive/v3", f.srv.URL+"/upload/drive/v3"
	t.Cleanup(func() { *w.app = saved })
	w.tenant = w.newTenant()
	w.connect(w.tenant)
	w.admin = w.newUser(w.tenant, "admin", false, models.RoleAdmin)
	w.member = w.newUser(w.tenant, "member", false)
	w.agent = w.newUser(w.tenant, "agent", true)
	return w
}

func (w *world) newTenant() *models.Tenant {
	w.t.Helper()
	ctx := context.Background()
	teamID := "T_gd_" + uuid.NewString()
	tn, err := models.UpsertTenant(ctx, w.pool, teamID, "gd-test", "encrypted-placeholder", models.SanitizeSlug("gd-"+uuid.NewString(), teamID), nil, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _, _ = w.pool.Exec(ctx, "DELETE FROM tenants WHERE id = $1", tn.ID) })
	return tn
}

func (w *world) newUser(tn *models.Tenant, name string, agent bool, roles ...string) *models.User {
	w.t.Helper()
	ctx := context.Background()
	u, err := models.GetOrCreateUser(ctx, w.pool, tn.ID, "U_"+uuid.NewString()[:8], name, "")
	if err != nil {
		w.t.Fatal(err)
	}
	if agent {
		if _, err := w.pool.Exec(ctx, "UPDATE users SET is_agent = true WHERE id = $1 AND tenant_id = $2", u.ID, tn.ID); err != nil {
			w.t.Fatal(err)
		}
		u.IsAgent = true
	}
	for _, r := range roles {
		if _, err := models.GetOrCreateRole(ctx, w.pool, tn.ID, r, ""); err != nil {
			w.t.Fatal(err)
		}
		if err := models.AssignRole(ctx, w.pool, tn.ID, u.ID, r); err != nil {
			w.t.Fatal(err)
		}
	}
	return u
}

// connect stores a service-account key whose token endpoint is the fake.
func (w *world) connect(tn *models.Tenant) {
	w.t.Helper()
	ctx := context.Background()
	key, _ := json.Marshal(map[string]string{
		"type": "service_account", "client_email": "kit@proj.iam.gserviceaccount.com",
		"private_key": testKeyPEM(w.t), "token_uri": w.fake.srv.URL + "/token",
	})
	creator := w.newUser(tn, "setup", false)
	p, err := models.CreatePendingIntegration(ctx, w.pool, tn.ID, creator.ID, googlecalendar.Provider, googlecalendar.AuthType, nil, 5*time.Minute)
	if err != nil {
		w.t.Fatal(err)
	}
	enc, _ := w.enc.Encrypt(string(key))
	cfg := map[string]any{"calendar_id": "cal@example.com", "drive_root_folder_id": "ROOT"}
	if _, err := models.CompletePendingIntegration(ctx, w.pool, tn.ID, p.ID, nil, &enc, nil, cfg); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) caller(tn *models.Tenant, u *models.User) *services.Caller {
	w.t.Helper()
	cr, err := services.NewRoleService(w.pool).ResolveCallerRoles(context.Background(), tn, u.ID)
	if err != nil {
		w.t.Fatal(err)
	}
	return services.NewUserCaller(tn, u, cr)
}

func (w *world) ec(ctx context.Context, u *models.User) *tools.ExecContext {
	return &tools.ExecContext{Ctx: ctx, Pool: w.pool, Tenant: w.tenant, User: u}
}

// sandbox installs a fake workspace: files by path, and a saver that
// records what a read tool wrote. It restores the real hooks on cleanup.
type sandbox struct {
	files map[string][]byte
	saved map[string][]byte
}

func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	sb := &sandbox{files: map[string][]byte{}, saved: map[string][]byte{}}
	tools.SetWorkspaceSaver(func(_ *tools.ExecContext, path string, data []byte) (string, error) {
		sb.saved[path] = data
		return path, nil
	})
	tools.SetWorkspaceReader(func(_ *tools.ExecContext, path string, max int) ([]byte, error) {
		d, ok := sb.files[path]
		if !ok {
			return nil, fmt.Errorf("could not read %s from the workspace (does it exist?)", path)
		}
		if len(d) > max {
			return nil, fmt.Errorf("%s is over the cap", path)
		}
		return d, nil
	})
	t.Cleanup(func() { tools.SetWorkspaceSaver(nil); tools.SetWorkspaceReader(nil) })
	return sb
}

// allowAgentRequests stands in for the agents app's check that an admin
// asked for the run's work (services.AgentRequesterCheck); that check has
// its own tests in the agents package.
func allowAgentRequests(t *testing.T) {
	t.Helper()
	old := services.AgentRequesterCheck
	services.AgentRequesterCheck = func(context.Context, *services.Caller) error { return nil }
	t.Cleanup(func() { services.AgentRequesterCheck = old })
}
