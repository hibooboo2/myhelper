package main

import (
	"context"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpServer = mcp.Server

const askDBToolName = "ask_db"

type startArgs struct {
	Query string `json:"query" jsonschema:"one SQL SELECT query to validate, copy to the clipboard, and ask the human about"`
}

func newMCPServer(ask *asker) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "myhelper",
		Version: "1.0.0",
	}, nil)

	mcp.AddTool(server, &mcp.Tool{
		Name: askDBToolName,
		Description: "Ask a human what the result of one SQL SELECT query is. " +
			"Validates and formats the query with `cockroach sqlfmt` (or Docker), copies it to the " +
			"human's clipboard, opens a desktop entry dialog, and returns the text the " +
			"human enters. The query is never executed. Only SELECT (or WITH ... SELECT) " +
			"statements are accepted. Calls are serialized because they share one clipboard.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args startArgs) (*mcp.CallToolResult, any, error) {
		response, err := ask.ask(ctx, args.Query)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: response},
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
