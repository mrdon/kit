// Package proto is the wire contract between Kit and kit-runner
// (docs/agent-sandbox.md, "Protocol"). Messages are JSON-RPC 2.0 over one
// WebSocket the runner opens outbound; either side can call the other.
//
// The JSON-RPC id of every call Kit makes is a string Kit picks. It doubles
// as the req_id the outbox and replay of phase R3 key on, so nothing here
// may assume ids are small integers or reused.
package proto

import (
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

// HTTP paths on Kit. All literal: a wildcard under /runner/ would collide
// with Kit's /{slug}/... routes in the ServeMux.
const (
	PathRegister = "/runner/register"
	PathStream   = "/runner/stream"
	PathImage    = "/runner/image"           // ?version=
	PathBinary   = "/runner/kit-runner"      // ?arch=amd64|arm64
	PathManifest = "/runner/kit-runner.json" // ?arch=
	PathSums     = "/runner/kit-runner.sha256"
	PathSig      = "/runner/kit-runner.sig" // ?arch=
)

// Methods Kit calls on the runner.
const (
	MethodSessionOpen  = "session.open"
	MethodSessionClose = "session.close"
	MethodExec         = "exec"
	MethodRead         = "read"
	MethodWrite        = "write"
	MethodChangedFiles = "changed_files"
	MethodPing         = "ping"
	// MethodCancel is a notification: stop the exec whose request id is ID.
	MethodCancel = "cancel"
)

// Methods the runner calls on Kit.
const (
	MethodHello = "hello"
	// MethodExecOutput is a notification carrying a chunk of live output.
	MethodExecOutput = "exec.output"
)

// JSON-RPC error codes of our own (the spec reserves -32000..-32099 for
// the application).
const (
	CodeBusy           = -32001 // runner is at max_sessions
	CodeNoSession      = -32002 // unknown or closed session_id
	CodeBadPath        = -32003 // path escapes /workspace or is not a regular file
	CodeTooLarge       = -32004 // file or listing over the cap
	CodeSandboxFailure = -32005 // the sandbox could not be started
	CodeNotFound       = -32006 // file does not exist
)

// Timing, shared so the two sides cannot drift.
const (
	PingIntervalSeconds   = 15
	SilenceTimeoutSeconds = 45
	// JWTLifetimeSeconds is how long a connect token is valid.
	JWTLifetimeSeconds = 300
	// JWTAudience scopes a runner's signed token to this protocol.
	JWTAudience = "kit-runner"
)

// Caps.
const (
	// MaxFileBytes caps one file moved through read or write.
	MaxFileBytes = 25 << 20
	// MaxMessageBytes caps one WebSocket message that carries a file: a
	// MaxFileBytes file in base64 plus envelope.
	MaxMessageBytes = 40 << 20
	// MaxControlBytes caps every other message. It is sized for the
	// largest legitimate one, an exec result: two MaxOutputBytes streams
	// whose every byte JSON may escape to six.
	MaxControlBytes = 14 << 20
	// MaxPathBytes caps one path in a listing (Linux's PATH_MAX).
	MaxPathBytes = 4096
	// MaxHostnameBytes and MaxVersionBytes cap what a runner says about
	// itself.
	MaxHostnameBytes = 255
	MaxVersionBytes  = 64
	// MaxOutputBytes caps each of stdout and stderr in an exec result.
	MaxOutputBytes = 1 << 20
	// MaxListedFiles caps one changed_files listing.
	MaxListedFiles = 5000
	// MaxListedHashBytes caps the bytes one listing reads to hash files
	// it has not hashed before.
	MaxListedHashBytes = 1 << 30
)

// RegisterRequest is the body of POST /runner/register.
type RegisterRequest struct {
	RegToken string `json:"reg_token"`
	PubKey   string `json:"pubkey"` // base64 (std) ed25519 public key
	Hostname string `json:"hostname"`
	Version  string `json:"version"`
}

// RegisterResponse is what Kit returns. The runner stores these beside its
// private key; none of them is secret. TenantID only selects which row Kit
// checks the signature against, it grants nothing.
type RegisterResponse struct {
	RunnerID string `json:"runner_id"`
	TenantID string `json:"tenant_id"`
	Name     string `json:"name"`
}

// HelloParams is the runner's first call after connecting.
type HelloParams struct {
	Version  string `json:"version"`
	Hostname string `json:"hostname"`
	Arch     string `json:"arch"`
	// RootMode is "image" or "host" (see runner.RootMode).
	RootMode string `json:"root_mode"`
	// Limits is "systemd" when per-session limits are enforced, else "none".
	Limits string `json:"limits"`
	// Sessions are the session ids the runner still holds, so Kit can
	// close the ones it no longer knows (R3 resumes them instead).
	Sessions []string `json:"sessions"`
	// Proof is the runner's signature, base64, over HelloProofMessage of
	// the nonce Kit sent in the NonceHeader of the upgrade response. It
	// shows the peer holds the runner's private key now; the connect
	// token alone, which could be a captured copy, attaches nothing.
	Proof string `json:"proof"`
}

// NonceHeader carries Kit's per-connection nonce on the upgrade response.
const NonceHeader = "X-Kit-Runner-Nonce"

// HelloProofMessage is the exact bytes a hello proof signs.
func HelloProofMessage(runnerID, nonce string) []byte {
	return []byte("kit-runner-hello\n" + runnerID + "\n" + nonce + "\n")
}

// HelloResult is Kit's answer.
type HelloResult struct {
	Name        string `json:"name"`
	MaxSessions int    `json:"max_sessions"`
	// LatestVersion is the runner release Kit serves; empty if none.
	LatestVersion string `json:"latest_version,omitempty"`
}

// Limits bound one session's commands.
type Limits struct {
	MemoryMB int `json:"memory_mb,omitempty"`
	CPUs     int `json:"cpus,omitempty"`
	Pids     int `json:"pids,omitempty"`
	// DiskMB is the budget for everything under /workspace.
	DiskMB int `json:"disk_mb,omitempty"`
}

// SessionOpenParams starts a session.
type SessionOpenParams struct {
	SessionID string `json:"session_id"`
	// Image is the root image version; ImageSHA256 its expected digest.
	// Both empty means the runner's default root.
	Image       string `json:"image,omitempty"`
	ImageSHA256 string `json:"image_sha256,omitempty"`
	Limits      Limits `json:"limits"`
	TTLSeconds  int    `json:"ttl"`
}

// SessionOpenResult says what the session actually runs on.
type SessionOpenResult struct {
	RootMode string `json:"root_mode"`
	Image    string `json:"image,omitempty"`
}

// SessionParams names a session.
type SessionParams struct {
	SessionID string `json:"session_id"`
}

// ExecParams runs cmd through /bin/sh -c in /workspace/tmp.
type ExecParams struct {
	SessionID      string `json:"session_id"`
	Cmd            string `json:"cmd"`
	TimeoutSeconds int    `json:"timeout"`
}

// ExecResult keeps stdout and stderr separate.
type ExecResult struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	TimedOut bool   `json:"timed_out,omitempty"`
	// Canceled is set when Kit sent cancel for this request.
	Canceled bool `json:"canceled,omitempty"`
	// OverDisk is set when the command was killed because /workspace went
	// over its disk budget or the runner's disk ran low.
	OverDisk bool `json:"over_disk,omitempty"`
}

