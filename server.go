package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const askDBToolName = "ask_db"

type askDBArgs struct {
	Query      string `json:"query" jsonschema:"one read-only SQL query using SELECT, WITH, or EXPLAIN ANALYZE"`
	Connection string `json:"connection,omitempty" jsonschema:"optional configured connection name; the server default is used when omitted"`
}

func newMCPServer(exec *dbExecutor) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "myhelper",
		Version: "1.0.0",
	}, nil)

	description := fmt.Sprintf(
		"Run one read-only SQL query against a configured PostgreSQL or CockroachDB database "+
			"and return the columns and rows as JSON. Accepts SELECT, WITH ... SELECT, and "+
			"EXPLAIN ANALYZE SELECT forms. The server connects through the configured SSH "+
			"jump hosts when present. Other statement forms are rejected. UPDATE, DELETE, "+
			"and INSERT are rejected anywhere in the query, except inside comments, string "+
			"literals, and quoted identifiers. The accepted query is also wrapped as a "+
			"read-only subquery, and multiple statements are rejected. The default connection is %q. "+
			"Configured connections: %s.",
		exec.config.DefaultConnection,
		strings.Join(exec.config.ConnectionNames(), ", "),
	)

	mcp.AddTool(server, &mcp.Tool{
		Name:        askDBToolName,
		Description: description,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args askDBArgs) (*mcp.CallToolResult, any, error) {
		result, err := exec.ask(ctx, args.Query, args.Connection)
		if err != nil {
			return nil, nil, err
		}
		data, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			return nil, nil, fmt.Errorf("encode query result: %w", err)
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: string(data)},
			},
		}, nil, nil
	})

	return server
}

func newHTTPHandler(server *mcp.Server) http.Handler {
	handler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{
			Stateless:    true,
			JSONResponse: true,
		},
	)

	// Catch-all lets clients use either the root URL or a conventional /mcp path.
	mux := http.NewServeMux()
	mux.Handle("/", handler)
	return mux
}
