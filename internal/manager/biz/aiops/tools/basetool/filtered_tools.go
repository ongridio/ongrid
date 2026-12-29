// filtered_tools.go implements ctx-propagation of the persona-whitelist-
// filtered tool view. ToolSearch reads from ctx so it only returns tools
// the current persona (coordinator or worker) is allowed to see, without
// shared mutable state on the ToolBag that would race across concurrent
// workers.
package basetool

import "context"

type filteredToolsCtxKeyT struct{}

var filteredToolsCtxKey = filteredToolsCtxKeyT{}

// WithFilteredTools returns ctx augmented with the persona-filtered tool
// slice. The runtime calls this before graph.Invoke so ToolSearch (which
// runs inside the graph) can scope its search to only whitelist-surviving
// tools. An empty view explicitly denies all tools, including inherited ones.
func WithFilteredTools(ctx context.Context, tools []BaseTool) context.Context {
	if tools == nil {
		tools = []BaseTool{}
	}
	return context.WithValue(ctx, filteredToolsCtxKey, tools)
}

// FilteredToolsFromContext returns the authorized view for this turn.
// A missing view grants no search access.
func FilteredToolsFromContext(ctx context.Context) []BaseTool {
	v, _ := ctx.Value(filteredToolsCtxKey).([]BaseTool)
	return v
}

// FullInfo preserves the schema of the bound tool version through per-turn
// wrappers. Tools without a separate snapshot carry their own execution schema.
func FullInfo(ctx context.Context, tool BaseTool) (*ToolInfo, error) {
	read := tool.Info
	if snapshot, ok := tool.(interface {
		FullInfo(context.Context) (*ToolInfo, error)
	}); ok {
		read = snapshot.FullInfo
	}
	info, err := read(ctx)
	if err != nil || info == nil || len(info.ExecutionParameters) == 0 {
		return info, err
	}
	full := *info
	full.Parameters = info.ExecutionParameters
	full.ExecutionParameters = nil
	return &full, nil
}
