package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

type tarEntry struct {
	name, link string
	typ        byte
	mode       int64
	body       []byte
}

func makeImage(t *testing.T, entries []tarEntry) (data []byte, sum string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: e.mode, Linkname: e.link, Size: int64(len(e.body))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(h[:])
}

func cacheServing(t *testing.T, data []byte, fetches *int) *imageCache {
	t.Helper()
	return &imageCache{dir: t.TempDir(), fetch: func(context.Context, string) (io.ReadCloser, error) {
		*fetches++
		return io.NopCloser(bytes.NewReader(data)), nil
	}}
}

func TestImageIsVerifiedCachedAndUnpacked(t *testing.T) {
	data, sum := makeImage(t, []tarEntry{
		{name: "bin/", typ: tar.TypeDir, mode: 0o555},
		{name: "bin/tool", typ: tar.TypeReg, mode: 0o4755, body: []byte("#!/bin/sh\n")},
		{name: "bin/alias", typ: tar.TypeSymlink, link: "/bin/tool"},
		{name: "dev/null", typ: tar.TypeChar},
	})
	var fetches int
	c := cacheServing(t, data, &fetches)
	rootfs, err := c.root(context.Background(), "v1", sum)
	if err != nil {
		t.Fatalf("root: %v", err)
	}
	fi, err := os.Stat(filepath.Join(rootfs, "bin", "tool"))
	if err != nil || fi.Mode()&os.ModeSetuid != 0 {
		t.Fatalf("tool: %v mode %v (setuid must be dropped)", err, fi.Mode())
	}
	if l, _ := os.Readlink(filepath.Join(rootfs, "bin", "alias")); l != "/bin/tool" {
		t.Fatalf("symlink = %q", l)
	}
	if _, err := os.Lstat(filepath.Join(rootfs, "dev", "null")); err == nil {
		t.Fatal("a device node was unpacked")
	}
	for _, d := range []string{"proc", "dev", "tmp", "workspace"} {
		if fi, err := os.Stat(filepath.Join(rootfs, d)); err != nil || !fi.IsDir() {
			t.Fatalf("mount point /%s missing from unpacked image", d)
		}
	}
	if _, err := c.root(context.Background(), "v1", sum); err != nil || fetches != 1 {
		t.Fatalf("second use fetched again (fetches=%d, err=%v)", fetches, err)
	}
}

func TestImageWithWrongDigestIsRefused(t *testing.T) {
	data, _ := makeImage(t, []tarEntry{{name: "x", typ: tar.TypeReg, mode: 0o644, body: []byte("x")}})
	var fetches int
	c := cacheServing(t, data, &fetches)
	_, err := c.root(context.Background(), "v1", strings.Repeat("0", 64))
	if err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("tampered image accepted: %v", err)
	}
	if left, _ := os.ReadDir(c.dir); len(left) != 0 {
		t.Fatalf("refused image left files behind: %v", left)
	}
	for _, bad := range [][2]string{{"../v1", strings.Repeat("0", 64)}, {"v1", "nothex"}, {"", ""}} {
		if _, err := c.root(context.Background(), bad[0], bad[1]); err == nil {
			t.Errorf("malformed version/digest %v accepted", bad)
		}
	}
}

// A hostile archive must not be able to write outside the image directory.
func TestImageUnpackCannotEscape(t *testing.T) {
	victim := t.TempDir()
	cases := map[string][]tarEntry{
		"dotdot":   {{name: "../../escaped", typ: tar.TypeReg, mode: 0o644, body: []byte("x")}},
		"symlink":  {{name: "out", typ: tar.TypeSymlink, link: victim}, {name: "out/escaped", typ: tar.TypeReg, mode: 0o644, body: []byte("x")}},
		"hardlink": {{name: "h", typ: tar.TypeLink, link: "../../../etc/passwd"}},
	}
	for name, entries := range cases {
		data, sum := makeImage(t, entries)
		var fetches int
		c := cacheServing(t, data, &fetches)
		if _, err := c.root(context.Background(), "v1", sum); err == nil {
			t.Errorf("%s: hostile image was accepted", name)
		}
		if left, _ := os.ReadDir(victim); len(left) != 0 {
			t.Fatalf("%s: wrote outside the image: %v", name, left)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(c.dir), "escaped")); err == nil {
			t.Fatalf("%s: wrote above the cache directory", name)
		}
	}
}

