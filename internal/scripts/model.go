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
	"unicode/utf8"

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
	// MaxSourceLines caps the lines of one script's source, so a diff of
	// two versions has a bounded size.
	MaxSourceLines = 1200
	// MaxSampleBytes caps a version's sample files, together.
	MaxSampleBytes = 16 << 10
	// MaxDeclarationBytes caps a version's declaration (description,
	// schemas, inputs, outputs, time limit, sample) as an approver reads
	// it: indented JSON. The schema and sample caps are on compact JSON,
	// so this is the one that keeps an approval card whole.
	MaxDeclarationBytes = 48 << 10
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
// Kit process. MaxScheduledRuns caps those of them started by scheduled
// jobs, so one tenant's slow scripts cannot hold the scheduler's function
// lane. MaxCardBytes is the most an approval card may hold; the caps
// above keep every legal script under it, and a card that would pass it
// is refused, never cut. Variables so tests can lower them.
var (
	MaxConcurrentRuns = 4
	MaxScheduledRuns  = 2
	MaxCardBytes      = 400 << 10
)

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
	RequestedVia string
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

// OneLine makes text fit to be a label: a single line, no control,
// invisible or direction-changing characters, at most limit runes.
func OneLine(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r), unicode.Is(unicode.Zl, r), unicode.Is(unicode.Zp, r):
			return ' '
		case unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > limit {
		s = string(r[:limit])
	}
	return s
}

// CutMarker is how Clip says it cut something. An approval card never
// carries it: what a person approves is shown whole or not at all.
const CutMarker = "… (cut: "

// Clip cuts text to at most limit bytes on a rune boundary, saying so.
func Clip(s string, limit int) string {
	return clipWith(s, limit, CutMarker)
}

// ClipSample is Clip for the sample output on an approval card, with a
// marker of its own: the output is evidence, not what is approved.
func ClipSample(s string, limit int) string {
	return clipWith(s, limit, "… (sample output shortened: ")
}

// ClipOutput is Clip for what a run printed or wrote, at the point it is
// collected. Its marker is not CutMarker, so a long sample output does
// not make an approval card read as one with its script cut.
func ClipOutput(s string, limit int) string {
	return clipWith(s, limit, "… (output over the limit, dropped: ")
}

func clipWith(s string, limit int, marker string) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !isRuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n%s%d more bytes)", marker, len(s)-cut)
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

// hidden reports whether a rune can make text read differently from what
// it is: a control character, a format character (bidirectional
// overrides, zero-width joiners, the byte order mark) or a line or
// paragraph separator.
func hidden(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
}

// CheckText refuses text that would not read on an approval card as what
// it is: invalid UTF-8, a carriage return (Python ends a line at a bare
// one; a card does not), any other control character, and invisible or
// direction-changing characters. Line feed and tab are allowed when
// lines is set.
func CheckText(what, s string, lines bool) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("%s must be valid UTF-8 text", what)
	}
	line := 1
	for _, r := range s {
		if r == '\n' {
			line++
		}
		if lines && (r == '\n' || r == '\t') {
			continue
		}
		if !hidden(r) {
			continue
		}
		name := fmt.Sprintf("the character U+%04X", r)
		if r == '\r' {
			name = "a carriage return (use plain line feeds)"
		}
		if lines {
			return fmt.Errorf("%s has %s on line %d: control, invisible and direction-changing characters are not allowed, because a reviewer could not see them", what, name, line)
		}
		return fmt.Errorf("%s has %s: control, invisible and direction-changing characters are not allowed", what, name)
	}
	return nil
}

// codingLine is Python's PEP 263 encoding declaration.
var codingLine = regexp.MustCompile(`^[ \t\f]*#.*?coding[:=][ \t]*([-\w.]+)`)

