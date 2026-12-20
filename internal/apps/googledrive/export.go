package googledrive

import "fmt"

// Export formats an agent may ask for.
const (
	exportXLSX = "xlsx"
	exportCSV  = "csv"
	exportPDF  = "pdf"
	exportDOCX = "docx"
)

var exportMimes = map[string]string{
	exportXLSX: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	exportCSV:  "text/csv",
	exportPDF:  "application/pdf",
	exportDOCX: "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
}

// exportRule is what a Google-native type can be exported to; the first
// format is the default.
type exportRule struct {
	kind    string
	formats []string
}

var nativeExports = map[string]exportRule{
	"application/vnd.google-apps.spreadsheet":  {"Google Sheet", []string{exportXLSX, exportCSV, exportPDF}},
	"application/vnd.google-apps.document":     {"Google Doc", []string{exportPDF, exportDOCX}},
	"application/vnd.google-apps.presentation": {"Google Slides file", []string{exportPDF}},
}

// pickExport resolves export_as for a native file: the format's name and
// mime type.
func pickExport(nativeMime, asked string) (format, mime string, err error) {
	rule, ok := nativeExports[nativeMime]
	if !ok {
		rule = exportRule{"Google file", []string{exportPDF}}
	}
	if asked == "" {
		asked = rule.formats[0]
	}
	for _, f := range rule.formats {
		if f == asked {
			return f, exportMimes[f], nil
		}
	}
	return "", "", fmt.Errorf("a %s can be exported as %v, not %q", rule.kind, rule.formats, asked)
}
