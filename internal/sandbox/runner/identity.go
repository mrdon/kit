// Package runner is kit-runner: the process a tenant installs on a spare
// Linux machine so agent code runs there, in a bubblewrap sandbox, and
// never on Kit's server (docs/agent-sandbox.md, section 1).
//
// It holds one outbound WebSocket to Kit and answers JSON-RPC calls on it.
// It runs as an ordinary user: no root at runtime.
package runner

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

const identityFile = "identity.json"

// Identity is everything the runner keeps between starts. PrivateKey is
// the only secret; the file is written 0600 in a 0700 directory, and the
// state directory is never mounted into a sandbox.
type Identity struct {
	RunnerID   string `json:"runner_id"`
	TenantID   string `json:"tenant_id"`
	Name       string `json:"name"`
	URL        string `json:"url"`
	PrivateKey string `json:"private_key"` // base64 ed25519 private key
}

// Key decodes the private key.
func (i *Identity) Key() (ed25519.PrivateKey, error) {
	raw, err := base64.StdEncoding.DecodeString(i.PrivateKey)
	if err != nil || len(raw) != ed25519.PrivateKeySize {
		return nil, errors.New("identity file holds no valid private key")
	}
	return ed25519.PrivateKey(raw), nil
}

// LoadIdentity reads the identity from stateDir.
func LoadIdentity(stateDir string) (*Identity, error) {
	raw, err := os.ReadFile(filepath.Join(stateDir, identityFile))
	if err != nil {
		return nil, fmt.Errorf("reading runner identity (has this runner been registered?): %w", err)
	}
	var id Identity
	if err := json.Unmarshal(raw, &id); err != nil {
		return nil, fmt.Errorf("parsing runner identity: %w", err)
	}
	if id.RunnerID == "" || id.URL == "" {
		return nil, errors.New("runner identity is incomplete; register again")
	}
	return &id, nil
}

func saveIdentity(stateDir string, id *Identity) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return fmt.Errorf("creating state directory: %w", err)
	}
	if err := os.Chmod(stateDir, 0o700); err != nil {
		return fmt.Errorf("securing state directory: %w", err)
	}
	raw, err := json.MarshalIndent(id, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding runner identity: %w", err)
	}
	path := filepath.Join(stateDir, identityFile)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("writing runner identity: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("saving runner identity: %w", err)
	}
	return nil
}

// RegisterOptions is what Register needs.
type RegisterOptions struct {
	StateDir string
	URL      string // Kit's base URL
	Token    string // single-use registration token
	Version  string
	Client   *http.Client
	// AllowInsecure permits a plain-http Kit that is not on this machine
	// (--insecure-dev). Never for a real install.
	AllowInsecure bool
}

// CheckKitURL refuses a Kit address that would send the registration
// token, and later every command and file, over the network in the clear.
// https is required, except for a Kit on this machine (loopback), or when
// the caller explicitly asked for insecure.
func CheckKitURL(raw string, allowInsecure bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("the Kit URL %q is not a URL", raw)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if allowInsecure || isLoopback(u.Hostname()) {
			return nil
		}
		return fmt.Errorf("refusing %s: a Kit that is not on this machine must be reached over https (--insecure-dev overrides this for development)", raw)
	default:
		return fmt.Errorf("the Kit URL %q must start with https://", raw)
	}
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Register generates a key pair, redeems the registration token and saves
// the identity. The private key never leaves this machine.
func Register(ctx context.Context, o RegisterOptions) (*Identity, error) {
	if o.URL == "" || o.Token == "" {
		return nil, errors.New("registering needs --url and a token (--token-file, or $KIT_RUNNER_TOKEN)")
	}
	if err := CheckKitURL(o.URL, o.AllowInsecure); err != nil {
		return nil, err
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generating key pair: %w", err)
	}
	host, _ := os.Hostname()
	body, err := json.Marshal(proto.RegisterRequest{
		RegToken: o.Token,
		PubKey:   base64.StdEncoding.EncodeToString(pub),
		Hostname: host,
		Version:  o.Version,
	})
	if err != nil {
		return nil, fmt.Errorf("encoding registration: %w", err)
	}
	base := strings.TrimRight(o.URL, "/")
	resp, err := postJSON(ctx, o.Client, base+proto.PathRegister, body)
	if err != nil {
		return nil, err
	}
	id := &Identity{
		RunnerID:   resp.RunnerID,
		TenantID:   resp.TenantID,
		Name:       resp.Name,
		URL:        base,
		PrivateKey: base64.StdEncoding.EncodeToString(priv),
	}
	if err := saveIdentity(o.StateDir, id); err != nil {
		return nil, err
	}
	return id, nil
}

func postJSON(ctx context.Context, client *http.Client, url string, body []byte) (*proto.RegisterResponse, error) {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		return nil, fmt.Errorf("building registration request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reaching Kit at %s: %w", url, err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("registration refused by Kit (%d): %s", res.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out proto.RegisterResponse
	if err := json.Unmarshal(raw, &out); err != nil || out.RunnerID == "" {
		return nil, errors.New("unreadable registration answer from Kit")
	}
	return &out, nil
}
