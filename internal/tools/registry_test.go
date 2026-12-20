// Registry-side tests for the Phase 4d visibility rules. The registry owns
// two filtering axes — AdminOnly and VisibleToRoles — and these tests
// exercise each independently plus the interaction between them. No DB is
// required.
package tools

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools/approval"
)

func TestAnyIntersect(t *testing.T) {
	cases := []struct {
		name string
		a, b []string
		want bool
	}{
		{"both empty", nil, nil, false},
		{"a empty", nil, []string{"x"}, false},
		{"b empty", []string{"x"}, nil, false},
		{"no overlap", []string{"x"}, []string{"y"}, false},
		{"one overlap", []string{"x", "y"}, []string{"y"}, true},
		{"case sensitive", []string{"X"}, []string{"x"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := anyIntersect(c.a, c.b); got != c.want {
				t.Errorf("anyIntersect(%v, %v) = %v, want %v", c.a, c.b, got, c.want)
			}
		})
	}
}

func TestIsDefVisible_AdminOnly(t *testing.T) {
	admin := &services.Caller{IsAdmin: true}
	user := &services.Caller{IsAdmin: false}

	adminTool := Def{Name: "purge", AdminOnly: true}
	openTool := Def{Name: "search"}

	if !IsDefVisible(adminTool, admin) {
		t.Error("admin should see adminTool")
	}
	if IsDefVisible(adminTool, user) {
		t.Error("non-admin should not see adminTool")
	}
	if !IsDefVisible(openTool, user) {
		t.Error("non-admin should see openTool")
	}
}

func TestIsDefVisible_RoleGated(t *testing.T) {
	bartender := &services.Caller{Roles: []string{"bartender"}}
	manager := &services.Caller{Roles: []string{"manager"}}

	gated := Def{Name: "lookup", VisibleToRoles: []string{"bartender"}}

	if !IsDefVisible(gated, bartender) {
		t.Error("bartender should see gated tool")
	}
	if IsDefVisible(gated, manager) {
		t.Error("manager should not see gated tool")
	}
	// Nil caller is maximally restrictive.
	if IsDefVisible(gated, nil) {
		t.Error("nil caller should not see gated tool")
	}
}

func TestIsDefVisible_AdminSuperuserBypass(t *testing.T) {
	// IsAdmin (derived from membership in the builtin admin role at Caller
	// construction) is a tenant-scoped superuser flag: admins see
	// everything regardless of AdminOnly or VisibleToRoles. A non-admin
	// with the right role still sees role-gated tools.
	adminNoRole := &services.Caller{IsAdmin: true}
	roleNoAdmin := &services.Caller{Roles: []string{"bartender"}}
	nobody := &services.Caller{}

	// AdminOnly + VisibleToRoles: admin sees it without needing the role.
	d1 := Def{Name: "x", AdminOnly: true, VisibleToRoles: []string{"bartender"}}
	if !IsDefVisible(d1, adminNoRole) {
		t.Error("admin should see AdminOnly+role tool without the role")
	}
	if IsDefVisible(d1, roleNoAdmin) {
		t.Error("role holder without admin should not see AdminOnly tool")
	}

	// Role-only tool: admin sees it regardless of roles.
	d2 := Def{Name: "y", VisibleToRoles: []string{"bartender"}}
	if !IsDefVisible(d2, adminNoRole) {
		t.Error("admin should see role-gated tool without the role")
	}
	if !IsDefVisible(d2, roleNoAdmin) {
		t.Error("role holder should see role-gated tool")
	}
	if IsDefVisible(d2, nobody) {
		t.Error("non-admin without role should not see role-gated tool")
	}
}

// stubGateCreator captures the tool/args it was asked to gate and
// returns a stable card id. Lets the caller-gate tests observe the
// gate path without spinning up the real cards app.
type stubGateCreator struct {
	calls []stubGateCall
}

type stubGateCall struct {
	toolName string
	args     json.RawMessage
	preview  GateCardPreview
}

func (s *stubGateCreator) CreateGateCard(_ context.Context, _ *ExecContext, toolName string, args json.RawMessage, preview GateCardPreview) (uuid.UUID, string, error) {
	s.calls = append(s.calls, stubGateCall{toolName: toolName, args: args, preview: preview})
	return uuid.New(), "", nil
}

