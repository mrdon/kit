package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

type recorder struct {
	cmds []string
	envs [][]string
	fail string
}

func (r *recorder) run(env []string, name string, args ...string) error {
	line := name + " " + strings.Join(args, " ")
	r.cmds = append(r.cmds, line)
	r.envs = append(r.envs, env)
	if r.fail != "" && strings.Contains(line, r.fail) {
		return errors.New("boom")
	}
	return nil
}

func fakeExe(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "kit-runner")
	if err := os.WriteFile(p, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInstallSystemService(t *testing.T) {
	root := t.TempDir()
	rec := &recorder{}
	var out bytes.Buffer
	err := Install(InstallOptions{
		URL: "https://kit.example", Token: "kitreg_secret", Root: root, Exe: fakeExe(t), Out: &out,
		Run: rec.run, LookupUID: func(string) (string, error) { return "993", nil }, Euid: func() int { return 1000 },
	})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	// The binary lives in the service user's own directory, so the
	// runner can replace it when it self-updates.
	want := []string{
		"loginctl enable-linger kit-runner",
		"chown -R kit-runner: " + root + "/var/lib/kit-runner/bin",
		"runuser -u kit-runner -- /var/lib/kit-runner/bin/kit-runner check",
		"runuser -u kit-runner -- /var/lib/kit-runner/bin/kit-runner register --url https://kit.example --state-dir /var/lib/kit-runner/state",
		"systemctl daemon-reload",
		"systemctl enable --now kit-runner",
	}
	if strings.Join(rec.cmds, "\n") != strings.Join(want, "\n") {
		t.Fatalf("commands:\n%s\nwant:\n%s", strings.Join(rec.cmds, "\n"), strings.Join(want, "\n"))
	}
	// The token travels in the environment of the register step only,
	// never on a command line or in the printed steps.
	if strings.Contains(strings.Join(rec.cmds, " ")+out.String(), "kitreg_secret") {
		t.Fatal("the registration token appears on a command line or in the output")
	}
	if len(rec.envs[3]) != 1 || rec.envs[3][0] != "KIT_RUNNER_TOKEN=kitreg_secret" {
		t.Fatalf("register env = %v", rec.envs[3])
	}
	unit, err := os.ReadFile(filepath.Join(root, systemUnit))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"User=kit-runner", "Environment=XDG_RUNTIME_DIR=/run/user/993", "After=user@993.service",
		// Limits fail closed: the service refuses to start without them.
		"ExecStart=/var/lib/kit-runner/bin/kit-runner run --limits require --state-dir /var/lib/kit-runner/state\n",
		"Restart=always", "RestartPreventExitStatus=77", "NoNewPrivileges=yes", "WantedBy=multi-user.target",
	} {
		if !strings.Contains(string(unit), line) {
			t.Errorf("unit lacks %q:\n%s", line, unit)
		}
	}
	if strings.Contains(string(unit), "host-root") || strings.Contains(string(unit), "User=root") {
		t.Errorf("unit runs as root or in host-root mode:\n%s", unit)
	}
	if bin, _ := os.ReadFile(filepath.Join(root, systemBinary)); string(bin) != "binary" {
		t.Error("binary was not copied")
	}
	// The command on the PATH is its own copy, never a link into the
	// service user's directory: root runs it.
	fi, err := os.Lstat(filepath.Join(root, systemLink))
	if err != nil || !fi.Mode().IsRegular() {
		t.Errorf("%s: %v, %v; want a regular file, not a link to %s", systemLink, fi, err, systemBinary)
	}
}

