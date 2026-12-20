// Package scripts holds library scripts (docs/agent-sandbox.md, section
// 5): Python that people, scheduled jobs and agents run in a sandbox once
// a person has approved the exact version. This package is the tables,
// the built-in scripts, argument validation and the one way a script is
// executed in a sandbox session. Who may do what is decided in
// services.ScriptService.
package scripts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

// Limits. Variables only where a test needs to lower one.
const (
	// MaxSourceBytes caps one script's source.
	MaxSourceBytes = 32 << 10
	// MaxSchemaBytes caps each of the input and output schema.
	MaxSchemaBytes = 16 << 10
	// MaxArgsBytes caps the arguments of one run, as JSON.
	MaxArgsBytes = 64 << 10
	// MaxDescriptionRunes caps the one-line description.
	MaxDescriptionRunes = 200
	// MaxSampleBytes caps a version's sample files, together.
	MaxSampleBytes = 64 << 10
	// MaxInputs and MaxOutputs cap the files a script declares.
	MaxInputs  = 10
	MaxOutputs = 10
	// MaxInputBytes caps one input file written into the sandbox.
	MaxInputBytes = 10 << 20
	// MaxOutputBytes caps what is kept of stdout, of stderr and of each
	// declared output file.
	MaxOutputBytes = 64 << 10
	// MaxSummaryBytes caps what a run's row keeps of its output and args.
	MaxSummaryBytes = 4 << 10
	// DefaultTimeout and MaxTimeout bound one run; SampleTimeout bounds
	// the sample run made for an approval card.
	DefaultTimeout = 2 * time.Minute
	MaxTimeout     = 10 * time.Minute
	SampleTimeout  = time.Minute
	// MaxScriptsPerTenant caps how many scripts a tenant holds.
	MaxScriptsPerTenant = 500
	// RunRetention is how long a finished run's row is kept.
	RunRetention = 90 * 24 * time.Hour
	// StaleRun is how long a row may say "running" before it is taken to
	// be left over from a Kit process that died.
	StaleRun = MaxTimeout + 10*time.Minute
)

// MaxConcurrentRuns caps a tenant's script runs in flight, across every
// Kit process. A variable so tests can lower it.
var MaxConcurrentRuns = 4

// ScopeKind says whose a script is.
type ScopeKind string

const (
	ScopeAgent  ScopeKind = "agent"
	ScopeRole   ScopeKind = "role"
	ScopeTenant ScopeKind = "tenant"
	// ScopeBuiltin is a script embedded in Kit. It has no row.
	ScopeBuiltin ScopeKind = "builtin"
)

// Scope is one scope: the agent's user id, the role's id, or the tenant's.
type Scope struct {
	Kind ScopeKind
	ID   uuid.UUID
}

// Status is a script's lifecycle state.
type Status string

const (
	// StatusDraft has never been approved: nothing runs.
	StatusDraft Status = "draft"
	// StatusApproved has an approved version, which is what runs. It may
	// also have a newer draft waiting.
	StatusApproved Status = "approved"
	// StatusRetired runs nothing until a new version is approved.
	StatusRetired Status = "retired"
)

// Script is one row of scripts.
type Script struct {
	ID                uuid.UUID
	TenantID          uuid.UUID
	Name              string
	Scope             Scope
	Status            Status
	ApprovedVersionID *uuid.UUID
	ApprovedSHA256    string
	DraftVersionID    *uuid.UUID
	CreatedBy         *uuid.UUID
	RetiredAt         *time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// Input declares one file Kit writes to /workspace/in/ before a run.
type Input struct {
	// Name is the file's name under in/.
	Name string `json:"name"`
	// Arg is the argument that says which file to load.
	Arg string `json:"arg"`
	// Source is where the bytes come from. Only "kept_file" exists: the
	// argument names a kept file the caller can read. New kinds are added
	// in services (ScriptService.fetchers), not here.
	Source string `json:"source"`
	// Optional lets a run go ahead when the argument is absent.
	Optional bool `json:"optional,omitempty"`
}

// SourceKeptFile is the one input source.
const SourceKeptFile = "kept_file"

// Spec is everything about a version that a person approves, apart from
// the source itself.
type Spec struct {
	Description  string            `json:"description"`
	InputSchema  json.RawMessage   `json:"input_schema"`
	OutputSchema json.RawMessage   `json:"output_schema,omitempty"`
	Inputs       []Input           `json:"inputs,omitempty"`
	Outputs      []string          `json:"outputs,omitempty"`
	TimeoutSecs  int               `json:"timeout_seconds,omitempty"`
	SampleArgs   json.RawMessage   `json:"sample_args"`
	SampleFiles  map[string]string `json:"sample_files,omitempty"`
}

// Timeout is how long a run of this version may take.
func (s Spec) Timeout() time.Duration {
	if s.TimeoutSecs <= 0 {
		return DefaultTimeout
	}
	return min(time.Duration(s.TimeoutSecs)*time.Second, MaxTimeout)
}

// Version is one row of script_versions.
type Version struct {
	ID           uuid.UUID
	TenantID     uuid.UUID
	ScriptID     uuid.UUID
	Number       int
	Source       string
	Spec         Spec
	SHA256       string
	CreatedBy    *uuid.UUID
	CreatedAt    time.Time
	CardID       *uuid.UUID
	ReviewSHA256 string
	RequestedBy  *uuid.UUID
	ApprovedBy   *uuid.UUID
	ApprovedAt   *time.Time
	ResolveToken *uuid.UUID
}

// ContentHash is the pin: sha256 over the source and the canonical spec.
func ContentHash(source string, spec Spec) (string, error) {
	enc, err := json.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("encoding spec: %w", err)
	}
	h := sha256.New()
	h.Write([]byte(source))
	h.Write([]byte{0})
	h.Write(enc)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Intact reports whether a version's content still hashes to what was
// recorded when it was written.
func (v *Version) Intact() bool {
	sum, err := ContentHash(v.Source, v.Spec)
	return err == nil && sum == v.SHA256
}

var (
	nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	fileRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
)

// CleanName validates a script name: a lowercase slug.
func CleanName(name string) (string, error) {
	if !nameRe.MatchString(name) {
		return "", errors.New("name must be a lowercase slug: letters, digits, dash and underscore, at most 63 characters, starting with a letter or digit")
	}
	return name, nil
}

// reservedFiles are the names Kit itself writes under in/ and reads
// under out/.
var reservedFiles = map[string]bool{ArgsFile: true, ResultFile: true}

// CleanFileName validates the name of a declared input or output file.
func CleanFileName(name string) (string, error) {
	if !fileRe.MatchString(name) || strings.Contains(name, "..") {
		return "", fmt.Errorf("file name %q must be plain: letters, digits, dot, dash and underscore, no folders", name)
	}
	if reservedFiles[name] {
		return "", fmt.Errorf("file name %q is reserved", name)
	}
	return name, nil
}

// OneLine makes text fit to be a label: a single line, no control
// characters, at most limit runes.
func OneLine(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > limit {
		s = string(r[:limit])
	}
	return s
}

// Clip cuts text to at most limit bytes on a rune boundary, saying so.
func Clip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !isRuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n… (cut: %d more bytes)", len(s)-cut)
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

// Fence renders untrusted text (a script's output, its source) for a
// card, a comment or a Slack message: clipped, control characters
// dropped, and inside a code fence it cannot close.
func Fence(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, Clip(s, limit))
	s = strings.ReplaceAll(s, "```", "'''")
	return "```\n" + strings.TrimRight(s, "\n") + "\n```"
}
