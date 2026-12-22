package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func newTestMCPExecutor(t *testing.T) *dbExecutor {
	t.Helper()
	cfg := testDatabaseConfig(t)
	exec, err := newDBExecutor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	exec.queryFn = func(_ context.Context, connName string, _ ConnectionConfig, _ int, _ func(context.Context, string, string) (net.Conn, error), query string) (*queryResult, error) {
		if strings.Contains(query, "fail") {
			return nil, errors.New("database exploded")
		}
		value := int64(42)
		if connName == "other" {
			value = 7
		}
		return &queryResult{
			Columns:  []string{"value"},
			Rows:     [][]any{{value}},
			RowCount: 1,
		}, nil
	}
	return exec
}

func TestMCPConnectByURLAndCallAskDB(t *testing.T) {
	exec := newTestMCPExecutor(t)
	ts := httptest.NewServer(newHTTPHandler(newMCPServer(exec)))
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
			if !strings.Contains(tool.Description, "SSH") || !strings.Contains(tool.Description, `default connection is "lab"`) {
				t.Fatalf("unexpected tool description: %q", tool.Description)
			}

			result, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      askDBToolName,
				Arguments: map[string]any{"query": "select 42 as value"},
			})
			if err != nil {
				t.Fatalf("CallTool(ask_db): %v", err)
			}
			if result.IsError {
				t.Fatalf("CallTool(ask_db) returned tool error: %s", resultText(result))
			}
			var got queryResult
			if err := json.Unmarshal([]byte(resultText(result)), &got); err != nil {
				t.Fatalf("decode result JSON %q: %v", resultText(result), err)
			}
			if got.Connection != "lab" || got.RowCount != 1 || len(got.Rows) != 1 || got.Rows[0][0] != float64(42) {
				t.Fatalf("result = %#v", got)
			}

			explained, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      askDBToolName,
				Arguments: map[string]any{"query": "EXPLAIN ANALYZE SELECT 1"},
			})
			if err != nil {
				t.Fatalf("CallTool(ask_db, EXPLAIN ANALYZE): %v", err)
			}
			if explained.IsError {
				t.Fatalf("EXPLAIN ANALYZE returned tool error: %s", resultText(explained))
			}

			other, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      askDBToolName,
				Arguments: map[string]any{"query": "select 7 as value", "connection": "other"},
			})
			if err != nil {
				t.Fatalf("CallTool(ask_db, other): %v", err)
			}
			if other.IsError || !strings.Contains(resultText(other), `"connection": "other"`) || !strings.Contains(resultText(other), "7") {
				t.Fatalf("other connection result = %q", resultText(other))
			}

			rejected, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      askDBToolName,
				Arguments: map[string]any{"query": "delete from users"},
			})
			if err != nil {
				t.Fatalf("CallTool(ask_db, delete): %v", err)
			}
			if !rejected.IsError || !strings.Contains(resultText(rejected), "forbidden DELETE keyword") {
				t.Fatalf("DELETE result = %q, want forbidden DELETE error", resultText(rejected))
			}

			dbError, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      askDBToolName,
				Arguments: map[string]any{"query": "select fail"},
			})
			if err != nil {
				t.Fatalf("CallTool(ask_db, fail): %v", err)
			}
			if !dbError.IsError || !strings.Contains(resultText(dbError), "database exploded") {
				t.Fatalf("database error result = %q", resultText(dbError))
			}

			unknown, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      askDBToolName,
				Arguments: map[string]any{"query": "select 1", "connection": "missing"},
			})
			if err != nil {
				t.Fatalf("CallTool(ask_db, missing connection): %v", err)
			}
			if !unknown.IsError || !strings.Contains(resultText(unknown), "available connections: lab, other") {
				t.Fatalf("unknown connection result = %q", resultText(unknown))
			}

			missingQuery, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      askDBToolName,
				Arguments: map[string]any{},
			})
			if err != nil {
				t.Fatalf("CallTool(ask_db, missing query): %v", err)
			}
			if !missingQuery.IsError {
				t.Fatalf("missing query succeeded: %s", resultText(missingQuery))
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
