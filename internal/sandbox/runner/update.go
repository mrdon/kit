package runner

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

// maxBinaryBytes caps a downloaded runner binary.
const maxBinaryBytes = 200 << 20

// get fetches a path from Kit, signed with the runner's token.
func (r *Runner) get(ctx context.Context, pathAndQuery string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.id.URL+pathAndQuery, nil)
	if err != nil {
		return nil, err
	}
	tok, err := r.token()
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := r.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		res.Body.Close()
		return nil, fmt.Errorf("unexpected answer from Kit (%d): %s", res.StatusCode, strings.TrimSpace(string(body)))
	}
	return res, nil
}

func (r *Runner) fetchImage(ctx context.Context, version string) (io.ReadCloser, error) {
	res, err := r.get(ctx, proto.PathImage+"?version="+version)
	if err != nil {
		return nil, err
	}
	return res.Body, nil
}

// VerifyRelease checks a downloaded binary against its manifest: the
// digest must match, and the signature must be the release key's over the
// version, architecture and digest. A manifest with no signature fails.
func VerifyRelease(key ed25519.PublicKey, m proto.Manifest, binary []byte) error {
	if len(key) != ed25519.PublicKeySize {
		return errors.New("no release key is built into this runner")
	}
	sum := sha256.Sum256(binary)
	if hex.EncodeToString(sum[:]) != m.SHA256 {
		return errors.New("binary does not match the manifest's sha256")
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(m.Signature))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errors.New("release is not signed")
	}
	if !ed25519.Verify(key, proto.SignedMessage(m.Version, m.Arch, m.SHA256), sig) {
		return errors.New("release signature does not verify against the built-in key")
	}
	return nil
}

// SignRelease signs a release the way VerifyRelease checks it.
func SignRelease(key ed25519.PrivateKey, version, arch string, binary []byte) string {
	sum := sha256.Sum256(binary)
	sig := ed25519.Sign(key, proto.SignedMessage(version, arch, hex.EncodeToString(sum[:])))
	return base64.StdEncoding.EncodeToString(sig)
}

// newer reports whether candidate is a strictly higher vMAJOR.MINOR.PATCH
// than current. Anything that does not parse (a dev build, a dirty tree)
// is never "newer" and never updated from, so only releases self-update
// and only forwards.
func newer(candidate, current string) bool {
	a, okA := proto.ParseVersion(candidate)
	b, okB := proto.ParseVersion(current)
	if !okA || !okB {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

// maybeUpdate replaces this binary when Kit serves a newer signed release
// and no session is open. It reports whether the process should restart.
// Every failure is logged and ignored: a runner that cannot update keeps
// working on the version it has.
func (r *Runner) maybeUpdate(ctx context.Context, latest string) bool {
	if len(r.cfg.UpdateKey) == 0 || !newer(latest, r.cfg.Version) || len(r.mgr.ids()) > 0 {
		return false
	}
	exe := r.cfg.ExePath
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			r.log.Warn("self-update: cannot find own binary", "error", err)
			return false
		}
	}
	if err := r.update(ctx, exe); err != nil {
		r.log.Warn("self-update failed; staying on this version", "latest", latest, "error", err)
		return false
	}
	r.log.Info("self-update installed; restarting", "version", latest)
	return true
}

// update downloads, verifies and installs the release over dest.
func (r *Runner) update(ctx context.Context, dest string) error {
	arch := runtime.GOARCH
	res, err := r.get(ctx, proto.PathManifest+"?arch="+arch)
	if err != nil {
		return fmt.Errorf("fetching manifest: %w", err)
	}
	var m proto.Manifest
	err = json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&m)
	res.Body.Close()
	if err != nil {
		return fmt.Errorf("reading manifest: %w", err)
	}
	if m.Arch != arch || !newer(m.Version, r.cfg.Version) {
		return fmt.Errorf("manifest offers %s/%s, which is not an upgrade", m.Version, m.Arch)
	}
	res, err = r.get(ctx, proto.PathBinary+"?arch="+arch)
	if err != nil {
		return fmt.Errorf("fetching binary: %w", err)
	}
	bin, err := io.ReadAll(io.LimitReader(res.Body, maxBinaryBytes+1))
	res.Body.Close()
	if err != nil || len(bin) > maxBinaryBytes {
		return errors.New("downloading binary failed or it is too large")
	}
	if err := VerifyRelease(r.cfg.UpdateKey, m, bin); err != nil {
		return err
	}
	return replaceFile(dest, bin)
}

// replaceFile swaps dest for data atomically, so a crash never leaves a
// half-written binary where systemd will start it.
func replaceFile(dest string, data []byte) error {
	tmp := dest + ".new"
	if err := os.WriteFile(tmp, data, 0o755); err != nil { //nolint:gosec // an executable
		return fmt.Errorf("writing new binary: %w", err)
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("installing new binary: %w", err)
	}
	return nil
}
