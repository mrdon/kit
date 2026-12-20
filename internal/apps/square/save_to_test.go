package square

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/services"
)

func TestListShifts_SaveToOnBothSurfaces(t *testing.T) {
	props, _ := squareTools[0].Schema["properties"].(map[string]any)
	if props[services.SaveToArg] == nil {
		t.Fatal("square_list_shifts has no save_to in its shared schema")
	}
	// MCP: the argument exists (same schema) and is refused, before any Square call.
	var handler func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)
	for _, tool := range buildSquareMCPTools(&App{}) {
		if tool.Tool.Name == "square_list_shifts" {
			handler = tool.Handler
		}
	}
	if handler == nil {
		t.Fatal("no square_list_shifts MCP tool")
	}
	var req mcp.CallToolRequest
	req.Params.Arguments = map[string]any{"save_to": "raw/shifts.json"}
	caller := &services.Caller{TenantID: uuid.New(), UserID: uuid.New(), IsAdmin: true, Timezone: "UTC"}
	res, err := handler(auth.WithCaller(context.Background(), caller), req)
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	if !res.IsError || !strings.Contains(text.String(), "save_to only works inside a Kit agent's sandbox run") {
		t.Errorf("MCP save_to: isError=%v text=%q", res.IsError, text.String())
	}
}