func withGateCreator(t *testing.T, g GateCreator) *stubGateCreator {
	t.Helper()
	prev := currentGateCreator
	stub, ok := g.(*stubGateCreator)
	if !ok {
		stub = &stubGateCreator{}
		g = stub
	}
	SetGateCreator(g)
	t.Cleanup(func() { SetGateCreator(prev) })
	return stub
}

func TestRegister_AutoInjectsRequireApprovalSchema(t *testing.T) {
	r := &Registry{handlers: map[string]HandlerFunc{}}
	r.Register(Def{
		Name: "demo",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"text": map[string]any{"type": "string"},
			},
		},
		Handler: func(_ *ExecContext, _ json.RawMessage) (string, error) { return "", nil },
	})
	def, _ := r.defByName("demo")
	props, _ := def.Schema["properties"].(map[string]any)
	if _, ok := props[requireApprovalField]; !ok {
		t.Fatalf("expected require_approval in properties, got %v", props)
	}
}

func TestRegister_DenyCallerGateSkipsInjection(t *testing.T) {
	r := &Registry{handlers: map[string]HandlerFunc{}}
	r.Register(Def{
		Name: "locked",
		Schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"text": map[string]any{"type": "string"}},
		},
		DenyCallerGate: true,
		Handler:        func(_ *ExecContext, _ json.RawMessage) (string, error) { return "", nil },
	})
	def, _ := r.defByName("locked")
	props, _ := def.Schema["properties"].(map[string]any)
	if _, ok := props[requireApprovalField]; ok {
		t.Fatal("require_approval should not be injected on a DenyCallerGate tool")
	}
}

func TestRegister_DoesNotMutateSharedSchema(t *testing.T) {
	// Two registries built from the same Def literal must not share
	// a mutated properties map.
	shared := map[string]any{
		"type":       "object",
		"properties": map[string]any{"x": map[string]any{"type": "string"}},
	}
	r1 := &Registry{handlers: map[string]HandlerFunc{}}
	r1.Register(Def{Name: "t", Schema: shared, Handler: func(_ *ExecContext, _ json.RawMessage) (string, error) { return "", nil }})
	props, _ := shared["properties"].(map[string]any)
	if _, leaked := props[requireApprovalField]; leaked {
		t.Fatal("Register mutated the caller's shared schema map")
	}
}

func TestReadRequireApproval(t *testing.T) {
	cases := []struct {
		name  string
		in    string
		flag  bool
		clean string
	}{
		{"absent", `{"text":"hi"}`, false, `{"text":"hi"}`},
		{"false", `{"text":"hi","require_approval":false}`, false, `{"text":"hi"}`},
		{"true", `{"text":"hi","require_approval":true}`, true, `{"text":"hi"}`},
		{"empty", ``, false, ``},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			flag, cleaned := services.ReadRequireApproval(json.RawMessage(c.in))
			if flag != c.flag {
				t.Errorf("flag = %v, want %v", flag, c.flag)
			}
			// Compare by re-parsing so key order doesn't matter.
			var got, want map[string]any
			_ = json.Unmarshal(cleaned, &got)
			_ = json.Unmarshal([]byte(c.clean), &want)
			if len(got) != len(want) {
				t.Errorf("cleaned keys = %v, want %v", got, want)
			}
			for k, v := range want {
				if got[k] != v {
					t.Errorf("cleaned[%q] = %v, want %v", k, got[k], v)
				}
			}
		})
	}
}

func TestExecute_CallerGateTriggersCard(t *testing.T) {
	stub := withGateCreator(t, nil)
	handlerRan := false
	r := &Registry{handlers: map[string]HandlerFunc{}}
	r.Register(Def{
		Name: "demo",
		Schema: map[string]any{
			"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}},
		},
		Handler: func(_ *ExecContext, _ json.RawMessage) (string, error) {
			handlerRan = true
			return "ran", nil
		},
	})

	res, err := r.ExecuteWithResult(&ExecContext{Ctx: context.Background()}, "demo", json.RawMessage(`{"text":"hi","require_approval":true}`))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !res.Halted {
		t.Error("expected Halted=true when require_approval=true without token")
	}
	if handlerRan {
		t.Error("handler should not have run on a caller-gated call")
	}
	if len(stub.calls) != 1 {
		t.Fatalf("gate creator calls = %d, want 1", len(stub.calls))
	}
	// The require_approval field should be stripped from the args
	// forwarded to the card so the handler (and card UI) never see it.
	var forwarded map[string]any
	if err := json.Unmarshal(stub.calls[0].args, &forwarded); err != nil {
		t.Fatalf("card args: %v", err)
	}
	if _, leaked := forwarded[requireApprovalField]; leaked {
		t.Error("require_approval should be stripped before gate creation")
	}
}

