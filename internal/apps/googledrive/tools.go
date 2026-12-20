package googledrive

import "github.com/mrdon/kit/internal/services"

const (
	toolList     = "drive_list"
	toolDownload = "drive_download"
	toolReplace  = "drive_replace"
)

// driveTools is the shared ToolMeta list for the agent and MCP surfaces.
// Both surfaces expose the same schemas; the two workspace-bound tools
// answer on MCP with a refusal, as save_to does.
var driveTools = []services.ToolMeta{
	{
		Name: toolList,
		Description: "List the files in a Google Drive folder (read-only; admins, or an agent an admin has granted it to): " +
			"name, id, type, modified time and size, folders first. Name the folder by folder_id, or by path under the " +
			"workspace's configured Drive root (like 'Finance/2027'); give neither to list the root. Shows up to limit " +
			"files (default 100, at most 200); when more remain the reply ends with a page_token to pass back. " +
			"Only folders shared with Kit's Google service account are visible.",
		AdminOnly:    true,
		AgentByGrant: true,
		Effect:       services.EffectRead,
		Schema: services.Props(map[string]any{
			"folder_id":     services.Field("string", "The Drive folder id (the last part of its URL). Takes priority over path."),
			"path":          services.Field("string", "A folder path under the configured Drive root, like 'Finance/2027'. Names must match exactly."),
			"name_contains": services.Field("string", "Optional. Only files whose name contains this text."),
			"limit":         services.Field("integer", "Files to show, 1 to 200. Defaults to 100."),
			"page_token":    services.Field("string", "The page_token from the previous reply, to get the next page."),
		}),
	},
	{
		Name: toolDownload,
		Description: "Download a Google Drive file into your sandbox workspace (read-only; admins, or an agent an admin has granted it to). " +
			"The file never enters your context: it is written to save_to, which is required, and this returns a short summary. " +
			"A Google Sheet is exported (export_as xlsx, the default, or csv for the first sheet), a Google Doc as pdf (default) or docx, " +
			"Slides as pdf; any other file downloads as it is, at most 25 MB. Only works inside an agent run with a sandbox, not over MCP.",
		AdminOnly:    true,
		AgentByGrant: true,
		Effect:       services.EffectRead,
		Schema: services.PropsReq(map[string]any{
			"file_id": services.Field("string", "The Drive file id (from drive_list or the file's URL)."),
			"export_as": map[string]any{
				"type":        "string",
				"enum":        []string{exportXLSX, exportCSV, exportPDF, exportDOCX},
				"description": "For Google Sheets, Docs and Slides only: the format to export. Sheets: xlsx (default) or csv; Docs: pdf (default) or docx; Slides: pdf. Omit for other files.",
			},
			services.SaveToArg: map[string]any{
				"type":        "string",
				"description": "Required. " + services.SaveToDescription,
			},
		}, "file_id", services.SaveToArg),
	},
	{
		Name: toolReplace,
		Description: "Replace the content of an existing Google Drive file with a file from your sandbox workspace, as a new revision: " +
			"the file keeps its id, name, folder and sharing, and Drive keeps the old content in its version history. " +
			"Every call files an approval card showing the file's name, folder, current modified time and the new file's size; " +
			"nothing is uploaded until a person approves, and what is uploaded is the file as it was when you called. " +
			"The workspace file is at most 25 MB and must be the same kind of file as the one it replaces (a PDF over a PDF); " +
			"a Google Sheet is replaced from an .xlsx and a Google Doc from a .docx, which Drive converts in place. Needs the file shared with Kit's Google service account as Editor. " +
			"Only works inside an agent run with a sandbox, not over MCP.",
		AdminOnly:    true,
		AgentByGrant: true,
		Effect:       services.EffectExternal,
		Schema: services.PropsReq(map[string]any{
			"file_id":     services.Field("string", "The Drive file id to replace."),
			"source_path": services.Field("string", "The workspace path of the new file, like out/report.pdf."),
		}, "file_id", "source_path"),
	},
}
