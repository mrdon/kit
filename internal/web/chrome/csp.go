package chrome

import (
	"net/http"
	"strings"
)

// LimitImages sets a Content-Security-Policy that lets a page load images
// only from Kit itself and the hosts named. The web apps show text written by
// a model that has read email and other strangers' text; an image URL is
// fetched with no click, so one to any host would carry out whatever the
// model put in it. The Markdown component already refuses such images; this
// holds if something else ever renders one. It covers CSS images too, and
// says nothing about scripts or frames.
func LimitImages(w http.ResponseWriter, hosts ...string) {
	src := append([]string{"img-src 'self' data: blob:"}, hosts...)
	w.Header().Set("Content-Security-Policy", strings.Join(src, " "))
}
