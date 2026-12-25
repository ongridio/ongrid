// ToolSearch reads full schemas from the current turn's authorized tool
// versions. Both select: and keyword queries use the same filtered view.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/ongridio/ongrid/internal/manager/biz/aiops/tools/basetool"
)

// ToolSearchToolName is the wire name the LLM sees. Anthropic's
// harness uses the same string; matching the name keeps prompt
// portability with imported skills/personas.
const ToolSearchToolName = "ToolSearch"

// toolSearchWhenToUse — same wording style as the other WhenToUse
// strings in this package; routing hint.
const toolSearchWhenToUse = "When you see a tool name in the system reminder but its schema is not loaded — query for it here. " +
	"Use 'select:foo,bar' to fetch by exact name(s), or keywords like 'find files' for substring match. " +
	"Returns up to max_results (default 5) full schemas matching the query. " +
	"NOT a replacement for actually invoking the tool — after fetching schema, call the tool directly with the now-loaded parameters."

const toolSearchSchema = `{
  "type": "object",
  "properties": {
    "query": {
      "type": "string",
      "description": "Either 'select:name1,name2,...' for exact name match, or a free-text keyword query that substring-matches name + description + when_to_use."
    },
    "max_results": {
      "type": "integer",
      "description": "Maximum number of tool schemas to return. Default 5; clamped to [1, 20].",
      "default": 5
    }
  },
  "required": ["query"]
}`

// toolSearchArgs is the parsed args struct.
type toolSearchArgs struct {
	Query      string `json:"query"`
	MaxResults int    `json:"max_results"`
}

// toolSearchEntry is one matched tool's metadata in the response. We
// inline the JSON-Schema as a json.RawMessage so the LLM gets the
// untouched schema string (no re-encode round-trip).
type toolSearchEntry struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	WhenToUse   string          `json:"when_to_use,omitempty"`
	Class       string          `json:"class,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

// toolSearchResponse is the JSON body returned to the LLM. We keep the
// envelope minimal — `tools` plus a `query` echo so the LLM can
// reference what it asked for in subsequent turns.
type toolSearchResponse struct {
	Query       string            `json:"query"`
	Tools       []toolSearchEntry `json:"tools"`
	Instruction string            `json:"instruction,omitempty"`
}

// ToolSearchTool has no global catalog. A missing turn view grants no access.
type ToolSearchTool struct {
	log *slog.Logger
}

func NewToolSearchTool(log *slog.Logger) *ToolSearchTool {
	if log == nil {
		log = slog.Default()
	}
	return &ToolSearchTool{log: log}
}

func (t *ToolSearchTool) Info(_ context.Context) (*basetool.ToolInfo, error) {
	return &basetool.ToolInfo{
		Name:        ToolSearchToolName,
		Description: "Fetch full JSON schemas for tools whose details are not yet loaded in this conversation.",
		WhenToUse:   toolSearchWhenToUse,
		Parameters:  json.RawMessage(toolSearchSchema),
		Class:       "read",
	}, nil
}

// InvokableRun parses the query and runs either an exact-name match
// (select:...) or a substring keyword scan over (name + description +
// when_to_use). Always returns valid JSON so the LLM can parse the
// result deterministically; an empty match returns `{"query":"...",
// "tools":[]}` rather than an error.
func (t *ToolSearchTool) InvokableRun(ctx context.Context, argsJSON string, _ ...basetool.InvokeOption) (string, error) {
	var args toolSearchArgs
	if strings.TrimSpace(argsJSON) != "" {
		if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
			return "", fmt.Errorf("%s: bad args: %w", ToolSearchToolName, err)
		}
	}
	if strings.TrimSpace(args.Query) == "" {
		return "", fmt.Errorf("%s: query required", ToolSearchToolName)
	}
	maxResults := args.MaxResults
	if maxResults <= 0 {
		maxResults = 5
	}
	if maxResults > 20 {
		maxResults = 20
	}

	matches := matchTools(ctx, args.Query, maxResults)

	resp := toolSearchResponse{Query: args.Query, Tools: matches}
	if len(matches) == 0 {
		resp.Instruction = "No matching executable tool schema is available in this turn. Do not retry ToolSearch with synonyms. Check the tools already available for the original task. An empty search applies only to this query. Use a routing tool only if one is available in this turn."
	}
	out, err := json.Marshal(resp)
	if err != nil {
		return "", fmt.Errorf("%s: marshal response: %w", ToolSearchToolName, err)
	}
	if t.log != nil {
		t.log.Debug("tool_search invoked",
			slog.String("query", args.Query),
			slog.Int("matches", len(matches)),
			slog.Int("max_results", maxResults),
		)
	}
	return string(out), nil
}

// Preserve the turn's order and return each tool at most once. A refresh
// may have changed the catalog since this turn acquired its executors.
func matchTools(ctx context.Context, query string, maxResults int) []toolSearchEntry {
	q := strings.TrimSpace(query)
	out := make([]toolSearchEntry, 0, maxResults)
	rest, exact := strings.CutPrefix(q, "select:")
	var names map[string]bool
	var tokens []string
	if exact {
		names = make(map[string]bool)
		for name := range strings.SplitSeq(rest, ",") {
			names[strings.TrimSpace(name)] = true
		}
	} else {
		tokens = strings.Fields(strings.ToLower(q))
	}

	seen := make(map[string]bool)
	for _, tool := range basetool.FilteredToolsFromContext(ctx) {
		if tool == nil {
			continue
		}
		info, err := basetool.FullInfo(ctx, tool)
		if err != nil || info == nil || info.Name == "" || seen[info.Name] {
			continue
		}
		seen[info.Name] = true
		if exact {
			if !names[info.Name] {
				continue
			}
		} else if !matchesToolKeywords(info, tokens) {
			continue
		}
		out = append(out, toolSearchEntryFromInfo(info))
		if len(out) >= maxResults {
			break
		}
	}
	return out
}

func matchesToolKeywords(info *basetool.ToolInfo, tokens []string) bool {
	hay := strings.ToLower(info.Name + "\n" + info.Description + "\n" + info.WhenToUse)
	for _, token := range tokens {
		if !strings.Contains(hay, token) {
			return false
		}
	}
	return len(tokens) > 0
}

// toolSearchEntryFromInfo flattens a ToolInfo into the response shape.
// Defensive on nil Parameters (turns into "{}") so the LLM always sees
// a valid JSON value at the .parameters position.
func toolSearchEntryFromInfo(info *basetool.ToolInfo) toolSearchEntry {
	params := info.Parameters
	if len(params) == 0 {
		params = json.RawMessage(`{}`)
	}
	return toolSearchEntry{
		Name:        info.Name,
		Description: info.Description,
		WhenToUse:   info.WhenToUse,
		Class:       info.Class,
		Parameters:  params,
	}
}
