package sandbox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/sandbox/proto"
	"github.com/mrdon/kit/internal/sandbox/runner"
)

// writeDist lays out a runner release the way build-runner-dist.sh does,
// signed with a test key when priv is non-nil.
func writeDist(t *testing.T, version string, bins map[string][]byte, priv ed25519.PrivateKey) string {
	t.Helper()
	dir := t.TempDir()
	var sums strings.Builder
	for arch, bin := range bins {
		name := "kit-runner-linux-" + arch
		if err := os.WriteFile(filepath.Join(dir, name), bin, 0o755); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(bin)
		sums.WriteString(hex.EncodeToString(sum[:]) + "  " + name + "\n")
		if priv != nil {
			sig := runner.SignRelease(priv, version, arch, bin)
			if err := os.WriteFile(filepath.Join(dir, name+".sig"), []byte(sig+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	_ = os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sums.String()), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "VERSION"), []byte(version+"\n"), 0o644)
	return dir
}

func get(t *testing.T, url string, header http.Header) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header = header
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, body
}

func TestRunnerDownloads(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	pub := priv.Public().(ed25519.PublicKey)
	bins := map[string][]byte{"amd64": []byte("amd64-binary"), "arm64": []byte("arm64-binary")}
	k := newKit(t, Options{DistDir: writeDist(t, "v1.4.0", bins, priv)})

	for query, want := range map[string]string{
		"": "amd64-binary", "?arch=amd64": "amd64-binary", "?arch=x86_64": "amd64-binary",
		"?arch=arm64": "arm64-binary", "?arch=aarch64": "arm64-binary",
	} {
		if code, body := get(t, k.url+proto.PathBinary+query, nil); code != 200 || string(body) != want {
			t.Errorf("binary%s = %d %q, want %q", query, code, body, want)
		}
	}
	if code, _ := get(t, k.url+proto.PathBinary+"?arch=../../etc/passwd", nil); code != http.StatusBadRequest {
		t.Errorf("bad arch: %d", code)
	}
	code, sums := get(t, k.url+proto.PathSums, nil)
	if code != 200 || !strings.Contains(string(sums), "kit-runner-linux-amd64") || !strings.Contains(string(sums), "kit-runner-linux-arm64") {
		t.Errorf("checksums: %d %q", code, sums)
	}

	// The manifest and detached signature verify against the public key,
	// exactly as the runner's self-update does.
	for arch, bin := range bins {
		code, raw := get(t, k.url+proto.PathManifest+"?arch="+arch, nil)
		var m proto.Manifest
		if code != 200 || json.Unmarshal(raw, &m) != nil || m.Version != "v1.4.0" || m.Arch != arch {
			t.Fatalf("manifest %s: %d %s", arch, code, raw)
		}
		if err := runner.VerifyRelease(pub, m, bin); err != nil {
			t.Errorf("served %s release does not verify: %v", arch, err)
		}
		if code, sig := get(t, k.url+proto.PathSig+"?arch="+arch, nil); code != 200 || strings.TrimSpace(string(sig)) != m.Signature {
			t.Errorf("detached signature for %s: %d", arch, code)
		}
	}

	// The console's download list.
	dl := k.svc.downloads()
	if len(dl) != 2 || !dl[0].Signed || !strings.HasSuffix(dl[0].URL, "/runner/kit-runner?arch=amd64") {
		t.Errorf("downloads = %+v", dl)
	}

	// Unsigned build: served, but marked unsigned and with no .sig.
	unsigned := newKit(t, Options{DistDir: writeDist(t, "v1.4.0", bins, nil)})
	if code, _ := get(t, unsigned.url+proto.PathSig, nil); code != http.StatusNotFound {
		t.Errorf("signature of an unsigned build: %d", code)
	}
	if dl := unsigned.svc.downloads(); len(dl) != 2 || dl[0].Signed {
		t.Errorf("unsigned downloads = %+v", dl)
	}
	// No binaries at all: a clear 404.
	none := newKit(t, Options{})
	if code, body := get(t, none.url+proto.PathBinary, nil); code != http.StatusNotFound || !strings.Contains(string(body), "make runner-dist") {
		t.Errorf("no dist: %d %q", code, body)
	}
}

