package scripts

import "strings"

// maxDiffCells bounds the table the line comparison builds (two bytes a
// cell, so 4 MB). Past it the changed middle is listed as every old line
// removed and every new line added, which is still the whole truth.
const maxDiffCells = 2 << 20

// Diff returns a line diff of two texts: every line of both, in order,
// prefixed "  " (unchanged), "- " (only in before) or "+ " (only in
// after). Nothing is elided: a reader sees all of the new text.
func Diff(before, after string) string {
	a, b := splitLines(before), splitLines(after)
	var out strings.Builder
	// Lines the two share at the start and the end need no comparing.
	head := 0
	for head < len(a) && head < len(b) && a[head] == b[head] {
		head++
	}
	tail := 0
	for tail < len(a)-head && tail < len(b)-head && a[len(a)-1-tail] == b[len(b)-1-tail] {
		tail++
	}
	emit(&out, "  ", a[:head])
	diffMiddle(&out, a[head:len(a)-tail], b[head:len(b)-tail])
	emit(&out, "  ", a[len(a)-tail:])
	return out.String()
}

func diffMiddle(out *strings.Builder, a, b []string) {
	if len(a) == 0 || len(b) == 0 || (len(a)+1)*(len(b)+1) > maxDiffCells {
		emit(out, "- ", a)
		emit(out, "+ ", b)
		return
	}
	// lcs[i*w+j] is the length of the longest common subsequence of a[i:]
	// and b[j:]. It is at most the shorter side, which the cell bound
	// keeps under 65536.
	w := len(b) + 1
	lcs := make([]uint16, (len(a)+1)*w)
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i*w+j] = lcs[(i+1)*w+j+1] + 1
			} else {
				lcs[i*w+j] = max(lcs[(i+1)*w+j], lcs[i*w+j+1])
			}
		}
	}
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			out.WriteString("  " + a[i] + "\n")
			i, j = i+1, j+1
		case lcs[(i+1)*w+j] >= lcs[i*w+j+1]:
			out.WriteString("- " + a[i] + "\n")
			i++
		default:
			out.WriteString("+ " + b[j] + "\n")
			j++
		}
	}
	emit(out, "- ", a[i:])
	emit(out, "+ ", b[j:])
}

func emit(out *strings.Builder, prefix string, lines []string) {
	for _, l := range lines {
		out.WriteString(prefix + l + "\n")
	}
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}
