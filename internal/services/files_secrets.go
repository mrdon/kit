package services

import (
	"path"
	"regexp"
	"strings"
)

// Kept files are read into prompts, listed to teammates and backed up
// with everything else, so a credential must never land in one. A file
// that matches a key or token pattern is refused and its writer pointed
// at the vault. This is a net for accidents, not a wall: it catches the
// well-known shapes.

// secretScanBytes is how much of a file is searched.
const secretScanBytes = 2 << 20

var secretPatterns = []struct {
	what string
	re   *regexp.Regexp
}{
	{"a private key", regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY( BLOCK)?-----`)},
	{"an Anthropic API key", regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}`)},
	{"an OpenAI API key", regexp.MustCompile(`\bsk-(proj-)?[A-Za-z0-9_-]{40,}`)},
	{"a Slack token", regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`)},
	{"an AWS access key", regexp.MustCompile(`\b(AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{"a GitHub token", regexp.MustCompile(`\b(gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{40,})`)},
	{"a Stripe secret key", regexp.MustCompile(`\b[sr]k_live_[A-Za-z0-9]{16,}`)},
	{"a Google API key", regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`)},
	{"a Square access token", regexp.MustCompile(`\bEAAA[A-Za-z0-9_-]{40,}`)},
}

// secretNames are file names that exist to hold credentials.
var secretNames = map[string]bool{
	".env": true, ".netrc": true, ".pgpass": true, "credentials.json": true,
	"id_rsa": true, "id_dsa": true, "id_ecdsa": true, "id_ed25519": true,
}

var secretSuffixes = []string{".pem", ".key", ".p12", ".pfx", ".keystore"}

// secretIn says what kind of secret a file looks like it holds, or "" if
// none. It never returns the secret itself.
func secretIn(filePath string, data []byte) string {
	name := strings.ToLower(path.Base(filePath))
	if secretNames[name] || strings.HasPrefix(name, ".env.") {
		return "a credentials file by its name"
	}
	for _, suffix := range secretSuffixes {
		if strings.HasSuffix(name, suffix) {
			return "a key file by its name"
		}
	}
	if len(data) > secretScanBytes {
		data = data[:secretScanBytes]
	}
	for _, p := range secretPatterns {
		if p.re.Match(data) {
			return p.what
		}
	}
	return ""
}
