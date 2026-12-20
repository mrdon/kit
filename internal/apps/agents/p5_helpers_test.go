package agents

// Helpers for the P5 tests: code triggers, and calling tools
// of other apps on both surfaces.

import (
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// makeDue moves a job's next fire into the past.
func (w *world) makeDue(jobID uuid.UUID, ago time.Duration) {
	w.t.Helper()
	if _, err := w.pool.Exec(w.ctx,
		`UPDATE jobs SET next_run_at = now() - make_interval(secs => $3) WHERE tenant_id = $1 AND id = $2`,
		w.tenant.ID, jobID, ago.Seconds()); err != nil {
		w.t.Fatalf("making job due: %v", err)
	}
}

// drain runs what is due until nothing is left queued. This world's agent
// lane takes one job a tick.
func (w *world) drain() {
	w.t.Helper()
	for range 8 {
		w.runDue()
		queued := false
		for _, r := range w.runs() {
			queued = queued || r.Status == StatusQueued
		}
		if !queued {
			return
		}
	}
}

// subjectRun opens a task about a person for an agent, as a code trigger
// does, and runs it to the end.
func (w *world) subjectRun(agentID uuid.UUID, subject *services.Caller) {
	w.t.Helper()
	w.subjectTask("Look after "+subject.UserID.String()[:8], agentID, subject)
	w.drain()
}

// job reloads a jobs row.
func (w *world) job(id uuid.UUID) *models.Job {
	w.t.Helper()
	j, err := models.GetJob(w.ctx, w.pool, w.tenant.ID, id)
	if err != nil || j == nil {
		w.t.Fatalf("loading job %s: %v", id, err)
	}
	return j
}

// appMCP calls an MCP tool of any app as a caller.
func (w *world) appMCP(app string, c *services.Caller, name string, args map[string]any) (string, bool) {
	w.t.Helper()
	for _, a := range apps.All() {
		if a.Name() != app {
			continue
		}
		for _, tool := range a.RegisterMCPTools(w.pool, services.New(w.pool, nil, "", nil)) {
			if tool.Tool.Name != name {
				continue
			}
			var req mcp.CallToolRequest
			req.Params.Name = name
			req.Params.Arguments = args
			res, err := tool.Handler(auth.WithCaller(w.ctx, c), req)
			if err != nil {
				w.t.Fatalf("mcp %s: %v", name, err)
			}
			var text strings.Builder
			for _, part := range res.Content {
				if tc, ok := part.(mcp.TextContent); ok {
					text.WriteString(tc.Text)
				}
			}
			return text.String(), res.IsError
		}
	}
	w.t.Fatalf("no MCP tool %s in app %s", name, app)
	return "", true
}

// toolsOffered lists the tool names a model request offered.
func toolsOffered(req anthropic.Request) []string {
	out := make([]string, 0, len(req.Tools))
	for _, tl := range req.Tools {
		out = append(out, tl.Name)
	}
	return out
}

// scriptFor is a scripted conversation for the run whose requests mention
// needle.
type scriptFor struct {
	needle string
	steps  []anthropic.Response
}

// routeScripts answers each model request from the script whose needle
// the request mentions, in order within that script. Runs of different
// tasks can then be served in whatever order the scheduler takes them.
func (w *world) routeScripts(scripts ...scriptFor) {
	w.t.Helper()
	var mu sync.Mutex
	next := make([]int, len(scripts))
	w.llm.route = func(req anthropic.Request) (anthropic.Response, bool) {
		text := requestText(w.t, req)
		mu.Lock()
		defer mu.Unlock()
		for i, sc := range scripts {
			if !strings.Contains(text, sc.needle) || next[i] >= len(sc.steps) {
				continue
			}
			next[i]++
			return sc.steps[next[i]-1], true
		}
		return anthropic.Response{}, false
	}
}