// ExecOutputParams is one chunk of live output. ID is the exec request's id.
type ExecOutputParams struct {
	ID     string `json:"id"`
	Stream string `json:"stream"` // "stdout" or "stderr"
	Data   string `json:"data"`
}

// CancelParams names the request to stop.
type CancelParams struct {
	ID string `json:"id"`
}

// ReadParams reads one regular file; Path is relative to /workspace.
type ReadParams struct {
	SessionID string `json:"session_id"`
	Path      string `json:"path"`
}

// ReadResult carries the bytes in base64.
type ReadResult struct {
	Data string `json:"data"`
}

// WriteParams writes one file, creating parent directories.
type WriteParams struct {
	SessionID string `json:"session_id"`
	Path      string `json:"path"`
	Data      string `json:"data"` // base64
}

// ChangedFilesParams lists regular files and symlinks under Dir.
type ChangedFilesParams struct {
	SessionID string `json:"session_id"`
	Dir       string `json:"dir"`
}

// FileInfo is one entry of a listing.
type FileInfo struct {
	Path    string `json:"path"`
	SHA256  string `json:"sha256,omitempty"`
	Size    int64  `json:"size"`
	Symlink bool   `json:"symlink,omitempty"`
	// Oversize marks a file larger than MaxFileBytes. It cannot be read
	// through the protocol, so it is not hashed either: only its size is
	// reported.
	Oversize bool `json:"oversize,omitempty"`
	// BadName marks a file whose name is not valid UTF-8 (or is longer
	// than MaxPathBytes), so it cannot be named in a read. Path is then
	// the name with the offending bytes escaped, for a human to read; it
	// is not a path that can be opened.
	BadName bool `json:"bad_name,omitempty"`
}

