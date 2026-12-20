package services

// The text of a script approval card. A person approves what the card
// shows, so everything here is shown whole (scripts.Exact never cuts and
// never alters) and in the order an approver needs it: who is asking and
// who wrote it, who will be able to run it, what it reads and writes and
// for how long, what changed, then the complete declaration and source.
// Only the sample run's output, which is evidence and not what is
// approved, may be shortened, and says so with a marker of its own.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/scripts"
)

// samplePart is how much of each piece of sample output a card shows,
// and sampleRoom the most the whole sample section can take.
const (
	samplePart = 4 << 10
	sampleRoom = (4+scripts.MaxOutputs)*(samplePart+200) + 1024
)

// approvalHead writes the part of an approval card that depends only on
// what is stored: everything but the sample run. Approve writes it again
// when the card is answered and refuses a card that differs.
func (s *ScriptService) approvalHead(ctx context.Context, sc *scripts.Script, v *scripts.Version, requester *uuid.UUID, via string) (title, head string, err error) {
	var prior *scripts.Version
	if sc.ApprovedVersionID != nil {
		if prior, err = s.store.Version(ctx, sc.TenantID, sc.ID, *sc.ApprovedVersionID); err != nil {
			return "", "", fmt.Errorf("loading the approved version: %w", err)
		}
	}
	label := scripts.OneLine(s.ScopeLabel(ctx, sc.TenantID, sc.Scope), 80)
	everyone, err := s.everyone(ctx, sc.TenantID, sc.Scope)
	if err != nil {
		return "", "", err
	}
	var b strings.Builder
	b.WriteString(askedBy(s.person(ctx, sc.TenantID, requester).name, via) + "\n")
	author := s.person(ctx, sc.TenantID, v.CreatedBy)
	fmt.Fprintf(&b, "Written by %q.\n", author.name)
	fmt.Fprintf(&b, "**Who can approve this:** %s.\n", whoApproves(sc.Scope, label, everyone, author))
	fmt.Fprintf(&b, "**Who can run it once approved:** %s.\n", whoRuns(sc.Scope, label, everyone))
	writeDeclared(&b, v.Spec)
	fmt.Fprintf(&b, "Script `%s` (%s), draft version %d. Content hash: `%s`\n\n", sc.Name, label, v.Number, v.SHA256)
	if err := writeChanges(&b, v, prior); err != nil {
		return "", "", err
	}
	decl, err := scripts.Exact("the declaration", specText(v.Spec))
	if err != nil {
		return "", "", refusef("%s", err)
	}
	src, err := scripts.Exact("the source", v.Source)
	if err != nil {
		return "", "", refusef("%s; save the script again without it", err)
	}
	fmt.Fprintf(&b, "**The complete declaration** (description, arguments, files, time limit, sample):\n%s\n\n", decl)
	fmt.Fprintf(&b, "**The complete source:**\n%s\n\n", src)
	title = fmt.Sprintf("Approve script %s (%s) version %d?", sc.Name, label, v.Number)
	return title, b.String(), nil
}

func whoApproves(sc scripts.Scope, label string, everyone bool, author person) string {
	switch {
	case sc.Kind != scripts.ScopeRole || everyone:
		return "an admin"
	case author.isAgent || author.gone:
		return "an admin only, because no person who is still here wrote this draft"
	}
	return fmt.Sprintf("an admin, or a member of %s who neither wrote this draft nor asked for this card", label)
}

func whoRuns(sc scripts.Scope, label string, everyone bool) string {
	switch {
	case everyone:
		return "everyone in the workspace, and every agent"
	case sc.Kind == scripts.ScopeRole:
		return fmt.Sprintf("members of %s, agents holding that role, and admins", label)
	}
	return label + ", and admins"
}

// writeDeclared says in plain words what the script reads, writes and
// how long it may run: the lines an approver should not have to find in
// the JSON below.
func writeDeclared(b *strings.Builder, spec scripts.Spec) {
	b.WriteString("**Reads:** ")
	if len(spec.Inputs) == 0 {
		b.WriteString("no files, only its arguments.\n")
	}
	for i, in := range spec.Inputs {
		if i > 0 {
			b.WriteString("; ")
		}
		fmt.Fprintf(b, "`%s`, the kept file named by argument `%s`, read with the permissions of whoever runs it", in.Name, in.Arg)
		if i == len(spec.Inputs)-1 {
			b.WriteString(".\n")
		}
	}
	b.WriteString("**Writes:** ")
	if len(spec.Outputs) == 0 {
		b.WriteString("no files; it reports through what it prints")
	} else {
		b.WriteString("`" + strings.Join(spec.Outputs, "`, `") + "`")
	}
	if len(spec.OutputSchema) > 0 {
		b.WriteString(", and a result checked against its output schema")
	}
	fmt.Fprintf(b, ".\n**Time limit:** %d seconds a run. No network.\n\n", int(spec.Timeout().Seconds()))
}

// writeChanges shows the line-by-line comparison with the approved
// version, when there is one.
func writeChanges(b *strings.Builder, v, prior *scripts.Version) error {
	if prior == nil {
		b.WriteString("This script has never been approved: everything below is new.\n\n")
		return nil
	}
	fmt.Fprintf(b, "Version %d is approved and keeps running until this one is approved. Lines marked `-` are removed, `+` added.\n\n", prior.Number)
	decl, err := scripts.Exact("the approved version's declaration", scripts.Diff(specText(prior.Spec), specText(v.Spec)))
	if err != nil {
		return refusef("%s", err)
	}
	src, err := scripts.Exact("the approved version's source", scripts.Diff(prior.Source, v.Source))
	if err != nil {
		return refusef("%s", err)
	}
	fmt.Fprintf(b, "**What changed in the declaration since version %d:**\n%s\n\n", prior.Number, decl)
	fmt.Fprintf(b, "**What changed in the source since version %d:**\n%s\n\n", prior.Number, src)
	return nil
}

// sampleSection is the end of an approval card: what the draft did when
// Kit ran it once on its own sample. It is the only part that may be
// shortened.
func sampleSection(v *scripts.Version, out *scripts.Outcome) string {
	var b strings.Builder
	b.WriteString("**Sample run** (made by Kit just now, in an empty sandbox with no network, given only the sample arguments and sample files in the declaration):\n")
	if out.OK() {
		fmt.Fprintf(&b, "Succeeded in %s.\n", out.Duration.Round(10*time.Millisecond))
	} else {
		fmt.Fprintf(&b, "FAILED: %s.\n", scripts.OneLine(out.Failure(), 300))
	}
	if strings.TrimSpace(out.Stdout) != "" {
		fmt.Fprintf(&b, "Printed:\n%s\n", scripts.FenceSample(out.Stdout, samplePart))
	}
	if strings.TrimSpace(out.Stderr) != "" {
		fmt.Fprintf(&b, "Errors printed:\n%s\n", scripts.FenceSample(out.Stderr, samplePart))
	}
	if out.Result != "" {
		fmt.Fprintf(&b, "Result (out/result.json):\n%s\n", scripts.FenceSample(out.Result, samplePart))
	}
	for _, name := range v.Spec.Outputs {
		if body, ok := out.Outputs[name]; ok {
			fmt.Fprintf(&b, "Wrote out/%s:\n%s\n", name, scripts.FenceSample(body, samplePart))
		}
	}
	b.WriteString("\nApproving makes exactly this version the one that runs for everyone who can run the script, and for any job scheduled on it.")
	return b.String()
}
