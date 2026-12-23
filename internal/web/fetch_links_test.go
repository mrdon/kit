package web

import (
	"slices"
	"testing"
)

func TestContentLinks(t *testing.T) {
	got := contentLinks(`<p><a href="https://x.example/a?b=1&amp;c=2">a</a> <img src="https://x.example/i"><a name="n">b</a></p>`)
	if !slices.Equal(got, []string{"https://x.example/a?b=1&c=2"}) {
		t.Errorf("links = %q", got)
	}
}
