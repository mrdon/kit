package services

import (
	"bytes"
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

// A pattern here must be a shape only a real key has. "Starts with sk-
// and goes on a while" is also every hyphenated slug, and "EAAA then
// sixty letters" is also the inside of any base64 file, so the loose
// patterns are anchored: to the provider's exact length and alphabet,
// to a boundary on both sides, and (mixed) to text that looks random,
// with upper case, lower case and digits all present.
var secretPatterns = []struct {
	what  string
	re    *regexp.Regexp
	mixed bool
}{
	{"a private key", regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY( BLOCK)?-----`), false},
	{"an Anthropic API key", regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}`), true},
	{"an OpenAI API key", regexp.MustCompile(`\bsk-(?:proj|svcacct|admin)-[A-Za-z0-9_-]{40,}`), true},
	{"an OpenAI API key", regexp.MustCompile(`\bsk-[A-Za-z0-9]{20}T3BlbkFJ[A-Za-z0-9]{20}\b`), false},
	{"a Slack token", regexp.MustCompile(`\bxox[abposr]-[0-9]{6,}-[A-Za-z0-9-]{10,}`), false},
	{"an AWS access key", regexp.MustCompile(`\b(AKIA|ASIA)[0-9A-Z]{16}\b`), false},
	{"a GitHub token", regexp.MustCompile(`\b(gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{40,})`), false},
	{"a Stripe secret key", regexp.MustCompile(`\b[sr]k_live_[A-Za-z0-9]{16,}`), false},
	{"a Google API key", regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`), true},
	// Square access tokens are EAAA plus 60 URL-safe characters, and
	// stand alone: inside a longer run of base64 it is not one.
	{"a Square access token", regexp.MustCompile(`(?:^|[^A-Za-z0-9+/=_-])(EAAA[A-Za-z0-9_-]{60})(?:$|[^A-Za-z0-9+/=_-])`), true},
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
	// Keys are text. A binary file (an image, a spreadsheet, an
	// archive) holds every short pattern by chance somewhere.
	if bytes.IndexByte(data, 0) >= 0 || binaryish(data) {
		return ""
	}
	return secretInBytes(data)
}

// binaryish reports whether the start of data is mostly not text.
func binaryish(data []byte) bool {
	head := data[:min(len(data), 4096)]
	if len(head) == 0 {
		return false
	}
	return len(bytes.ToValidUTF8(head, nil)) < len(head)*9/10
}

// secretInText is secretIn for a short string, such as a file's note.
func secretInText(text string) string { return secretInBytes([]byte(text)) }

func secretInBytes(data []byte) string {
	for _, p := range secretPatterns {
		for _, m := range p.re.FindAll(data, 20) {
			if !p.mixed || looksRandom(m) {
				return p.what
			}
		}
	}
	return ""
}

// looksRandom reports whether a match has upper case, lower case and
// digits in it, as generated keys do and words and slugs do not.
func looksRandom(m []byte) bool {
	var upper, lower, digit bool
	for _, c := range m {
		switch {
		case c >= 'A' && c <= 'Z':
			upper = true
		case c >= 'a' && c <= 'z':
			lower = true
		case c >= '0' && c <= '9':
			digit = true
		}
	}
	return upper && lower && digit
}