// Self-update through Kit's real endpoints: a runner with the release key
// built in replaces its binary with the signed newer one and restarts; one
// offered an unsigned build stays put.
func TestSelfUpdateThroughKit(t *testing.T) {
	requireBwrap(t)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	pub := priv.Public().(ed25519.PublicKey)
	newBin := []byte("#!/bin/sh\necho v1.1.0\n")
	bins := map[string][]byte{runtime.GOARCH: newBin}

	start := func(k *kit) (*runner.Runner, string) {
		c := k.tenant()
		state, _ := k.register(c, NewRunner{})
		exe := filepath.Join(t.TempDir(), "kit-runner")
		if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
			t.Fatal(err)
		}
		r, err := runner.New(runner.Config{
			StateDir: state, HostRoot: true, Version: "v1.0.0", UpdateKey: pub, ExePath: exe,
			Limits: runner.LimitsOff, Logger: quietLog(), BackoffMin: 20 * time.Millisecond, BackoffMax: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		return r, exe
	}

	signed := newKit(t, Options{DistDir: writeDist(t, "v1.1.0", bins, priv)})
	r, exe := start(signed)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := r.Run(ctx); !errors.Is(err, runner.ErrRestart) {
		t.Fatalf("Run = %v, want ErrRestart after a signed update", err)
	}
	if got, _ := os.ReadFile(exe); !bytes.Equal(got, newBin) {
		t.Fatalf("binary after update = %q", got)
	}

	unsigned := newKit(t, Options{DistDir: writeDist(t, "v1.1.0", bins, nil)})
	r, exe = start(unsigned)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel2()
	if err := r.Run(ctx2); err != nil {
		t.Fatalf("Run with an unsigned release on offer = %v, want to keep running", err)
	}
	if got, _ := os.ReadFile(exe); string(got) != "old" {
		t.Fatal("an unsigned release was installed")
	}
}

// busyboxImage builds a root image tarball from a static busybox.
func busyboxImage(t *testing.T) []byte {
	t.Helper()
	path, err := exec.LookPath("busybox")
	if err != nil {
		t.Skip("skipping: no busybox to build a test image from")
	}
	if out, _ := exec.Command("file", "-L", path).Output(); !strings.Contains(string(out), "statically linked") {
		t.Skip("skipping: busybox here is not static, so it cannot be a root image on its own")
	}
	bin, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(h *tar.Header, body []byte) {
		h.Size = int64(len(body))
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(body)
	}
	add(&tar.Header{Name: "bin/", Typeflag: tar.TypeDir, Mode: 0o755}, nil)
	add(&tar.Header{Name: "bin/busybox", Typeflag: tar.TypeReg, Mode: 0o755}, bin)
	add(&tar.Header{Name: "bin/sh", Typeflag: tar.TypeSymlink, Linkname: "busybox"}, nil)
	add(&tar.Header{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0o755}, nil)
	add(&tar.Header{Name: "etc/image-marker", Typeflag: tar.TypeReg, Mode: 0o644}, []byte("from-image\n"))
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

// Image mode through the whole stack: a runner NOT started with
// --host-root fetches the image from Kit, checks its sha256, and runs the
// session on it with nothing of the host's filesystem in view.
func TestImageModeThroughKit(t *testing.T) {
	requireBwrap(t)
	image := busyboxImage(t)
	imageDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(imageDir, "test-1.tar.gz"), image, 0o644); err != nil {
		t.Fatal(err)
	}
	k := newKit(t, Options{ImageDir: imageDir, DefaultImage: "test-1"})
	c := k.tenant()

	// The image endpoint is for registered runners only.
	if code, _ := get(t, k.url+proto.PathImage+"?version=test-1", nil); code != http.StatusUnauthorized {
		t.Fatalf("anonymous image download: %d", code)
	}

	// An image-mode runner is only given sessions if it enforces limits.
	state, id := k.register(c, NewRunner{})
	r, err := runner.New(runner.Config{
		StateDir: state, Version: "v0.0.0-test", Limits: runner.LimitsRequire, Logger: quietLog(),
		BackoffMin: 20 * time.Millisecond, BackoffMax: 50 * time.Millisecond,
	})
	if err != nil {
		t.Skipf("skipping: image mode needs per-session limits, and this machine has no systemd user manager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = r.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	k.waitOnline(c, id)
	if got := k.svc.hub.info(c.TenantID)[id].rootMode; got != "image" {
		t.Fatalf("runner reports root mode %q, want image", got)
	}

	ident, _ := runner.LoadIdentity(state)
	key, _ := ident.Key()
	tok, _ := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claimsFor(id, c.TenantID, time.Minute)).SignedString(key)
	if code, body := get(t, k.url+proto.PathImage+"?version=test-1", http.Header{"Authorization": {"Bearer " + tok}}); code != 200 || !bytes.Equal(body, image) {
		t.Fatalf("runner image download: %d, %d bytes", code, len(body))
	}
	if code, _ := get(t, k.url+proto.PathImage+"?version=../x", http.Header{"Authorization": {"Bearer " + tok}}); code != http.StatusNotFound {
		t.Fatalf("image path traversal: %d", code)
	}

	sess, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: c.TenantID})
	if err != nil {
		t.Fatalf("Open in image mode: %v", err)
	}
	defer sess.Close(ctx)
	res, err := sess.Exec(ctx, `busybox cat /etc/image-marker; busybox ls /usr 2>&1; busybox touch /etc/x 2>&1`, 30*time.Second)
	if err != nil || !strings.HasPrefix(res.Stdout, "from-image\n") {
		t.Fatalf("image-mode exec: %+v, %v", res, err)
	}
	if !strings.Contains(res.Stdout, "No such file") || !strings.Contains(res.Stdout, "Read-only") {
		t.Fatalf("host /usr visible, or the image root is writable:\n%s", res.Stdout)
	}
	row, _ := getSession(ctx, k.pool, c.TenantID, mustUUID(sess.ID()))
	if row == nil || row.ImageVersion != "test-1" {
		t.Fatalf("session row image = %+v", row)
	}

	// An image Kit does not have is an error, not a silent fallback.
	if _, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: c.TenantID, Image: "missing-9"}); err == nil || errors.Is(err, agents.ErrNoRunner) {
		t.Fatalf("Open with an unknown image = %v", err)
	}
}

