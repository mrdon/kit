package runner

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// maxImageBytes caps an unpacked image, against a decompression bomb.
const maxImageBytes = 8 << 30

var (
	imageVersionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	sha256RE       = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// imageFetcher downloads the image tarball for a version.
type imageFetcher func(ctx context.Context, version string) (io.ReadCloser, error)

// imageCache holds unpacked root images under <state>/images, one
// directory per (version, digest). An image is fetched once, checked
// against the sha256 Kit named, unpacked, and from then on only mounted
// read-only.
type imageCache struct {
	dir   string
	fetch imageFetcher
	mu    sync.Mutex
}

// root returns the unpacked rootfs for version, fetching it if needed.
func (c *imageCache) root(ctx context.Context, version, sum string) (string, error) {
	if !imageVersionRE.MatchString(version) || !sha256RE.MatchString(sum) {
		return "", errors.New("image version or sha256 is malformed")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// The cache key is the whole digest: a prefix would let an image
	// that merely shares its first bytes stand in for the one Kit named.
	base := filepath.Join(c.dir, version+"-"+sum)
	rootfs := filepath.Join(base, "rootfs")
	if done, err := os.ReadFile(filepath.Join(base, ".complete")); err == nil && strings.TrimSpace(string(done)) == sum {
		return rootfs, nil
	}
	if c.fetch == nil {
		return "", errors.New("no image source configured")
	}
	if err := wipe(base); err != nil {
		return "", fmt.Errorf("clearing a half-unpacked image: %w", err)
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", fmt.Errorf("creating image directory: %w", err)
	}
	tarball := filepath.Join(base, "image.tar.gz")
	if err := c.download(ctx, version, sum, tarball); err != nil {
		_ = wipe(base)
		return "", err
	}
	if err := unpackImage(tarball, rootfs); err != nil {
		_ = wipe(base)
		return "", fmt.Errorf("unpacking image: %w", err)
	}
	_ = os.Remove(tarball)
	if err := os.WriteFile(filepath.Join(base, ".complete"), []byte(sum+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("marking image complete: %w", err)
	}
	return rootfs, nil
}

// download saves the tarball and refuses it unless its sha256 matches.
func (c *imageCache) download(ctx context.Context, version, sum, dest string) error {
	body, err := c.fetch(ctx, version)
	if err != nil {
		return fmt.Errorf("fetching image %s: %w", version, err)
	}
	defer body.Close()
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("creating image file: %w", err)
	}
	h := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(f, h), body)
	if err := f.Close(); copyErr == nil {
		copyErr = err
	}
	if copyErr != nil {
		return fmt.Errorf("downloading image %s: %w", version, copyErr)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		return fmt.Errorf("image %s failed its sha256 check (got %s, want %s)", version, got, sum)
	}
	return nil
}

// unpackImage extracts a gzipped tar into dest. Entries are written
// through os.Root, so a hostile archive cannot place anything outside
// dest, by "..", an absolute name or a symlink planted earlier in the
// archive. Devices and other special files are skipped; setuid bits are
// dropped.
func unpackImage(tarball, dest string) error {
	f, err := os.Open(tarball)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()

	tr := tar.NewReader(gz)
	var total int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := path.Clean(strings.TrimPrefix(hdr.Name, "/"))
		if name == "." {
			continue
		}
		if !filepath.IsLocal(name) {
			return fmt.Errorf("archive entry %q leaves the image", hdr.Name)
		}
		if total += hdr.Size; total > maxImageBytes {
			return errors.New("image is larger than 8 GB unpacked")
		}
		if err := unpackEntry(root, tr, hdr, name); err != nil {
			return fmt.Errorf("entry %q: %w", hdr.Name, err)
		}
	}
	// Mount points bwrap needs; the root is read-only, so they must
	// exist in the image already.
	for _, d := range []string{"proc", "dev", "tmp", "workspace"} {
		if err := root.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("creating /%s in image: %w", d, err)
		}
	}
	return nil
}

func unpackEntry(root *os.Root, tr *tar.Reader, hdr *tar.Header, name string) error {
	if parent := path.Dir(name); parent != "." {
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return err
		}
	}
	perm := os.FileMode(hdr.Mode).Perm()
	switch hdr.Typeflag {
	case tar.TypeDir:
		// Owner-writable so files can be placed inside and the cache
		// can be removed later.
		if err := root.MkdirAll(name, perm|0o700); err != nil {
			return err
		}
		return root.Chmod(name, perm|0o700)
	case tar.TypeReg:
		_ = root.Remove(name)
		out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm|0o400)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, tr); err != nil { //nolint:gosec // size capped by the caller's running total
			out.Close()
			return err
		}
		return out.Close()
	case tar.TypeSymlink:
		_ = root.Remove(name)
		return root.Symlink(hdr.Linkname, name)
	case tar.TypeLink:
		_ = root.Remove(name)
		return root.Link(path.Clean(strings.TrimPrefix(hdr.Linkname, "/")), name)
	default:
		return nil // devices, FIFOs: not needed, bwrap provides /dev
	}
}