// CheckSource refuses a script whose first two lines declare a source
// encoding other than UTF-8. Python honours the declaration and decodes
// the whole file with it, so "unicode_escape" or "utf-7" can make code
// run that the approval card shows as a comment.
func CheckSource(s string) error {
	lines := strings.SplitN(s, "\n", 3)
	for i := 0; i < len(lines) && i < 2; i++ {
		m := codingLine.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		name := strings.ToLower(strings.ReplaceAll(m[1], "_", "-"))
		if name != "utf-8" && name != "utf8" {
			return fmt.Errorf("source declares the encoding %q on line %d; only utf-8 is allowed, because another encoding can make Python run code that a reviewer does not see", m[1], i+1)
		}
	}
	return nil
}

// CheckJSONText applies CheckText to every key and string inside a JSON
// value.
func CheckJSONText(what string, raw json.RawMessage, lines bool) error {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return fmt.Errorf("%s is not valid JSON", what)
	}
	return checkJSONValue(what, v, lines)
}

func checkJSONValue(what string, v any, lines bool) error {
	switch t := v.(type) {
	case string:
		return CheckText(what, t, lines)
	case []any:
		for _, e := range t {
			if err := checkJSONValue(what, e, lines); err != nil {
				return err
			}
		}
	case map[string]any:
		for k, e := range t {
			if err := CheckText(what, k, false); err != nil {
				return err
			}
			if err := checkJSONValue(what, e, lines); err != nil {
				return err
			}
		}
	}
	return nil
}

// CheckSpec applies the text rules to everything in a spec that a person
// approves. Sample arguments and sample files are data and may hold any
// control character (a card shows those escaped), but nothing invisible.
func CheckSpec(spec Spec) error {
	if err := CheckText("description", spec.Description, false); err != nil {
		return err
	}
	if err := CheckJSONText("input_schema", spec.InputSchema, true); err != nil {
		return err
	}
	if err := CheckJSONText("output_schema", spec.OutputSchema, true); err != nil {
		return err
	}
	for _, in := range spec.Inputs {
		for what, s := range map[string]string{"an input's name": in.Name, "an input's arg": in.Arg, "an input's source": in.Source} {
			if err := CheckText(what, s, false); err != nil {
				return err
			}
		}
	}
	for _, o := range spec.Outputs {
		if err := CheckText("an output's name", o, false); err != nil {
			return err
		}
	}
	if err := checkData("sample_args", string(spec.SampleArgs)); err != nil {
		return err
	}
	for name, body := range spec.SampleFiles {
		if err := checkData("sample file "+name, body); err != nil {
			return err
		}
	}
	return nil
}

// checkData is the rule for sample data: valid UTF-8 with no invisible
// or direction-changing character.
func checkData(what, s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("%s must be valid UTF-8 text", what)
	}
	for _, r := range s {
		if unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return fmt.Errorf("%s has the character U+%04X: invisible and direction-changing characters are not allowed", what, r)
		}
	}
	return nil
}

// Exact renders text for an approval card exactly as it is, in a code
// fence longer than any run of backticks inside it. It never cuts and
// never alters: text that CheckText would refuse is an error.
func Exact(what, s string) (string, error) {
	if err := CheckText(what, s, true); err != nil {
		return "", err
	}
	if what == "the source" {
		if err := CheckSource(s); err != nil {
			return "", err
		}
	}
	longest, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", max(3, longest+1))
	return fence + "\n" + strings.TrimRight(s, "\n") + "\n" + fence, nil
}

// Fence renders untrusted text (a script's output) for a card, a comment
// or a Slack message: clipped, control and invisible characters dropped,
// and inside a code fence it cannot close.
func Fence(s string, limit int) string {
	return fenceClean(Clip(s, limit))
}

// FenceSample is Fence for the sample output on an approval card.
func FenceSample(s string, limit int) string {
	return fenceClean(ClipSample(s, limit))
}

func fenceClean(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if hidden(r) {
			return -1
		}
		return r
	}, s)
	s = strings.ReplaceAll(s, "```", "'''")
	return "```\n" + strings.TrimRight(s, "\n") + "\n```"
}
