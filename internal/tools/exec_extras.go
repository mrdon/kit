package tools

// ToolImage is one picture a tool hands back alongside its text.
type ToolImage struct {
	Mime string
	Data []byte
}

// AttachImage adds a picture to the current tool call's result. Handlers
// call it before returning; ExecuteWithResult moves the images onto the
// ExecResult. At most four per call, and only common raster types, so a
// single tool cannot flood the context.
func (ec *ExecContext) AttachImage(mime string, data []byte) {
	if len(ec.images) >= 4 || len(data) == 0 {
		return
	}
	switch mime {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
	default:
		return
	}
	ec.images = append(ec.images, ToolImage{Mime: mime, Data: data})
}

// takeImages returns and clears the attached images.
func (ec *ExecContext) takeImages() []ToolImage {
	out := ec.images
	ec.images = nil
	return out
}

// MarkFailed records that the current tool call did not do what was
// asked, although it returns an ordinary result rather than an error: a
// sandbox command that exited non-zero, timed out or was killed. The
// agent loop treats it as it treats an error when deciding whether a
// run-ending call later in the same turn may run (the model wrote that
// call before it could see this result).
func (ec *ExecContext) MarkFailed() { ec.failed = true }

// TakeFailed reports whether the call just made was marked failed, and
// clears the mark.
func (ec *ExecContext) TakeFailed() bool {
	out := ec.failed
	ec.failed = false
	return out
}