// A Kit that is not on this machine must be reached over https: the
// registration token, and later every command and file, would otherwise
// cross the network in the clear.
func TestKitURLMustBeHTTPS(t *testing.T) {
	for _, ok := range []string{"https://kit.example", "http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080"} {
		if err := CheckKitURL(ok, false); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"http://kit.example", "http://10.0.0.5:8080", "http://localhost.evil.example", "ftp://kit.example", "kit.example", ""} {
		if err := CheckKitURL(bad, false); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if err := CheckKitURL("http://kit.lan:8080", true); err != nil {
		t.Errorf("--insecure-dev did not allow plain http: %v", err)
	}
	// Refused before anything is installed or the token is sent anywhere.
	rec := &recorder{}
	err := Install(InstallOptions{URL: "http://kit.example", Token: "kitreg_secret", Root: t.TempDir(), Exe: fakeExe(t),
		Out: &bytes.Buffer{}, Run: rec.run, LookupUID: func(string) (string, error) { return "993", nil }})
	if err == nil || !strings.Contains(err.Error(), "https") || len(rec.cmds) != 0 {
		t.Errorf("install over plain http: err=%v, ran %v", err, rec.cmds)
	}
	if _, err := Register(context.Background(), RegisterOptions{StateDir: t.TempDir(), URL: "http://kit.example", Token: "tok"}); err == nil || !strings.Contains(err.Error(), "https") {
		t.Errorf("register over plain http: %v", err)
	}
}

func TestInstallCreatesUserWhenMissing(t *testing.T) {
	rec := &recorder{}
	created := false
	err := Install(InstallOptions{
		URL: "https://kit.example", Token: "t", Root: t.TempDir(), Exe: fakeExe(t), Out: &bytes.Buffer{}, Run: func(env []string, name string, args ...string) error {
			if name == "useradd" {
				created = true
			}
			return rec.run(env, name, args...)
		},
		LookupUID: func(string) (string, error) {
			if !created {
				return "", errors.New("no such user")
			}
			return "993", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(rec.cmds[0], "useradd --system --create-home --home-dir /var/lib/kit-runner --shell /usr/sbin/nologin kit-runner") {
		t.Fatalf("first command = %q", rec.cmds[0])
	}
}

func TestInstallUserMode(t *testing.T) {
	home := t.TempDir()
	rec := &recorder{}
	t.Setenv("USER", "pat")
	err := Install(InstallOptions{
		URL: "https://kit.example", Token: "tok", UserMode: true, Home: home, Exe: fakeExe(t), Out: &bytes.Buffer{},
		Run: rec.run, LookupUID: func(string) (string, error) { return "1000", nil }, Euid: func() int { return 1000 },
	})
	if err != nil {
		t.Fatalf("Install --user: %v", err)
	}
	joined := strings.Join(rec.cmds, "\n")
	for _, c := range []string{"loginctl enable-linger pat", home + "/.local/bin/kit-runner check", "systemctl --user enable --now kit-runner"} {
		if !strings.Contains(joined, c) {
			t.Errorf("missing %q in:\n%s", c, joined)
		}
	}
	if strings.Contains(joined, "runuser") || strings.Contains(joined, "useradd") {
		t.Errorf("user mode used root-only commands:\n%s", joined)
	}
	unit, err := os.ReadFile(filepath.Join(home, ".config/systemd/user/kit-runner.service"))
	if err != nil || strings.Contains(string(unit), "User=") || !strings.Contains(string(unit), "WantedBy=default.target") {
		t.Fatalf("user unit: %v\n%s", err, unit)
	}
}

func TestInstallRefusals(t *testing.T) {
	base := InstallOptions{URL: "https://kit.example", Token: "t", Exe: fakeExe(t), Out: &bytes.Buffer{}, Run: (&recorder{}).run}
	noRoot := base
	noRoot.Euid = func() int { return 1000 }
	if err := Install(noRoot); err == nil || !strings.Contains(err.Error(), "sudo") {
		t.Errorf("system install without root: %v", err)
	}
	noToken := base
	noToken.Token = ""
	if err := Install(noToken); err == nil {
		t.Error("install without a token went ahead")
	}
	// A failed sandbox check stops before anything is registered.
	rec := &recorder{fail: "check"}
	failing := base
	failing.Root, failing.Run = t.TempDir(), rec.run
	failing.LookupUID = func(string) (string, error) { return "993", nil }
	err := Install(failing)
	if err == nil || !strings.Contains(err.Error(), "nothing was registered") {
		t.Errorf("failed check: %v", err)
	}
	if strings.Contains(strings.Join(rec.cmds, "\n"), "register") {
		t.Error("registered despite a failed sandbox check")
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	rec := &recorder{}
	var out bytes.Buffer
	root := t.TempDir()
	err := Install(InstallOptions{URL: "https://kit.example", Token: "t", DryRun: true, Root: root, Exe: fakeExe(t), Out: &out, Run: rec.run,
		LookupUID: func(string) (string, error) { return "", errors.New("none") }})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.cmds) != 0 {
		t.Fatalf("dry run executed: %v", rec.cmds)
	}
	if left, _ := os.ReadDir(root); len(left) != 0 {
		t.Fatalf("dry run wrote files: %v", left)
	}
	if !strings.Contains(out.String(), "useradd") || !strings.Contains(out.String(), systemUnit) {
		t.Fatalf("dry run did not print the plan:\n%s", out.String())
	}
}

func TestUninstall(t *testing.T) {
	root := t.TempDir()
	rec := &recorder{}
	for _, p := range []string{systemUnit, systemBinary, systemLink} {
		full := filepath.Join(root, p)
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		_ = os.WriteFile(full, []byte("x"), 0o644)
	}
	if err := Uninstall(InstallOptions{Root: root, Exe: fakeExe(t), Out: &bytes.Buffer{}, Run: rec.run}); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(rec.cmds, "\n")
	for _, c := range []string{"systemctl disable --now kit-runner", "userdel --remove kit-runner"} {
		if !strings.Contains(joined, c) {
			t.Errorf("missing %q", c)
		}
	}
	for _, p := range []string{systemUnit, systemBinary, systemLink} {
		if _, err := os.Lstat(filepath.Join(root, p)); err == nil {
			t.Errorf("%s still there", p)
		}
	}
}

func TestRegisterSavesKeyPrivately(t *testing.T) {
	var got proto.RegisterRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(proto.RegisterResponse{RunnerID: "rid", TenantID: "tid", Name: "office-1"})
	}))
	defer srv.Close()
	state := filepath.Join(t.TempDir(), "state")
	id, err := Register(context.Background(), RegisterOptions{StateDir: state, URL: srv.URL + "/", Token: "tok", Version: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	if got.RegToken != "tok" || got.PubKey == "" || strings.Contains(got.PubKey, id.PrivateKey) {
		t.Fatalf("registration sent %+v", got)
	}
	fi, err := os.Stat(filepath.Join(state, identityFile))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("identity file mode = %v (%v), want 0600", fi.Mode().Perm(), err)
	}
	if di, _ := os.Stat(state); di.Mode().Perm() != 0o700 {
		t.Fatalf("state dir mode = %v, want 0700", di.Mode().Perm())
	}
	loaded, err := LoadIdentity(state)
	if err != nil || loaded.RunnerID != "rid" || loaded.URL != srv.URL {
		t.Fatalf("loaded %+v, %v", loaded, err)
	}
	if _, err := loaded.Key(); err != nil {
		t.Fatal(err)
	}
}

// `sudo kit-runner uninstall` used to resolve, through a symlink, to the
// copy the service user rewrites when it self-updates. Root now refuses
// to run a binary anyone else can rewrite, and install replaces an old
// link with a copy instead of writing through it.
func TestRootNeverRunsTheServiceUsersBinary(t *testing.T) {
	owner := func(uid uint32, mode os.FileMode) func(string) (uint32, os.FileMode, error) {
		return func(string) (uint32, os.FileMode, error) { return uid, mode, nil }
	}
	root := func() int { return 0 }
	for name, o := range map[string]InstallOptions{
		"owned by the service user": {ExeOwner: owner(993, 0o755)},
		"group-writable":            {ExeOwner: owner(0, 0o775)},
		"world-writable":            {ExeOwner: owner(0, 0o757)},
	} {
		rec := &recorder{}
		o.Exe, o.Out, o.Run, o.Euid = fakeExe(t), &bytes.Buffer{}, rec.run, root
		if err := Uninstall(o); err == nil || !strings.Contains(err.Error(), "refusing to run") || len(rec.cmds) != 0 {
			t.Errorf("uninstall as root from a binary %s: err=%v, ran %v", name, err, rec.cmds)
		}
		o.URL, o.Token = "https://kit.example", "kitreg_x"
		if err := Install(o); err == nil || !strings.Contains(err.Error(), "refusing to run") || len(rec.cmds) != 0 {
			t.Errorf("install as root from a binary %s: err=%v, ran %v", name, err, rec.cmds)
		}
	}

	// An old install's link is replaced, not written through.
	dir := t.TempDir()
	service := filepath.Join(dir, systemBinary)
	link := filepath.Join(dir, systemLink)
	for _, p := range []string{service, link} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(service, link); err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	err := Install(InstallOptions{
		URL: "https://kit.example", Token: "kitreg_x", Root: dir, Exe: fakeExe(t), Out: &bytes.Buffer{},
		Run: rec.run, LookupUID: func(string) (string, error) { return "993", nil }, Euid: func() int { return 1000 },
	})
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("%s is still not a regular file after install: %v %v", systemLink, fi, err)
	}
}