// Image mode end to end: a root built from a static busybox, mounted
// read-only, with nothing of the host visible.
func TestImageModeRunsOnTheImageOnly(t *testing.T) {
	requireBwrap(t)
	busybox, err := exec.LookPath("busybox")
	if err != nil {
		t.Skip("skipping: no busybox to build a test image from")
	}
	bin, err := os.ReadFile(busybox)
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := exec.Command("file", "-L", busybox).Output(); !strings.Contains(string(out), "statically linked") {
		t.Skip("skipping: busybox here is not static, so it cannot be a root image on its own")
	}
	data, sum := makeImage(t, []tarEntry{
		{name: "bin/", typ: tar.TypeDir, mode: 0o755},
		{name: "bin/busybox", typ: tar.TypeReg, mode: 0o755, body: bin},
		{name: "bin/sh", typ: tar.TypeSymlink, link: "busybox"},
		{name: "etc/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/image-marker", typ: tar.TypeReg, mode: 0o644, body: []byte("from-image\n")},
	})
	var fetches int
	state := t.TempDir()
	bw, err := newBwrapper("", LimitsOff)
	if err != nil {
		t.Fatal(err)
	}
	c := cacheServing(t, data, &fetches)
	m, err := newManager(state, bw, c, false, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.closeAll)
	id := uuid.NewString()
	res, rerr := m.open(context.Background(), proto.SessionOpenParams{SessionID: id, Image: "v1", ImageSHA256: sum})
	if rerr != nil || res.RootMode != string(RootImage) {
		t.Fatalf("open: %+v %v", res, rerr)
	}
	s, _ := m.get(id)
	out, rerr := m.exec(context.Background(), s,
		`busybox cat /etc/image-marker; busybox ls /usr 2>&1; busybox touch /etc/x 2>&1; echo hi > /workspace/tmp/f; busybox cat /workspace/tmp/f`,
		30*time.Second, nil)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if !strings.HasPrefix(out.Stdout, "from-image\n") || !strings.HasSuffix(out.Stdout, "hi\n") {
		t.Fatalf("image-mode exec: %+v", out)
	}
	if !strings.Contains(out.Stdout, "No such file") || !strings.Contains(out.Stdout, "Read-only") {
		t.Fatalf("host /usr visible or image root writable: %s", out.Stdout)
	}
}

// The cache is keyed by the whole digest. Two images that share a prefix
// of it (which is all the cache used to compare) are different images.
func TestImageCacheComparesTheWholeDigest(t *testing.T) {
	data, sum := makeImage(t, []tarEntry{{name: "x", typ: tar.TypeReg, mode: 0o644, body: []byte("x")}})
	var fetches int
	c := cacheServing(t, data, &fetches)
	if _, err := c.root(context.Background(), "v1", sum); err != nil {
		t.Fatal(err)
	}
	// Same version, same first 16 hex digits, different image.
	lookalike := sum[:16] + strings.Repeat("0", 48)
	if lookalike == sum {
		t.Skip("improbable digest")
	}
	rootfs, err := c.root(context.Background(), "v1", lookalike)
	if err == nil {
		t.Fatalf("an image whose digest only shares a prefix was served from the cache: %s", rootfs)
	}
	if fetches != 2 {
		t.Fatalf("fetches = %d; the lookalike should have been fetched and then refused", fetches)
	}
	// A completion marker that does not carry the digest is not trusted.
	base := filepath.Join(c.dir, "v1-"+sum)
	if err := os.WriteFile(filepath.Join(base, ".complete"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.root(context.Background(), "v1", sum); err != nil || fetches != 3 {
		t.Fatalf("a marker without the digest was trusted (fetches=%d, err=%v)", fetches, err)
	}
}
