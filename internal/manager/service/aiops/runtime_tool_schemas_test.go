package aiops

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/ongridio/ongrid/internal/manager/biz/aiops/runtime/contract"
	v2 "github.com/ongridio/ongrid/internal/manager/biz/aiops/runtime/v2/chatruntime"
	v3 "github.com/ongridio/ongrid/internal/manager/biz/aiops/runtime/v3/chatruntime"
	"github.com/ongridio/ongrid/internal/manager/biz/aiops/tools"
	"github.com/ongridio/ongrid/internal/manager/biz/aiops/tools/basetool"
)

// Capture the schemas actually bound by the graph, after persona and role filtering.
type schemaCaptureModel struct {
	bound     map[string]*schema.ToolInfo
	requested bool
	result    string
}

func (m *schemaCaptureModel) WithTools(in []*schema.ToolInfo) (einomodel.ToolCallingChatModel, error) {
	m.bound = make(map[string]*schema.ToolInfo, len(in))
	for _, info := range in {
		m.bound[info.Name] = info
	}
	return m, nil
}

func (m *schemaCaptureModel) Generate(_ context.Context, msgs []*schema.Message, _ ...einomodel.Option) (*schema.Message, error) {
	if m.bound["ToolSearch"] != nil && !m.requested {
		m.requested = true
		return schema.AssistantMessage("", []schema.ToolCall{{ID: "search", Type: "function", Function: schema.FunctionCall{
			Name: "ToolSearch", Arguments: `{"query":"select:host_du_summary,get_incident_detail,host_restart_service"}`,
		}}}), nil
	}
	if len(msgs) > 0 && msgs[len(msgs)-1].Role == schema.Tool {
		m.result = msgs[len(msgs)-1].Content
	}
	return schema.AssistantMessage("done", nil), nil
}

func (m *schemaCaptureModel) Stream(ctx context.Context, msgs []*schema.Message, opts ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := m.Generate(ctx, msgs, opts...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]*schema.Message{msg}), nil
}

func newSchemaTestRuntime(t *testing.T, version contract.Version, store *memSessions, cm *schemaCaptureModel) RuntimeEngine {
	t.Helper()
	bag := tools.NewToolBag([]basetool.BaseTool{
		tools.NewDuSummaryTool(nil, nil, nil, nil),
		tools.NewStatFileTool(nil, nil, nil, nil),
		tools.NewFindLargeFilesTool(nil, nil, nil, nil),
		tools.NewGetIncidentDetailTool(nil, nil),
		tools.NewQueryAlertRulesTool(nil, nil),
		tools.NewRestartServiceTool(nil, nil, nil, nil),
	}, 3)
	bag.WithExtra(tools.NewToolSearchTool(nil))
	root := filepath.Join("..", "..", "..", "..", "agents")
	small := []string{"host_du_summary", "host_stat_file", "host_find_large_files", "ToolSearch"}
	large := []string{"host_du_summary", "host_stat_file", "host_find_large_files", "query_alert_rules"}
	denied := []string{"ToolSearch", "get_incident_detail"}
	if version == contract.V2 {
		agents := v2.NewAgentRegistry()
		if err := agents.Load(root); err != nil {
			t.Fatal(err)
		}
		agents.Add(&v2.Agent{Name: "small", Tools: small})
		agents.Add(&v2.Agent{Name: "large", Tools: large})
		agents.Add(&v2.Agent{Name: "blocked", Tools: small, DisallowedTools: []string{"Tool*"}})
		agents.Add(&v2.Agent{Name: "restricted", DisallowedTools: denied})
		rt, err := v2.NewRuntime(v2.Config{Sessions: store, ChatModel: cm, AgentRegistry: agents, ToolBag: bag.SchemasForLLM()})
		if err != nil {
			t.Fatal(err)
		}
		rt.SetToolBag(bag)
		return V2Runtime{Runtime: rt}
	}

	agents := v3.NewAgentRegistry()
	if err := agents.Load(root); err != nil {
		t.Fatal(err)
	}
	agents.Add(&v3.Agent{Name: "small", Tools: small})
	agents.Add(&v3.Agent{Name: "large", Tools: large})
	agents.Add(&v3.Agent{Name: "blocked", Tools: small, DisallowedTools: []string{"Tool*"}})
	agents.Add(&v3.Agent{Name: "restricted", DisallowedTools: denied})
	rt, err := v3.NewRuntime(v3.Config{Sessions: store, ChatModel: cm, AgentRegistry: agents, ToolBag: bag.SchemasForLLM()})
	if err != nil {
		t.Fatal(err)
	}
	rt.SetToolBag(bag)
	return rt
}

