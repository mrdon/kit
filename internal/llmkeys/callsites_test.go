package llmkeys_test

// "Every AI call for a tenant uses its key" is a claim about the whole
// program, so it is pinned here against the source rather than sampled:
//
//   - every place that reaches the Anthropic API is listed, with how its
//     context comes to be stamped;
//   - every place that stamps is checked to still do so;
//   - every place that starts from a bare context is listed, because a
//     bare context is how a stamp gets lost.
//
// When this test fails you have added, moved or removed one of those.
// Work out how the new code's context gets its tenant's key (it inherits
// a stamped context, or calls llmkeys.Stamp itself), then update the
// table. The per-entry-point tests (auth, scheduler, agents, task) show
// the stamps working at run time.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// modelCallSites is every call, outside tests, to a function that sends a
// request to Anthropic. Key: "file:enclosing func -> callee".
var modelCallSites = map[string]string{
	"internal/agent/loop.go:callLLM -> CreateMessage": "The agent loop. agent.RunWithResult stamps the run's tenant before anything else, " +
		"so every caller of the loop is covered: Slack messages, scheduled agent jobs, named-agent runs, card chat, " +
		"console and poster chat, the public widget, email intake, run_job, onboarding.",
	"internal/anthropic/vision.go:DescribeImage -> CreateMessage": "A helper: uses its caller's context (read_attachment, below).",
	"internal/apps/attachment/tool.go:readAttachment -> DescribeImage": "The read_attachment tool. Agent surface: inside the agent loop. " +
		"MCP: the caller middleware. Approved from a card: the resolve executor stamps.",
	"internal/apps/menu/describe.go:draftNote -> CreateMessage": "A console button: the session middleware stamps the caller's tenant.",
	"internal/apps/posters/llm.go:askJSON -> CreateMessage": "Poster tools and pages. Tools: the agent loop or the MCP caller middleware. " +
		"Console pages: the session middleware. Scheduled work: Scheduler.dispatchTask. The events change listener runs on its caller's context.",
	"internal/apps/task/categorize.go:generateCategory -> CreateMessage":     "runCategorizer, a detached goroutine, stamps its tenant itself.",
	"internal/apps/task/resolutions.go:generateResolutions -> CreateMessage": "runResolutionSuggester, a detached goroutine, stamps its tenant itself.",
	"internal/ingest/converter.go:ConvertToSkill -> CreateMessage":           "File ingestion from a Slack upload: App.HandleSlackEvent stamps before ingesting.",
	"internal/tools/job_classify.go:ClassifyTaskModel -> CreateMessage":      "The create_job tool. Agent surface: inside the agent loop. MCP: the caller middleware.",

	// GET /v1/models. None of these take the key from the context.
	"internal/anthropic/latest.go:ResolveLatest -> listModels":  "The model resolver: Kit's global key, deliberately. Model IDs are process state, not tenant work.",
	"internal/anthropic/latest.go:listModels -> listModelsWith": "The resolver's request, on the global key passed explicitly.",
	"internal/anthropic/keys.go:CheckKey -> listModelsWith":     "The live check of a key being saved: sent on that candidate key, passed explicitly.",
	"internal/llmkeys/validate.go:ValidateKey -> CheckKey":      "Validation of a key on the setup page: the candidate key, never the context's.",
}

// modelCallees are the functions whose calls the table above must list.
var modelCallees = map[string]bool{
	"CreateMessage": true, "DescribeImage": true, "CheckKey": true, "listModels": true, "listModelsWith": true,
}

// stampPoints is every function that must stamp a tenant's key.
var stampPoints = map[string]string{
	"internal/agent/agent.go:RunWithResult":                    "every run of the agent loop",
	"internal/scheduler/runner.go:dispatchTask":                "every claimed job, whatever its runner",
	"internal/scheduler/runner.go:RunJobNow":                   "a job run by hand (run_job)",
	"internal/auth/middleware.go:withCaller":                   "session cookie, bearer token and MCP callers",
	"internal/auth/tenant_path.go:TenantFromPath":              "every /{slug}/ route, signed in or not",
	"internal/app.go:HandleSlackEvent":                         "Slack messages and file uploads",
	"internal/app.go:HandlePostInstall":                        "onboarding after install",
	"internal/apps/agents/run.go:execute":                      "named-agent runs (and the key recorded on agent_runs)",
	"internal/apps/task/categorize.go:runCategorizer":          "detached categorizer goroutine",
	"internal/apps/task/resolutions.go:runResolutionSuggester": "detached resolution goroutine",
	"internal/apps/task/email_intake.go:triggerEmailIntakeNow": "detached manual email scan",
	"internal/mcp/jobs.go:buildRunTaskTool":                    "detached run_job goroutine",
	"cmd/kit/gated_tools.go:buildResolveToolExecutor":          "an approved gated tool call",
}

// bareContexts is every context.Background() or context.TODO() outside
// tests, with why no tenant's model call can lose its stamp there.
var bareContexts = map[string]string{
	"cmd/kit/main.go:main":                                     "process root; tenant work is stamped where it starts",
	"internal/app.go:HandleSlackEvent":                         "stamped as soon as the tenant is known",
	"internal/apps/posters/app.go:Init":                        "installs built-in templates at startup; no model call",
	"internal/apps/task/categorize.go:runCategorizer":          "wrapped in llmkeys.StampTenant",
	"internal/apps/task/resolutions.go:runResolutionSuggester": "wrapped in llmkeys.StampTenant",
	"internal/apps/task/email_intake.go:triggerEmailIntakeNow": "wrapped in llmkeys.Stamp",
	"internal/mcp/jobs.go:buildRunTaskTool":                    "wrapped in llmkeys.StampTenant",
	"internal/slack/oauth.go:HandleCallback":                   "runs App.HandlePostInstall, which stamps",
	"internal/database/migrate.go:Migrate":                     "migrations; no model call",
	"internal/posterrender/process.go:relay":                   "logging the renderer's output; no model call",
	"internal/posterrender/process.go:loop":                    "polling the renderer's health; no model call",
}