func TestExecute_CallerGateFalsePassesThrough(t *testing.T) {
	withGateCreator(t, nil)
	called := 0
	r := &Registry{handlers: map[string]HandlerFunc{}}
	r.Register(Def{
		Name: "demo",
		Schema: map[string]any{
			"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}},
		},
		Handler: func(_ *ExecContext, input json.RawMessage) (string, error) {
			called++
			// Handler must not see require_approval.
			var args map[string]any
			_ = json.Unmarshal(input, &args)
			if _, leaked := args[requireApprovalField]; leaked {
				t.Error("handler received require_approval in input")
			}
			return "ran", nil
		},
	})
	res, err := r.ExecuteWithResult(&ExecContext{Ctx: context.Background()}, "demo", json.RawMessage(`{"text":"hi","require_approval":false}`))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Halted || res.Output != "ran" || called != 1 {
		t.Errorf("unexpected result: halted=%v out=%q called=%d", res.Halted, res.Output, called)
	}
}

func TestExecute_ApprovalTokenBypassesCallerGate(t *testing.T) {
	withGateCreator(t, nil)
	called := 0
	r := &Registry{handlers: map[string]HandlerFunc{}}
	r.Register(Def{
		Name:    "demo",
		Schema:  map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}},
		Handler: func(_ *ExecContext, _ json.RawMessage) (string, error) { called++; return "ran", nil },
	})
	ctx := approval.WithToken(context.Background(), approval.Mint(uuid.New(), uuid.New()))
	res, err := r.ExecuteWithResult(&ExecContext{Ctx: ctx}, "demo", json.RawMessage(`{"text":"hi","require_approval":true}`))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Halted || called != 1 {
		t.Errorf("expected direct dispatch with approval token; halted=%v called=%d", res.Halted, called)
	}
}

func TestExecute_DenyCallerGateIgnoresFlag(t *testing.T) {
	withGateCreator(t, nil)
	called := 0
	r := &Registry{handlers: map[string]HandlerFunc{}}
	r.Register(Def{
		Name:           "locked",
		Schema:         map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}},
		DenyCallerGate: true,
		Handler: func(_ *ExecContext, input json.RawMessage) (string, error) {
			called++
			// DenyCallerGate tools must still see require_approval in
			// the payload if the agent somehow sends it — no stripping.
			var args map[string]any
			_ = json.Unmarshal(input, &args)
			if _, present := args[requireApprovalField]; !present {
				t.Error("DenyCallerGate tool should receive require_approval unmodified")
			}
			return "ran", nil
		},
	})
	res, err := r.ExecuteWithResult(&ExecContext{Ctx: context.Background()}, "locked", json.RawMessage(`{"text":"hi","require_approval":true}`))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Halted || called != 1 {
		t.Errorf("DenyCallerGate tool should run directly; halted=%v called=%d", res.Halted, called)
	}
}

func TestExecute_ValidatesUnknownField(t *testing.T) {
	// Regression: Haiku called add_todo_comment with {"text": "..."}
	// instead of the declared "content" field. The handler silently
	// dropped it, AddComment wrote a NULL-content row, and the agent
	// claimed success. The registry should catch the typo and return a
	// tool_result the LLM can use to retry.
	withGateCreator(t, nil)
	called := 0
	r := &Registry{handlers: map[string]HandlerFunc{}}
	r.Register(Def{
		Name: "note",
		Schema: services.PropsReq(map[string]any{
			"todo_id": services.Field("string", "id"),
			"content": services.Field("string", "comment body"),
		}, "todo_id", "content"),
		Handler: func(_ *ExecContext, _ json.RawMessage) (string, error) {
			called++
			return "ran", nil
		},
	})
	res, err := r.ExecuteWithResult(&ExecContext{Ctx: context.Background()}, "note",
		json.RawMessage(`{"todo_id":"x","text":"hi"}`))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if called != 0 {
		t.Errorf("handler should not have been called on unknown field")
	}
	if !contains(res.Output, "Unknown argument") || !contains(res.Output, "text") {
		t.Errorf("expected unknown-argument tool_result, got %q", res.Output)
	}
	if !contains(res.Output, "content") {
		t.Errorf("expected error to list valid fields including content, got %q", res.Output)
	}
}