func TestRuntimePersonaToolSchemas(t *testing.T) {
	for _, version := range []contract.Version{contract.V2, contract.V3} {
		t.Run(string(version), func(t *testing.T) {
			store, parent := newSeededSessions(7)
			store.sessions[parent].RuntimeVersion = string(version)
			cm := &schemaCaptureModel{}
			engine := newSchemaTestRuntime(t, version, store, cm)

			// Reuse the runtime so expanding a specialist cannot alter the next coordinator turn.
			for _, tc := range []struct {
				name, agent              string
				worker, search, deferred bool
			}{
				{name: "pinned", agent: "specialist-disk", search: true},
				{name: "delegated", agent: "specialist-disk", worker: true, search: true},
				{name: "large custom", agent: "large", search: true, deferred: true},
				{name: "large worker", agent: "large", worker: true, search: true, deferred: true},
				{name: "wildcard deny", agent: "blocked", worker: true},
				{name: "explicit deny", agent: "restricted"},
				{name: "at threshold", agent: "small", search: true},
				{name: "coordinator", agent: "default", search: true, deferred: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					*cm = schemaCaptureModel{}
					if tc.worker {
						store.sessions[parent].AgentID = nil
						w, err := engine.SpawnWorker(t.Context(), contract.SpawnRequest{AgentName: tc.agent, ParentSession: parent, Prompt: "check disk"})
						if err != nil || w == nil || w.Status != contract.WorkerStatusCompleted {
							t.Fatalf("spawn: %+v, %v", w, err)
						}
					} else {
						store.sessions[parent].AgentID = &tc.agent
						if _, err := engine.Handle(t.Context(), &contract.Request{SessionID: parent, Role: "viewer", UserID: 7, UserText: "check disk"}); err != nil {
							t.Fatal(err)
						}
					}
					if (cm.bound["ToolSearch"] != nil) != tc.search || cm.bound["host_restart_service"] != nil ||
						(tc.agent != "default" && cm.bound["get_incident_detail"] != nil) {
						t.Fatalf("unexpected tool access: %v", cm.bound)
					}
					if tc.search {
						cm.checkSearchResult(t)
					}
					cm.checkDiskSchemas(t, tc.deferred)
				})
			}
		})
	}
}

func (cm *schemaCaptureModel) checkSearchResult(t *testing.T) {
	t.Helper()
	var resp struct {
		Tools []struct {
			Name       string
			Parameters struct{ Properties map[string]json.RawMessage }
		}
	}
	if err := json.Unmarshal([]byte(cm.result), &resp); err != nil {
		t.Fatalf("search result %q: %v", cm.result, err)
	}
	found := false
	for _, item := range resp.Tools {
		if cm.bound[item.Name] == nil {
			t.Fatalf("search leaked %s", item.Name)
		}
		if item.Name == "host_du_summary" && item.Parameters.Properties["depth"] != nil {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing full schema: %s", cm.result)
	}
}

func (cm *schemaCaptureModel) checkDiskSchemas(t *testing.T, deferred bool) {
	t.Helper()
	for tool, extra := range map[string]string{"host_du_summary": "depth", "host_stat_file": "", "host_find_large_files": "top_n"} {
		info := cm.bound[tool]
		if info == nil || info.ParamsOneOf == nil {
			t.Fatalf("missing %s", tool)
		}
		params, err := info.ParamsOneOf.ToJSONSchema()
		if err != nil {
			t.Fatal(err)
		}
		if deferred {
			if params.Properties != nil && params.Properties.Len() != 0 {
				t.Errorf("%s lost deferral", tool)
			}
			continue
		}
		if params.Properties == nil {
			t.Fatalf("missing %s properties", tool)
		}
		expected := map[string]string{"device_id": "integer", "paths": "array"}
		if extra != "" {
			expected[extra] = "integer"
		}
		for name, want := range expected {
			field, ok := params.Properties.Get(name)
			if !ok || field == nil || field.Type != want {
				t.Errorf("%s.%s = %v, want %s", tool, name, field, want)
			}
		}
	}
}
