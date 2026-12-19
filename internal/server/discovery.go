package server

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/LeGambiArt/wtmcp/internal/profile"
)

const toolSearchBaseDescription = "Search for available tools by keyword. Returns tool " +
	"names, descriptions, and parameter schemas. Found tools can be " +
	"called directly by name."

// toolSearchDescription builds the tool_search description: the base text
// plus a category summary of the indexed tools keep accepts (nil keeps
// every tool). The summary is left out when no tool is accepted.
func toolSearchDescription(index *ToolIndex, keep func(ToolEntry) bool) string {
	summary := index.CategorySummaryFunc(keep)
	if summary == "" {
		return toolSearchBaseDescription
	}
	return toolSearchBaseDescription + "\n\nAvailable tool categories:\n" + summary
}

// registerToolSearch adds the tool_search meta-tool for discovering
// tools by keyword. Useful in both full and progressive modes.
//
// The registered description carries the unfiltered category summary.
// For a connection with a profile, newToolFilter replaces it with a
// summary of the tools that profile allows, so the catalog never names
// a tool the agent cannot call.
func registerToolSearch(srv *mcpserver.MCPServer, index *ToolIndex, excludeWrite bool) {
	description := toolSearchDescription(index, nil)

	tool := mcp.NewTool("tool_search",
		mcp.WithDescription(description),
		mcp.WithString("query",
			mcp.Required(),
			mcp.Description("Search keywords (matches tool names, "+
				"descriptions, params)"),
		),
		mcp.WithString("plugin_name",
			mcp.Description("Filter results to a specific plugin "+
				"(e.g., 'jira', 'confluence')"),
		),
		mcp.WithNumber("max_results",
			mcp.Description("Maximum results to return (default: "+
				"10, max: 50)"),
		),
	)
	readOnly := true
	tool.Annotations.ReadOnlyHint = &readOnly

	srv.AddTool(tool,
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			args := req.GetArguments()
			query, _ := args["query"].(string)
			pluginFilter, _ := args["plugin_name"].(string)
			limit := 0
			if mr, ok := args["max_results"].(float64); ok {
				limit = int(mr)
			}

			// Filter results by the connection's profile so an agent does
			// not discover tools it cannot call. tool_search itself is
			// exempt, but its *results* are still filtered. The filter
			// runs inside the search, before the limit is applied, so
			// denied tools cannot crowd allowed matches out of the result.
			var keep func(ToolEntry) bool
			if filter := profile.FilterFromContext(ctx); filter != nil {
				keep = func(r ToolEntry) bool {
					return filter.IsAllowed(r.Plugin, r.Name)
				}
			}
			results := index.SearchFunc(query, pluginFilter, limit, excludeWrite, keep)

			out := make([]searchResult, len(results))
			for i, r := range results {
				out[i] = r.toSearchResult()
			}

			data, err := json.Marshal(out)
			if err != nil {
				return nil, fmt.Errorf("marshal search results: %w", err)
			}
			return sanitizedTextResult(string(data)), nil
		},
	)
}