func TestDevTokenEndpoint(t *testing.T) {
	k := newKit(t, Options{DevTokens: true})
	c := k.tenant()
	var slug string
	if err := k.pool.QueryRow(context.Background(), `SELECT slug FROM tenants WHERE id = $1`, c.TenantID).Scan(&slug); err != nil {
		t.Fatal(err)
	}
	post := func(url string, header http.Header) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, url, nil)
		req.Header = header
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(body)
	}
	// The test user is not in the admin role, so there is no admin yet.
	if code, body := post(k.url+"/runner/dev-token?slug="+slug, nil); code != http.StatusBadRequest || !strings.Contains(body, "no admin user") {
		t.Fatalf("dev token with no admin: %d %s", code, body)
	}
	// Anything that came through a proxy is refused.
	if code, _ := post(k.url+"/runner/dev-token?slug="+slug, http.Header{"X-Forwarded-For": {"203.0.113.9"}}); code != http.StatusForbidden {
		t.Fatalf("proxied dev token request: %d", code)
	}
	// Not mounted at all outside dev.
	prod := newKit(t, Options{})
	if code, _ := post(prod.url+"/runner/dev-token?slug="+slug, nil); code == http.StatusOK || code == http.StatusBadRequest {
		t.Fatalf("dev token endpoint exists without DevTokens: %d", code)
	}
}

// The real sandbox image (scripts/build-runner-image.sh), end to end. It
// is 100 MB and needs Docker to build, so this runs only when pointed at
// one:
//
//	make runner-image IMAGE_VERSION=dev-1
//	KIT_RUNNER_TEST_IMAGE=$PWD/dist/runner-images/dev-1.tar.gz go test -run TestRealSandboxImage ./internal/sandbox/
func TestRealSandboxImage(t *testing.T) {
	path := os.Getenv("KIT_RUNNER_TEST_IMAGE")
	if path == "" {
		t.Skip("skipping: set KIT_RUNNER_TEST_IMAGE to a tarball from scripts/build-runner-image.sh to test the real image")
	}
	requireBwrap(t)
	version := strings.TrimSuffix(filepath.Base(path), ".tar.gz")
	k := newKit(t, Options{ImageDir: filepath.Dir(path), DefaultImage: version})
	c := k.tenant()
	// An image-mode runner is only given sessions if it enforces limits.
	state, id := k.register(c, NewRunner{})
	r, err := runner.New(runner.Config{
		StateDir: state, Version: "v0.0.0-test", Limits: runner.LimitsRequire, Logger: quietLog(),
		BackoffMin: 20 * time.Millisecond, BackoffMax: 50 * time.Millisecond,
	})
	if err != nil {
		t.Skipf("skipping: image mode needs per-session limits, and this machine has no systemd user manager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = r.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	k.waitOnline(c, id)

	sess, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: c.TenantID})
	if err != nil {
		t.Fatalf("Open (first use downloads and unpacks the image): %v", err)
	}
	defer sess.Close(ctx)
	if err := sess.WriteFile(ctx, "keep/in.csv", []byte("beer,pints\nipa,20\nstout,22\n")); err != nil {
		t.Fatal(err)
	}
	script := `python3 -c "
import pandas, openpyxl, pypdf
df = pandas.read_csv('/workspace/keep/in.csv')
df.to_excel('/workspace/keep/out.xlsx', index=False)
print(int(df.pints.sum()))
"; cat /etc/debian_version; ls /home 2>&1; grep -c : /proc/net/dev`
	res, err := sess.Exec(ctx, script, 2*time.Minute)
	if err != nil {
		t.Fatalf("pandas in the real image: %+v, %v", res, err)
	}
	lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	if lines[0] != "42" || !strings.HasPrefix(lines[1], "12.") || lines[len(lines)-1] != "1" {
		t.Fatalf("unexpected output from the real image:\n%s\n%s", res.Stdout, res.Stderr)
	}
	xlsx, err := sess.ReadFile(ctx, "keep/out.xlsx")
	if err != nil || !bytes.HasPrefix(xlsx, []byte("PK")) {
		t.Fatalf("reading the spreadsheet pandas wrote: %d bytes, %v", len(xlsx), err)
	}
}
