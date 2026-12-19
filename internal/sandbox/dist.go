package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

// distStore serves the files runners download from Kit, straight from
// disk:
//
//   - dir: the runner release, as scripts/build-runner-dist.sh lays it
//     out (kit-runner-linux-<arch>, each with an optional .sig, plus
//     SHA256SUMS and VERSION). The Docker image carries one built from the
//     same commit as Kit.
//   - imageDir: sandbox root images, <version>.tar.gz, as
//     scripts/build-runner-image.sh writes them.
//
// Either may be absent; the endpoints then answer 404 and say why.
type distStore struct {
	dir      string
	imageDir string

	mu   sync.Mutex
	sums map[string]cachedSum
}

type cachedSum struct {
	mod  time.Time
	size int64
	sum  string
}

var imageVersionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// normalizeArch maps what a user or uname might say to a Go architecture.
// Empty means amd64.
func normalizeArch(a string) (string, bool) {
	switch strings.ToLower(a) {
	case "", "amd64", "x86_64":
		return "amd64", true
	case "arm64", "aarch64":
		return "arm64", true
	default:
		return "", false
	}
}

func (d *distStore) binaryPath(arch string) string {
	return filepath.Join(d.dir, "kit-runner-linux-"+arch)
}

// version is the release in dir, or "" if there is none.
func (d *distStore) version() string {
	if d.dir == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(d.dir, "VERSION"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// report says at startup what this Kit can hand to runners, and says it
// loudly when runner self-update cannot work: until the owner creates the
// release key and a signed release exists, every deploy serves unsigned
// binaries and runners stay on the version they were installed with.
func (d *distStore) report() {
	version, arches := d.version(), d.arches()
	if version == "" || len(arches) == 0 {
		slog.Warn("sandbox runners: this Kit carries no kit-runner binaries, so the install command will not work (build them with: make runner-dist)")
		return
	}
	var unsigned []string
	for _, a := range arches {
		if m, err := d.manifest(a); err != nil || m.Signature == "" {
			unsigned = append(unsigned, a)
		}
	}
	if len(unsigned) == 0 {
		slog.Info("sandbox runners: serving signed kit-runner release", "version", version, "arches", arches)
		return
	}
	slog.Warn("SANDBOX RUNNER SELF-UPDATE IS INERT: the kit-runner binaries this Kit serves are not signed, so no runner will update itself to them. "+
		"They install and run normally. To turn self-update on, create the release key (kit-runner release-keygen), commit cmd/kit-runner/release.pub, "+
		"and publish a signed release (docs/agent-sandbox-operations.md).",
		"version", version, "unsigned", unsigned)
}

// arches lists the architectures a binary exists for.
func (d *distStore) arches() []string {
	var out []string
	for _, a := range []string{"amd64", "arm64"} {
		if d.dir == "" {
			break
		}
		if _, err := os.Stat(d.binaryPath(a)); err == nil {
			out = append(out, a)
		}
	}
	return out
}

// sha256Of hashes a file, remembering the answer until the file changes.
func (d *distStore) sha256Of(path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if c, ok := d.sums[path]; ok && c.mod.Equal(fi.ModTime()) && c.size == fi.Size() {
		return c.sum, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	if d.sums == nil {
		d.sums = map[string]cachedSum{}
	}
	sum := hex.EncodeToString(h.Sum(nil))
	d.sums[path] = cachedSum{mod: fi.ModTime(), size: fi.Size(), sum: sum}
	return sum, nil
}

// manifest describes the release for one architecture. Signature is empty
// for an unsigned build, which runners refuse to self-update to.
func (d *distStore) manifest(arch string) (*proto.Manifest, error) {
	version := d.version()
	if version == "" {
		return nil, errors.New("no runner release on this Kit")
	}
	sum, err := d.sha256Of(d.binaryPath(arch))
	if err != nil {
		return nil, fmt.Errorf("no runner binary for %s", arch)
	}
	m := &proto.Manifest{Version: version, Arch: arch, SHA256: sum}
	if sig, err := os.ReadFile(d.binaryPath(arch) + ".sig"); err == nil {
		m.Signature = strings.TrimSpace(string(sig))
	}
	return m, nil
}

func (d *distStore) imagePath(version string) string {
	return filepath.Join(d.imageDir, version+".tar.gz")
}

// image resolves the image a session should run on: the one asked for,
// else the default. Both empty returns "", "": the runner uses its own
// root, which only a --host-root development runner has.
func (d *distStore) image(requested, fallback string) (version, sum string, err error) {
	version = requested
	if version == "" {
		version = fallback
	}
	if version == "" {
		return "", "", nil
	}
	if !imageVersionRE.MatchString(version) || d.imageDir == "" {
		return "", "", fmt.Errorf("sandbox image %q is not available on this Kit", version)
	}
	sum, err = d.sha256Of(d.imagePath(version))
	if err != nil {
		return "", "", fmt.Errorf("sandbox image %q is not available on this Kit", version)
	}
	return version, sum, nil
}