func TestExecute_ValidatesMissingRequired(t *testing.T) {
	withGateCreator(t, nil)
	called := 0
	r := &Registry{handlers: map[string]HandlerFunc{}}
	r.Register(Def{
		Name: "note",
		Schema: services.PropsReq(map[string]any{
			"todo_id": services.Field("string", "id"),
			"content": services.Field("string", "body"),
		}, "todo_id", "content"),
		Handler: func(_ *ExecContext, _ json.RawMessage) (string, error) {
			called++
			return "ran", nil
		},
	})
	res, err := r.ExecuteWithResult(&ExecContext{Ctx: context.Background()}, "note",
		json.RawMessage(`{"todo_id":"x"}`))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if called != 0 {
		t.Errorf("handler should not have been called when required field is missing")
	}
	if !contains(res.Output, "Missing required") || !contains(res.Output, "content") {
		t.Errorf("expected missing-required tool_result, got %q", res.Output)
	}
}

func TestExecute_NoArgsSchemaRejectsArgs(t *testing.T) {
	// A tool with no declared properties is a "takes no arguments" tool.
	// Passing any field is a typo or hallucination and must surface as a
	// tool_result so the LLM can correct. No free-form escape hatch.
	withGateCreator(t, nil)
	called := 0
	r := &Registry{handlers: map[string]HandlerFunc{}}
	r.Register(Def{
		Name:   "noargs",
		Schema: map[string]any{"type": "object"},
		Handler: func(_ *ExecContext, _ json.RawMessage) (string, error) {
			called++
			return "ran", nil
		},
	})
	res, err := r.ExecuteWithResult(&ExecContext{Ctx: context.Background()}, "noargs",
		json.RawMessage(`{"anything":"goes"}`))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if called != 0 {
		t.Errorf("handler must not run when no-arg tool receives args")
	}
	if !contains(res.Output, "Unknown argument") {
		t.Errorf("expected unknown-argument rejection, got %q", res.Output)
	}

	// Empty input is valid for a no-arg tool.
	res, err = r.ExecuteWithResult(&ExecContext{Ctx: context.Background()}, "noargs",
		json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("execute empty: %v", err)
	}
	if res.Output != "ran" || called != 1 {
		t.Errorf("no-arg tool should run on empty input; out=%q called=%d", res.Output, called)
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestDefaultGateCardPreview(t *testing.T) {
	// Backstop check that defaults humanise tool name.
	p := defaultGateCardPreview("post_to_channel")
	if p.Title == "" || p.ApproveLabel == "" || p.SkipLabel == "" {
		t.Errorf("default preview fields should be populated: %+v", p)
	}
	if want := "Run post to channel?"; p.Title != want {
		t.Errorf("title = %q, want %q", p.Title, want)
	}
}

// AdminOnly is a rule about people. A named agent is never an admin but an
// admin grants it tools one by one, so a granted AdminOnly tool must be
// visible to it; a plain person, and a non-admin's scheduled job, still
// don't see it.
func TestIsDefVisible_AdminOnlyForAgents(t *testing.T) {
	d := Def{Name: "sales", AdminOnly: true, AgentByGrant: true}
	agent := &services.Caller{AgentUser: true}
	if !IsDefVisible(d, agent) {
		t.Error("a named agent should see an AdminOnly tool (its grants clamp the registry)")
	}
	for name, c := range map[string]*services.Caller{
		"person":        {},
		"person's job":  {Kind: services.CallerAgent},
		"device":        {Kind: services.CallerDevice},
		"widget":        {Kind: services.CallerWidget},
		"nil caller":    nil,
		"role holder":   {Roles: []string{"bartender"}},
		"system caller": {Kind: services.CallerSystem},
	} {
		if IsDefVisible(d, c) {
			t.Errorf("%s sees an AdminOnly tool", name)
		}
	}
	// Role gating still applies to an agent.
	// Without AgentByGrant an AdminOnly tool stays hidden from agents.
	if IsDefVisible(Def{Name: "purge", AdminOnly: true}, agent) {
		t.Error("an agent sees an AdminOnly tool that does not opt in")
	}
	gated := Def{Name: "x", AdminOnly: true, AgentByGrant: true, VisibleToRoles: []string{"bartender"}}
	if IsDefVisible(gated, agent) {
		t.Error("an agent without the role sees a role-gated tool")
	}
}
