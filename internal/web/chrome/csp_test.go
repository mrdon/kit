package chrome

import (
	"net/http/httptest"
	"testing"
)

func TestLimitImages(t *testing.T) {
	for _, c := range []struct {
		hosts []string
		want  string
	}{
		{nil, "img-src 'self' data: blob:"},
		{[]string{"https://drive.google.com"}, "img-src 'self' data: blob: https://drive.google.com"},
	} {
		w := httptest.NewRecorder()
		LimitImages(w, c.hosts...)
		if got := w.Header().Get("Content-Security-Policy"); got != c.want {
			t.Errorf("hosts %v: policy = %q, want %q", c.hosts, got, c.want)
		}
	}
}
