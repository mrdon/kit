package scripts

import "strings"

// maxDiffLines bounds the line-by-line comparison. Past it the diff is
// every old line removed and every new line added, which is still the
// whole truth.
const maxDiffLines = 3000

// Diff returns a line diff of two texts: every line of both, in order,
// prefixed "  " (unchanged), "- " (only in before) or "+ " (only in
// after). Nothing is elided: an approver sees all of the new source.
func Diff(before, after string) string {
	a, b := splitLines(before), splitLines(after)
	var out strings.Builder
	if len(a) > maxDiffLines || len(b) > maxDiffLines {
		emit(&out, "- ", a)
		emit(&out, "+ ", b)
		return out.String()
	}
	// lcs[i][j] is the length of the longest common subsequence of
	// a[i:] and b[j:].
	lcs := make([][]int, len(a)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			out.WriteString("  " + a[i] + "\n")
			i, j = i+1, j+1
		case lcs[i+1][j] >= lcs[i][j+1]:
			out.WriteString("- " + a[i] + "\n")
			i++
		default:
			out.WriteString("+ " + b[j] + "\n")
			j++
		}
	}
	emit(&out, "- ", a[i:])
	emit(&out, "+ ", b[j:])
	return out.String()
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
	return strings.Split(strings.TrimSuffix(strings.ReplaceAll(s, "\r\n", "\n"), "\n"), "\n")
}
