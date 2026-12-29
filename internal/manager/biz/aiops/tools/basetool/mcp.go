package basetool

import "context"

// MCPVisibility is attached by the registration refresher. Use the
// persisted ID, since the wire name may have been sanitized.
type MCPVisibility struct {
	ServerID uint64
	List     func(context.Context, uint64) (map[uint64]bool, error)
}

// FilterMCP resolves the Manager's registry once per turn or worker, before
// building the model schemas, capability digest and ToolSearch view.
// The execution path checks current policy again, including after approval.
func FilterMCP(ctx context.Context, bag []BaseTool, uid uint64) []BaseTool {
	var visible map[uint64]bool
	var loaded bool
	out := make([]BaseTool, 0, len(bag))
	for _, t := range bag {
		if t == nil {
			continue
		}
		info, err := t.Info(ctx)
		if err != nil || info == nil {
			continue
		}
		if acl := info.MCP; acl != nil {
			if !loaded {
				loaded = true
				if acl.List != nil {
					servers, err := acl.List(ctx, uid)
					if err == nil {
						visible = servers
					}
				}
			}
			if !visible[acl.ServerID] {
				continue
			}
		}
		out = append(out, t)
	}
	return out
}
