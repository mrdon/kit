package agents

// What a workspace tool hands back to the model. Output is capped: a
// command that prints a megabyte must not fill the context, and the ends
// of the output are usually what matters.

import (
	"fmt"
	"strings"
	"time"
)

const (
	// execOutputMax caps each of stdout and stderr in a bash result.
	execOutputMax = 20_000
	// execOutputHead is how much of a cut stream comes from its start;
	// the rest comes from its end, where errors and results usually are.
	execOutputHead = 6_000
	// readMaxLines and readMaxBytes cap one read_file result.
	readMaxLines = 2000
	readMaxBytes = 60_000
)

// formatExec renders a command's result. A command the sandbox killed is
// said to be killed, first, so it can't be mistaken for one that failed
// on its own.
func formatExec(res SandboxExecResult, timeout time.Duration) string {
	var b strings.Builder
	switch {
	case res.TimedOut:
		fmt.Fprintf(&b, "KILLED: the command ran past its %d second timeout and was stopped. Anything below is what it printed before that.\n", int(timeout.Seconds()))
	case res.Killed != "":
		fmt.Fprintf(&b, "KILLED: the sandbox stopped the command (%s). Anything below is what it printed before that.\n", res.Killed)
	default:
		fmt.Fprintf(&b, "exit code: %d\n", res.ExitCode)
	}
	writeStream(&b, "stdout", res.Stdout)
	writeStream(&b, "stderr", res.Stderr)
	return strings.TrimRight(b.String(), "\n")
}

func writeStream(b *strings.Builder, name, out string) {
	if out == "" {
		return
	}
	fmt.Fprintf(b, "%s:\n%s", name, clipMiddle(out, execOutputMax, execOutputHead))
	if !strings.HasSuffix(out, "\n") {
		b.WriteByte('\n')
	}
}

// clipMiddle keeps the first head bytes and the last limit-head bytes of
// s, saying how much was cut between them.
func clipMiddle(s string, limit, head int) string {
	if len(s) <= limit {
		return s
	}
	tail := limit - head
	cut := len(s) - limit
	return strings.ToValidUTF8(s[:head], "") +
		fmt.Sprintf("\n[... %d bytes cut; write output to a file and read the part you need ...]\n", cut) +
		strings.ToValidUTF8(s[len(s)-tail:], "")
}

// clipLines returns lines offset.. (1-based) of text, at most limit of
// them and readMaxBytes in all, with a closing note when there is more.
func clipLines(text string, offset, limit int) string {
	if text == "" {
		return "(empty file)"
	}
	if offset < 1 {
		offset = 1
	}
	if limit < 1 || limit > readMaxLines {
		limit = readMaxLines
	}
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	total := len(lines)
	if offset > total {
		return fmt.Sprintf("(the file has %d lines; offset %d is past the end)", total, offset)
	}
	var b strings.Builder
	shown := 0
	for _, line := range lines[offset-1:] {
		if shown == limit || b.Len()+len(line) > readMaxBytes {
			break
		}
		b.WriteString(line)
		shown++
	}
	if shown == 0 {
		// One line longer than the whole budget: show its start.
		b.WriteString(strings.ToValidUTF8(lines[offset-1][:readMaxBytes], ""))
		return b.String() + fmt.Sprintf("\n[line %d of %d is cut: it is longer than %d bytes]", offset, total, readMaxBytes)
	}
	if last := offset + shown - 1; last < total {
		if !strings.HasSuffix(b.String(), "\n") {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "[showing lines %d-%d of %d; read on with offset %d]", offset, last, total, last+1)
	}
	return b.String()
}