type sourceFacts struct {
	modelCalls map[string]bool
	stamps     map[string]bool
	bare       map[string]bool
	// rawCallerInjections are context.WithValue(..., callerKey, ...) calls
	// in internal/auth, by enclosing function.
	rawCallerInjections []string
	// slackOrder holds positions inside HandleSlackEvent.
	slackStamp, slackFirstModelWork token.Pos
}

func scanSource(t *testing.T) sourceFacts {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	facts := sourceFacts{modelCalls: map[string]bool{}, stamps: map[string]bool{}, bare: map[string]bool{}}
	fset := token.NewFileSet()
	for _, dir := range []string{"internal", "cmd/kit"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			if strings.Contains(rel, "/llmkeystest/") || strings.HasPrefix(rel, "internal/testdb/") {
				return nil // test support, not production code
			}
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				scanFunc(&facts, rel, fn)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("scanning %s: %v", dir, err)
		}
	}
	return facts
}

func scanFunc(facts *sourceFacts, rel string, fn *ast.FuncDecl) {
	where := rel + ":" + fn.Name.Name
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkg, _ := sel.X.(*ast.Ident)
		name := sel.Sel.Name
		switch {
		case modelCallees[name]:
			facts.modelCalls[where+" -> "+name] = true
			if where == "internal/app.go:HandleSlackEvent" && facts.slackFirstModelWork == token.NoPos {
				facts.slackFirstModelWork = call.Pos()
			}
		case pkg != nil && pkg.Name == "llmkeys" && (name == "Stamp" || name == "StampTenant"):
			facts.stamps[where] = true
			if where == "internal/app.go:HandleSlackEvent" && facts.slackStamp == token.NoPos {
				facts.slackStamp = call.Pos()
			}
		case pkg != nil && pkg.Name == "context" && (name == "Background" || name == "TODO"):
			facts.bare[where] = true
		case pkg != nil && pkg.Name == "context" && name == "WithValue" && strings.HasPrefix(rel, "internal/auth/"):
			if len(call.Args) == 3 {
				if key, ok := call.Args[1].(*ast.Ident); ok && key.Name == "callerKey" {
					facts.rawCallerInjections = append(facts.rawCallerInjections, fn.Name.Name)
				}
			}
		}
		// The two things HandleSlackEvent does that can call the model.
		if where == "internal/app.go:HandleSlackEvent" && (name == "ingestFiles" || name == "Run") &&
			facts.slackFirstModelWork == token.NoPos {
			facts.slackFirstModelWork = call.Pos()
		}
		return true
	})
}

// diff reports what is in got but not want, and the reverse.
func diff(got map[string]bool, want map[string]string) (added, missing []string) {
	for k := range got {
		if _, ok := want[k]; !ok {
			added = append(added, k)
		}
	}
	for k := range want {
		if !got[k] {
			missing = append(missing, k)
		}
	}
	sort.Strings(added)
	sort.Strings(missing)
	return added, missing
}

func TestEveryModelCallSiteIsAccountedFor(t *testing.T) {
	facts := scanSource(t)
	added, missing := diff(facts.modelCalls, modelCallSites)
	for _, s := range added {
		t.Errorf("new call to the Anthropic API: %s\n\tMake sure its context is stamped with the tenant's key "+
			"(see internal/llmkeys), then add it to modelCallSites with how.", s)
	}
	for _, s := range missing {
		t.Errorf("modelCallSites lists a call that is gone or has moved: %s", s)
	}
}

func TestEveryStampPointStillStamps(t *testing.T) {
	facts := scanSource(t)
	for where, what := range stampPoints {
		if !facts.stamps[where] {
			t.Errorf("%s no longer calls llmkeys.Stamp or StampTenant; it covers: %s", where, what)
		}
	}
	for where := range facts.stamps {
		if _, ok := stampPoints[where]; !ok {
			t.Errorf("%s stamps a tenant key but is not in stampPoints; add it so removing it is noticed", where)
		}
	}
	// Every way a Caller reaches a request context goes through withCaller.
	for _, fn := range facts.rawCallerInjections {
		if fn != "withCaller" {
			t.Errorf("internal/auth: %s puts a Caller on a context directly; use withCaller so the tenant's key is stamped", fn)
		}
	}
	if len(facts.rawCallerInjections) == 0 {
		t.Error("found no caller injection in internal/auth; has callerKey been renamed? Update this test.")
	}
	// HandleSlackEvent must stamp before it ingests files or runs the agent.
	if facts.slackStamp == token.NoPos || facts.slackFirstModelWork == token.NoPos {
		t.Fatal("could not find the stamp and the model work in App.HandleSlackEvent; update this test")
	}
	if facts.slackStamp > facts.slackFirstModelWork {
		t.Error("App.HandleSlackEvent stamps the tenant's key after it has already started work that can call the model")
	}
}

func TestEveryBareContextIsAccountedFor(t *testing.T) {
	facts := scanSource(t)
	added, missing := diff(facts.bare, bareContexts)
	for _, s := range added {
		t.Errorf("new context.Background()/TODO(): %s\n\tA bare context drops the tenant's Anthropic key stamp. If the code "+
			"under it can call the model, wrap it in llmkeys.Stamp or StampTenant. Either way add it to bareContexts with why it is safe.", s)
	}
	for _, s := range missing {
		t.Errorf("bareContexts lists a bare context that is gone or has moved: %s", s)
	}
}
