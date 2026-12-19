package runner

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

func testKeys(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func signedManifest(priv ed25519.PrivateKey, version string, bin []byte) proto.Manifest {
	sum := sha256.Sum256(bin)
	return proto.Manifest{
		Version: version, Arch: runtime.GOARCH, SHA256: hex.EncodeToString(sum[:]),
		Signature: SignRelease(priv, version, runtime.GOARCH, bin),
	}
}

func TestVerifyRelease(t *testing.T) {
	pub, priv := testKeys(t)
	otherPub, otherPriv := testKeys(t)
	bin := []byte("the new binary")
	good := signedManifest(priv, "v1.2.3", bin)
	if err := VerifyRelease(pub, good, bin); err != nil {
		t.Fatalf("good release refused: %v", err)
	}
	cases := map[string]func() (ed25519.PublicKey, proto.Manifest, []byte){
		"tampered binary": func() (ed25519.PublicKey, proto.Manifest, []byte) { return pub, good, []byte("evil") },
		"wrong key":       func() (ed25519.PublicKey, proto.Manifest, []byte) { return otherPub, good, bin },
		"signed by another": func() (ed25519.PublicKey, proto.Manifest, []byte) {
			return pub, signedManifest(otherPriv, "v1.2.3", bin), bin
		},
		"unsigned": func() (ed25519.PublicKey, proto.Manifest, []byte) {
			m := good
			m.Signature = ""
			return pub, m, bin
		},
		// An old signature replayed under a newer version number.
		"version relabelled": func() (ed25519.PublicKey, proto.Manifest, []byte) {
			m := good
			m.Version = "v9.9.9"
			return pub, m, bin
		},
		"arch relabelled": func() (ed25519.PublicKey, proto.Manifest, []byte) {
			m := good
			m.Arch = "riscv64"
			return pub, m, bin
		},
		"no key built in": func() (ed25519.PublicKey, proto.Manifest, []byte) { return nil, good, bin },
	}
	for name, mk := range cases {
		key, m, b := mk()
		if err := VerifyRelease(key, m, b); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		cand, cur string
		want      bool
	}{
		{"v1.0.1", "v1.0.0", true}, {"v1.10.0", "v1.9.9", true}, {"v2.0.0", "v1.9.9", true},
		{"v1.0.0", "v1.0.0", false}, {"v1.0.0", "v1.0.1", false},
		{"v1.0.1", "dev", false}, {"dev", "v1.0.0", false}, {"v1.0.1", "v1.0.0-3-gabc-dirty", false}, {"", "v1.0.0", false},
	} {
		if got := newer(c.cand, c.cur); got != c.want {
			t.Errorf("newer(%q, %q) = %v, want %v", c.cand, c.cur, got, c.want)
		}
	}
}

// updateServer plays Kit's download endpoints.
func updateServer(t *testing.T, m proto.Manifest, bin []byte) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+proto.PathManifest, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Error("update request carried no token")
		}
		_ = json.NewEncoder(w).Encode(m)
	})
	mux.HandleFunc("GET "+proto.PathBinary, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(bin) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func updatingRunner(t *testing.T, url, version string, pub ed25519.PublicKey) *Runner {
	t.Helper()
	_, key := testKeys(t)
	return &Runner{
		cfg:  Config{Version: version, UpdateKey: pub},
		id:   &Identity{RunnerID: "r", TenantID: "t", URL: url, PrivateKey: base64.StdEncoding.EncodeToString(key)},
		key:  key,
		http: http.DefaultClient,
		log:  quietLog(),
	}
}

func TestSelfUpdateInstallsOnlyASignedNewerRelease(t *testing.T) {
	pub, priv := testKeys(t)
	_, attacker := testKeys(t)
	newBin := []byte("#!/bin/sh\necho new\n")
	dest := filepath.Join(t.TempDir(), "kit-runner")
	reset := func() {
		if err := os.WriteFile(dest, []byte("old"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	reset()
	srv := updateServer(t, signedManifest(priv, "v1.1.0", newBin), newBin)
	if err := updatingRunner(t, srv.URL, "v1.0.0", pub).update(context.Background(), dest); err != nil {
		t.Fatalf("signed upgrade refused: %v", err)
	}
	got, _ := os.ReadFile(dest)
	fi, _ := os.Stat(dest)
	if string(got) != string(newBin) || fi.Mode().Perm()&0o100 == 0 {
		t.Fatalf("binary not replaced with an executable: %q %v", got, fi.Mode())
	}

	refused := map[string]*httptest.Server{
		"signed by another key": updateServer(t, signedManifest(attacker, "v1.1.0", newBin), newBin),
		"binary swapped":        updateServer(t, signedManifest(priv, "v1.1.0", newBin), []byte("evil")),
		"downgrade":             updateServer(t, signedManifest(priv, "v0.9.0", newBin), newBin),
		"same version":          updateServer(t, signedManifest(priv, "v1.0.0", newBin), newBin),
	}
	for name, srv := range refused {
		reset()
		if err := updatingRunner(t, srv.URL, "v1.0.0", pub).update(context.Background(), dest); err == nil {
			t.Errorf("%s: update was installed", name)
		}
		if got, _ := os.ReadFile(dest); string(got) != "old" {
			t.Errorf("%s: binary was replaced", name)
		}
	}
}

func TestMaybeUpdateIsOffWithoutKeyOrOnDevBuilds(t *testing.T) {
	pub, _ := testKeys(t)
	state := t.TempDir()
	mk := func(version string, key ed25519.PublicKey) *Runner {
		r := updatingRunner(t, "http://127.0.0.1:1", version, key)
		var err error
		if r.mgr, err = newManager(state, &bwrapper{}, &imageCache{}, true, quietLog()); err != nil {
			t.Fatal(err)
		}
		return r
	}
	// None of these may even try to download (the URL is unreachable; a
	// try would just fail, so assert on the cheap gate instead).
	if mk("v1.0.0", nil).maybeUpdate(context.Background(), "v2.0.0") {
		t.Error("updated with no release key built in")
	}
	if mk("dev", pub).maybeUpdate(context.Background(), "v2.0.0") {
		t.Error("a dev build self-updated")
	}
	if mk("v2.0.0", pub).maybeUpdate(context.Background(), "v1.0.0") {
		t.Error("downgraded")
	}
}

// A runner that cannot update must not download the binary again on every
// reconnect: it checks what is cheap first (is the release signed, can
// the binary be replaced at all), and after a failure it waits.
func TestFailedUpdateBacksOff(t *testing.T) {
	pub, priv := testKeys(t)
	newBin := []byte("#!/bin/sh\necho new\n")
	serve := func(m proto.Manifest) (url string, manifests, binaries *int) {
		manifests, binaries = new(int), new(int)
		mux := http.NewServeMux()
		mux.HandleFunc("GET "+proto.PathManifest, func(w http.ResponseWriter, _ *http.Request) {
			*manifests++
			_ = json.NewEncoder(w).Encode(m)
		})
		mux.HandleFunc("GET "+proto.PathBinary, func(w http.ResponseWriter, _ *http.Request) {
			*binaries++
			_, _ = w.Write(newBin)
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		return srv.URL, manifests, binaries
	}
	mk := func(url, exe string) *Runner {
		r := updatingRunner(t, url, "v1.0.0", pub)
		r.cfg.ExePath = exe
		var err error
		if r.mgr, err = newManager(t.TempDir(), &bwrapper{}, &imageCache{}, true, quietLog()); err != nil {
			t.Fatal(err)
		}
		return r
	}
	exe := filepath.Join(t.TempDir(), "kit-runner")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Unsigned release (the state until the owner creates the key): the
	// binary is never fetched, and the manifest is asked for once.
	unsigned := signedManifest(priv, "v1.1.0", newBin)
	unsigned.Signature = ""
	url, manifests, binaries := serve(unsigned)
	r := mk(url, exe)
	for range 5 {
		if r.maybeUpdate(context.Background(), "v1.1.0") {
			t.Fatal("an unsigned release was installed")
		}
	}
	if *binaries != 0 || *manifests != 1 {
		t.Fatalf("5 reconnects made %d manifest and %d binary downloads; want 1 and 0", *manifests, *binaries)
	}

	// A binary this process cannot replace (the old root-owned install):
	// found out before downloading, and not retried each reconnect.
	if os.Geteuid() != 0 {
		locked := t.TempDir()
		stuck := filepath.Join(locked, "kit-runner")
		_ = os.WriteFile(stuck, []byte("old"), 0o755)
		_ = os.Chmod(locked, 0o555)
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		url, manifests, binaries = serve(signedManifest(priv, "v1.1.0", newBin))
		r = mk(url, stuck)
		for range 5 {
			if r.maybeUpdate(context.Background(), "v1.1.0") {
				t.Fatal("updated a binary in a read-only directory")
			}
		}
		if *binaries != 0 || *manifests != 1 {
			t.Fatalf("read-only install: %d manifest and %d binary downloads; want 1 and 0", *manifests, *binaries)
		}
	}

	// After the wait it tries again, and a good release goes in.
	url, _, binaries = serve(signedManifest(priv, "v1.1.0", newBin))
	r = mk(url, exe)
	r.cfg.UpdateRetry = time.Hour
	r.updateFailed = time.Now().Add(-2 * time.Hour)
	if !r.maybeUpdate(context.Background(), "v1.1.0") || *binaries != 1 {
		t.Fatalf("a signed release was not installed after the back-off (binary downloads: %d)", *binaries)
	}
	if got, _ := os.ReadFile(exe); string(got) != string(newBin) {
		t.Fatalf("binary = %q", got)
	}
	if left, _ := filepath.Glob(exe + ".*"); len(left) != 0 {
		t.Fatalf("update left temporary files: %v", left)
	}
}