// ChangedFilesResult is the listing.
type ChangedFilesResult struct {
	Files []FileInfo `json:"files"`
	// Truncated is set when the listing stopped early: there are more
	// than MaxListedFiles files, or hashing them would read more than
	// MaxListedHashBytes. Files then holds the first ones, shallowest
	// directories first and by name within a directory, so the same
	// tree always yields the same part.
	Truncated bool `json:"truncated,omitempty"`
}

// Manifest describes the runner release Kit serves for one architecture.
// Signature is an ed25519 signature, base64, over SignedMessage.
type Manifest struct {
	Version   string `json:"version"`
	Arch      string `json:"arch"`
	SHA256    string `json:"sha256"`
	Signature string `json:"signature,omitempty"`
}

// SignedMessage is the exact bytes a release signature covers. It binds
// the version and architecture to the digest so an old signed binary
// cannot be replayed as a newer one.
func SignedMessage(version, arch, sha256hex string) []byte {
	return []byte("kit-runner-release\n" + version + "\n" + arch + "\n" + sha256hex + "\n")
}

// ErrBadPath is returned for a path that is absolute, empty, or leaves
// /workspace.
var ErrBadPath = errors.New("path must be relative and stay inside /workspace")

// CleanRelPath validates a workspace path and returns it cleaned. Both
// sides call it: Kit to fail fast, the runner because it trusts nothing.
// Symlinks are a separate matter the runner settles when it opens the file.
func CleanRelPath(p string) (string, error) {
	if p == "" || strings.ContainsRune(p, 0) || strings.HasPrefix(p, "/") {
		return "", ErrBadPath
	}
	clean := filepath.ToSlash(filepath.Clean(p))
	if clean == "." || !filepath.IsLocal(clean) {
		return "", ErrBadPath
	}
	return clean, nil
}

// ValidListedPath reports whether p could be a real entry of a listing of
// dir: valid UTF-8, already clean, relative, and inside dir.
func ValidListedPath(dir, p string) bool {
	if len(p) > MaxPathBytes || !utf8.ValidString(p) {
		return false
	}
	clean, err := CleanRelPath(p)
	return err == nil && clean == p && strings.HasPrefix(p, dir+"/")
}

// CanonicalUUID reports whether s is a UUID in the one canonical form
// (lower-case, hyphenated). Session ids become directory names on the
// runner, so the other spellings uuid.Parse accepts are refused.
func CanonicalUUID(s string) bool {
	id, err := uuid.Parse(s)
	return err == nil && id.String() == s
}

// ParseVersion reads a vMAJOR.MINOR.PATCH release version. Anything else
// (a dev build, a dirty tree) does not parse.
func ParseVersion(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}
