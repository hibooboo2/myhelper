package main

import (
	"context"
	"errors"
	"net"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

func testDatabaseConfig(t *testing.T) *Config {
	t.Helper()
	cfg := &Config{
		DefaultConnection: "lab",
		MaxRows:           5,
		QueryTimeout:      "2s",
		Connections: map[string]ConnectionConfig{
			"lab": {
				Driver:   "postgres",
				Host:     "db.lab.test",
				Port:     5432,
				Database: "lab_db",
				User:     "lab_user",
				Password: "lab_password",
				SSLMode:  "require",
			},
			"other": {
				Driver:   "postgres",
				Host:     "db.other.test",
				Port:     5433,
				Database: "other_db",
				User:     "other_user",
				SSLMode:  "disable",
			},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestPrepareSelectQuery(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		maxRows int
		want    string
		wantErr string
	}{
		{
			name:    "select",
			query:   "select 1",
			maxRows: 5,
			want:    "SELECT * FROM (\nselect 1\n) AS __ask_db_subquery LIMIT 6",
		},
		{
			name:    "trailing semicolon",
			query:   "  select 1;  ",
			maxRows: 2,
			want:    "SELECT * FROM (\nselect 1\n) AS __ask_db_subquery LIMIT 3",
		},
		{
			name:    "parenthesized select",
			query:   "(select 1)",
			maxRows: 5,
			want:    "SELECT * FROM (\n(select 1)\n) AS __ask_db_subquery LIMIT 6",
		},
		{
			name:    "leading comment",
			query:   "-- comment\nselect 1",
			maxRows: 5,
			want:    "SELECT * FROM (\n-- comment\nselect 1\n) AS __ask_db_subquery LIMIT 6",
		},
		{
			name:    "block comment",
			query:   "/* comment */ WITH x AS (SELECT 1) SELECT * FROM x",
			maxRows: 5,
			want:    "SELECT * FROM (\n/* comment */ WITH x AS (SELECT 1) SELECT * FROM x\n) AS __ask_db_subquery LIMIT 6",
		},
		{
			name:    "default max rows",
			query:   "select 1",
			maxRows: 0,
			want:    "SELECT * FROM (\nselect 1\n) AS __ask_db_subquery LIMIT 201",
		},
		{name: "empty", query: " \n\t", wantErr: "no SQL query provided"},
		{name: "only semicolons", query: ";;", wantErr: "no SQL query provided"},
		{name: "delete", query: "delete from users", wantErr: "only SELECT"},
		{name: "insert", query: "insert into users values (1)", wantErr: "only SELECT"},
		{name: "show", query: "show tables", wantErr: "only SELECT"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := prepareSelectQuery(tc.query, tc.maxRows)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("prepareSelectQuery error = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("prepareSelectQuery =\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

func TestFirstSQLKeyword(t *testing.T) {
	tests := map[string]string{
		"select 1":                        "SELECT",
		"  ( (select 1) )":                "SELECT",
		"-- comment\nselect 1":            "SELECT",
		"/* one */ /* two */ WITH x":      "WITH",
		"/* unterminated":                 "",
		"-- only a comment":               "",
		"":                                "",
		"delete /* comment */ from users": "DELETE",
	}
	for query, want := range tests {
		if got := firstSQLKeyword(query); got != want {
			t.Errorf("firstSQLKeyword(%q) = %q, want %q", query, got, want)
		}
	}
}

func TestExecutorSelectsConnectionsAndWrapsQuery(t *testing.T) {
	cfg := testDatabaseConfig(t)
	exec, err := newDBExecutor(cfg)
	if err != nil {
		t.Fatal(err)
	}

	type call struct {
		connName string
		maxRows  int
		query    string
	}
	var calls []call
	exec.queryFn = func(_ context.Context, connName string, conn ConnectionConfig, maxRows int, _ func(context.Context, string, string) (net.Conn, error), query string) (*queryResult, error) {
		calls = append(calls, call{connName: connName, maxRows: maxRows, query: query})
		return &queryResult{Columns: []string{"value"}, Rows: [][]any{{int64(1)}}, RowCount: 1}, nil
	}

	result, err := exec.ask(context.Background(), "select 1", "")
	if err != nil {
		t.Fatal(err)
	}
	if result.Connection != "lab" {
		t.Fatalf("result connection = %q, want lab", result.Connection)
	}

	if _, err := exec.ask(context.Background(), "select 2", "other"); err != nil {
		t.Fatal(err)
	}

	wantCalls := []call{
		{connName: "lab", maxRows: 5, query: "SELECT * FROM (\nselect 1\n) AS __ask_db_subquery LIMIT 6"},
		{connName: "other", maxRows: 5, query: "SELECT * FROM (\nselect 2\n) AS __ask_db_subquery LIMIT 6"},
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("query calls = %#v, want %#v", calls, wantCalls)
	}

	if _, err := exec.ask(context.Background(), "select 1", "missing"); err == nil || !strings.Contains(err.Error(), "available connections: lab, other") {
		t.Fatalf("unknown connection error = %v, want available connection list", err)
	}

	calls = nil
	if _, err := exec.ask(context.Background(), "delete from users", ""); err == nil || !strings.Contains(err.Error(), "only SELECT") {
		t.Fatalf("DELETE error = %v, want SELECT-only error", err)
	}
	if len(calls) != 0 {
		t.Fatalf("query ran for rejected SQL: %#v", calls)
	}
}

func TestExecutorCancelsOnBaseContextAndTimeout(t *testing.T) {
	t.Run("base context cancellation", func(t *testing.T) {
		cfg := testDatabaseConfig(t)
		exec, err := newDBExecutor(cfg)
		if err != nil {
			t.Fatal(err)
		}
		baseCtx, cancelBase := context.WithCancel(context.Background())
		exec.baseCtx = baseCtx
		started := make(chan struct{})
		exec.queryFn = func(ctx context.Context, _ string, _ ConnectionConfig, _ int, _ func(context.Context, string, string) (net.Conn, error), _ string) (*queryResult, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		}

		done := make(chan error, 1)
		go func() {
			_, err := exec.ask(context.Background(), "select 1", "")
			done <- err
		}()
		<-started
		cancelBase()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("ask error = %v, want context.Canceled", err)
			}
		case <-time.After(time.Second):
			t.Fatal("ask did not stop after base context cancellation")
		}
	})

	t.Run("query timeout", func(t *testing.T) {
		cfg := testDatabaseConfig(t)
		cfg.queryTimeout = 40 * time.Millisecond
		exec, err := newDBExecutor(cfg)
		if err != nil {
			t.Fatal(err)
		}
		exec.queryFn = func(ctx context.Context, _ string, _ ConnectionConfig, _ int, _ func(context.Context, string, string) (net.Conn, error), _ string) (*queryResult, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}

		started := time.Now()
		_, err = exec.ask(context.Background(), "select 1", "")
		if err == nil || !strings.Contains(err.Error(), "timed out after 40ms") {
			t.Fatalf("ask error = %v, want timeout error", err)
		}
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("ask took %s, want under 1s", elapsed)
		}
	})
}

func TestPostgresDSN(t *testing.T) {
	conn := ConnectionConfig{
		Driver:   "postgres",
		Host:     "2001:db8::1",
		Port:     26257,
		Database: "my db",
		User:     "user@name",
		Password: "p@ss:word/?",
		SSLMode:  "verify-full",
		Params: map[string]string{
			"application_name": "override",
			"sslrootcert":      "/path/root.crt",
		},
	}
	dsn := postgresDSN(conn)
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse DSN: %v", err)
	}
	if u.Scheme != "postgres" || u.Host != "[2001:db8::1]:26257" || u.Path != "/my db" {
		t.Fatalf("DSN URL = %q", dsn)
	}
	if u.User.Username() != "user@name" {
		t.Fatalf("DSN user = %q", u.User.Username())
	}
	if password, _ := u.User.Password(); password != "p@ss:word/?" {
		t.Fatalf("DSN password was not preserved")
	}
	q := u.Query()
	if q.Get("sslmode") != "verify-full" || q.Get("connect_timeout") != "10" || q.Get("sslrootcert") != "/path/root.crt" {
		t.Fatalf("DSN query = %#v", q)
	}
	if q.Get("application_name") != "override" {
		t.Fatalf("application_name = %q, want params override", q.Get("application_name"))
	}
}

func TestJSONValue(t *testing.T) {
	now := time.Date(2026, 12, 22, 9, 0, 0, 123456789, time.UTC)
	tests := []struct {
		in   any
		want any
	}{
		{nil, nil},
		{[]byte("hello"), "hello"},
		{now, "2026-12-22T09:00:00.123456789Z"},
		{int64(42), int64(42)},
		{true, true},
		{"text", "text"},
	}
	for _, tc := range tests {
		if got := jsonValue(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("jsonValue(%#v) = %#v, want %#v", tc.in, got, tc.want)
		}
	}
}

func TestSessionDialerTracksAndClosesConnections(t *testing.T) {
	var serverEnds []net.Conn
	dial := newSessionDialer(func(_ context.Context, network, address string) (net.Conn, error) {
		client, server := net.Pipe()
		serverEnds = append(serverEnds, server)
		return client, nil
	})
	c1, err := dial.DialContext(context.Background(), "tcp", "db:5432")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := dial.DialContext(context.Background(), "tcp", "db:5432")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, conn := range serverEnds {
			_ = conn.Close()
		}
	}()

	dial.closeAll()
	if _, err := c1.Write([]byte("x")); err == nil {
		t.Fatal("closed connection accepted a write")
	}
	if _, err := c2.Write([]byte("x")); err == nil {
		t.Fatal("second closed connection accepted a write")
	}
	if _, err := dial.DialContext(context.Background(), "tcp", "db:5432"); err == nil {
		t.Fatal("closing dialer accepted a new connection")
	}
}

func TestSessionDialerCancelDuringDial(t *testing.T) {
	release := make(chan struct{})
	dial := newSessionDialer(func(_ context.Context, network, address string) (net.Conn, error) {
		<-release
		client, server := net.Pipe()
		t.Cleanup(func() { _ = server.Close() })
		return client, nil
	})
	result := make(chan net.Conn, 1)
	go func() {
		conn, _ := dial.DialContext(context.Background(), "tcp", "db:5432")
		result <- conn
	}()
	time.Sleep(20 * time.Millisecond)
	dial.closeAll()
	close(release)
	if conn := <-result; conn != nil {
		_ = conn.Close()
		t.Fatal("dial completed after closeAll")
	}
}
