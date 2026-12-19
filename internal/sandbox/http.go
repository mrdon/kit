package sandbox

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/mrdon/kit/internal/auth/opaquetoken"
	"github.com/mrdon/kit/internal/sandbox/proto"
)

// muxer is the part of a ServeMux Routes needs (apps.Mux satisfies it).
type muxer interface {
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

// Routes mounts the runner endpoints. Every path is a literal under
// /runner/: a wildcard there would collide with Kit's /{slug}/... routes.
func (s *Service) Routes(mux muxer) {
	mux.HandleFunc("POST "+proto.PathRegister, s.handleRegister)
	mux.HandleFunc("GET "+proto.PathStream, s.handleStream)
	mux.HandleFunc("GET "+proto.PathImage, s.handleImage)
	mux.HandleFunc("GET "+proto.PathBinary, s.handleBinary)
	mux.HandleFunc("GET "+proto.PathManifest, s.handleManifest)
	mux.HandleFunc("GET "+proto.PathSums, s.handleSums)
	mux.HandleFunc("GET "+proto.PathSig, s.handleSig)
	if s.opts.DevTokens {
		mux.HandleFunc("POST /runner/dev-token", s.handleDevToken)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Warn("writing runner response", "error", err)
	}
}

// handleRegister is POST /runner/register: a new runner trades its
// single-use token and public key for a runner id. The tenant, name and
// limits come from the row the admin created, never from the request.
func (s *Service) handleRegister(w http.ResponseWriter, r *http.Request) {
	if s.presence == nil {
		http.Error(w, "sandbox runners are not enabled on this Kit (REDIS_URL is not set)", http.StatusServiceUnavailable)
		return
	}
	var req proto.RegisterRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	pub, err := base64.StdEncoding.DecodeString(req.PubKey)
	if err != nil || len(pub) != ed25519.PublicKeySize || req.RegToken == "" {
		http.Error(w, "bad request: need reg_token and an ed25519 pubkey", http.StatusBadRequest)
		return
	}
	runner, err := redeemRegistration(r.Context(), s.pool, opaquetoken.Hash(req.RegToken), pub,
		clip(req.Hostname, 255), clip(req.Version, 64))
	if errors.Is(err, errTokenRefused) {
		http.Error(w, errTokenRefused.Error(), http.StatusForbidden)
		return
	}
	if err != nil {
		slog.Error("registering runner", "error", err)
		http.Error(w, "registration failed", http.StatusInternalServerError)
		return
	}
	slog.Info("sandbox runner registered", "runner", runner.Name, "tenant_id", runner.TenantID, "hostname", runner.Hostname)
	writeJSON(w, proto.RegisterResponse{
		RunnerID: runner.ID.String(), TenantID: runner.TenantID.String(), Name: runner.Name,
	})
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// serveDownload sends a file as a download. The server's WriteTimeout is
// lifted first: an image is hundreds of megabytes.
func serveDownload(w http.ResponseWriter, r *http.Request, path, name, contentType string) {
	if _, err := os.Stat(path); err != nil {
		http.NotFound(w, r)
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	http.ServeFile(w, r, path)
}

func (s *Service) archOr400(w http.ResponseWriter, r *http.Request) (string, bool) {
	arch, ok := normalizeArch(r.URL.Query().Get("arch"))
	if !ok {
		http.Error(w, "arch must be amd64 or arm64", http.StatusBadRequest)
		return "", false
	}
	if s.dist.dir == "" {
		http.Error(w, "this Kit carries no runner binaries (build them with: make runner-dist)", http.StatusNotFound)
		return "", false
	}
	return arch, true
}

// handleBinary is GET /runner/kit-runner?arch=: public, it is what the
// install one-liner curls.
func (s *Service) handleBinary(w http.ResponseWriter, r *http.Request) {
	if arch, ok := s.archOr400(w, r); ok {
		serveDownload(w, r, s.dist.binaryPath(arch), "kit-runner", "application/octet-stream")
	}
}

func (s *Service) handleSig(w http.ResponseWriter, r *http.Request) {
	if arch, ok := s.archOr400(w, r); ok {
		serveDownload(w, r, s.dist.binaryPath(arch)+".sig", "kit-runner-linux-"+arch+".sig", "text/plain; charset=utf-8")
	}
}

func (s *Service) handleSums(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.archOr400(w, r); ok {
		serveDownload(w, r, filepath.Join(s.dist.dir, "SHA256SUMS"), "SHA256SUMS", "text/plain; charset=utf-8")
	}
}

func (s *Service) handleManifest(w http.ResponseWriter, r *http.Request) {
	arch, ok := s.archOr400(w, r)
	if !ok {
		return
	}
	m, err := s.dist.manifest(arch)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(w, m)
}

// handleImage is GET /runner/image?version=: only a registered, unrevoked
// runner may fetch an image.
func (s *Service) handleImage(w http.ResponseWriter, r *http.Request) {
	if _, err := s.authenticate(r); err != nil {
		authFail(w, err)
		return
	}
	version := r.URL.Query().Get("version")
	if !imageVersionRE.MatchString(version) || s.dist.imageDir == "" {
		http.NotFound(w, r)
		return
	}
	serveDownload(w, r, s.dist.imagePath(version), version+".tar.gz", "application/gzip")
}

// handleDevToken is POST /runner/dev-token?slug=: development only, and
// only from this machine. It lets `make dev` register its local runner
// without an admin clicking through the console. It is not mounted unless
// Kit runs with KIT_ENV=dev.
func (s *Service) handleDevToken(w http.ResponseWriter, r *http.Request) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() || r.Header.Get("X-Forwarded-For") != "" {
		http.Error(w, "dev tokens are for this machine only", http.StatusForbidden)
		return
	}
	token, err := s.devToken(r.Context(), r.URL.Query().Get("slug"), r.URL.Query().Get("name"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]string{"token": token})
}
