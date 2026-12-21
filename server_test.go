package main

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPConnectByURLAndCallAskDB(t *testing.T) {
	run := func(_ context.Context, path string, _ []string, stdin string) (runResult, error) {
		switch path {
		case "/usr/bin/cockroach":
			if stdin == "bad" {
				return runResult{stderr: "only SELECT statements are allowed", exitCode: 6}, nil
			}
			formatted := strings.TrimSuffix(strings.ToUpper(strings.TrimSpace(stdin)), ";")
			return runResult{stdout: formatted + "\n"}, nil
		case "/usr/bin/zenity":
			return runResult{stdout: "42\n"}, nil
		default:
			return runResult{}, nil
		}
	}
	ask := &asker{
		slot:       make(chan struct{}, 1),
		sqlfmt:     sqlFormatter{path: "/usr/bin/cockroach", args: []string{"sqlfmt", "-"}},
		clipPath:   "",
		zenityPath: "/usr/bin/zenity",
		run:        run,
		warnf:      func(string, ...any) {},
	}
	ts := httptest.NewServer(newHTTPHandler(newMCPServer(ask)))
	defer ts.Close()

	for _, suffix := range []string{"", "/mcp"} {
		t.Run("path="+suffix, func(t *testing.T) {
			ctx := context.Background()
			client := mcp.NewClient(&mcp.Implementation{Name: "myhelper-test", Version: "1.0.0"}, nil)
			session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + suffix}, nil)
			if err != nil {
				t.Fatalf("Connect(%q): %v", ts.URL+suffix, err)
			}
			defer session.Close()

			listed, err := session.ListTools(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(listed.Tools) != 1 {
				t.Fatalf("got %d tools, want exactly 1", len(listed.Tools))
			}
			tool := listed.Tools[0]
			if tool.Name != askDBToolName {
				t.Fatalf("tool name = %q, want %q", tool.Name, askDBToolName)
			}
			if tool.Description == "" {
				t.Fatal("ask_db tool has no description")
			}
			if !strings.Contains(tool.Description, "SELECT") {
				t.Fatalf("ask_db tool description does not mention SELECT: %q", tool.Description)
			}

			result, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      askDBToolName,
				Arguments: map[string]any{"query": "select 42;"},
			})
			if err != nil {
				t.Fatalf("CallTool(ask_db): %v", err)
			}
			if result.IsError {
				t.Fatalf("CallTool(ask_db) returned tool error: %s", resultText(result))
			}
			if got, want := resultText(result), "42"; got != want {
				t.Fatalf("ask_db response = %q, want %q", got, want)
			}

			rejected, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      askDBToolName,
				Arguments: map[string]any{"query": "bad"},
			})
			if err != nil {
				t.Fatalf("CallTool(ask_db, bad): %v", err)
			}
			if !rejected.IsError {
				t.Fatalf("bad query succeeded: %s", resultText(rejected))
			}
			if got := resultText(rejected); !strings.Contains(got, "not valid SQL") || !strings.Contains(got, "only SELECT") {
				t.Fatalf("bad query error = %q, want invalid SQL error with formatter stderr", got)
			}

			missing, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      askDBToolName,
				Arguments: map[string]any{},
			})
			if err != nil {
				t.Fatalf("CallTool(ask_db, missing query): %v", err)
			}
			if !missing.IsError {
				t.Fatalf("missing query succeeded: %s", resultText(missing))
			}
		})
	}
}

func resultText(result *mcp.CallToolResult) string {
	var parts []string
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			parts = append(parts, text.Text)
		}
	}
	return strings.Join(parts, "\n")
}
