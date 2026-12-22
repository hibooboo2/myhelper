package main

import (
	"strings"
	"testing"
)

func TestPrepareSelectQueryRejectsWriteKeywordsAnywhere(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		keyword string
	}{
		{
			name:    "delete statement",
			query:   "DELETE FROM incidents",
			keyword: "DELETE",
		},
		{
			name:    "update statement",
			query:   "UPDATE incidents SET title = 'x'",
			keyword: "UPDATE",
		},
		{
			name:    "insert statement",
			query:   "INSERT INTO incidents (title) VALUES ('x')",
			keyword: "INSERT",
		},
		{
			name:    "lowercase delete in WITH",
			query:   "with x as (delete from incidents returning *) select * from x",
			keyword: "DELETE",
		},
		{
			name:    "update in WITH",
			query:   "WITH x AS (UPDATE incidents SET title = 'x' RETURNING *) SELECT * FROM x",
			keyword: "UPDATE",
		},
		{
			name:    "insert in WITH",
			query:   "WITH x AS (INSERT INTO incidents (title) VALUES ('x') RETURNING *) SELECT * FROM x",
			keyword: "INSERT",
		},
		{
			name:    "update in EXPLAIN ANALYZE",
			query:   "EXPLAIN ANALYZE UPDATE incidents SET title = 'x'",
			keyword: "UPDATE",
		},
		{
			name:    "delete in EXPLAIN ANALYZE",
			query:   "EXPLAIN ANALYZE DELETE FROM incidents",
			keyword: "DELETE",
		},
		{
			name:    "insert in EXPLAIN ANALYZE",
			query:   "EXPLAIN ANALYZE INSERT INTO incidents (title) VALUES ('x')",
			keyword: "INSERT",
		},
		{
			name:    "delete after SELECT",
			query:   "SELECT 1; DELETE FROM incidents",
			keyword: "DELETE",
		},
		{
			name:    "update after block comment",
			query:   "/* comment */ UPDATE incidents SET title = 'x'",
			keyword: "UPDATE",
		},
		{
			name:    "update after line comment",
			query:   "-- comment\nUPDATE incidents SET title = 'x'",
			keyword: "UPDATE",
		},
		{
			name:    "FOR UPDATE clause",
			query:   "SELECT * FROM incidents FOR UPDATE",
			keyword: "UPDATE",
		},
		{
			name:    "ON CONFLICT DO UPDATE",
			query:   "INSERT INTO incidents (id) VALUES (1) ON CONFLICT DO UPDATE SET id = 1",
			keyword: "INSERT",
		},
		{
			name:    "UPDATE in EXPLAIN options and query",
			query:   "EXPLAIN (ANALYZE) WITH x AS (UPDATE incidents SET title = 'x' RETURNING *) SELECT * FROM x",
			keyword: "UPDATE",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := prepareSelectQuery(tc.query, 5)
			if err == nil || !strings.Contains(err.Error(), "forbidden "+tc.keyword+" keyword") {
				t.Fatalf("prepareSelectQuery error = %v, want forbidden %s keyword", err, tc.keyword)
			}
		})
	}
}

func TestPrepareSelectQueryIgnoresKeywordsInLiteralsCommentsAndIdentifiers(t *testing.T) {
	tests := []struct {
		name  string
		query string
	}{
		{"single quoted string", "SELECT 'DELETE UPDATE INSERT' AS words"},
		{"doubled quote in string", "SELECT 'it''s DELETE UPDATE INSERT' AS words"},
		{"escape string", `SELECT E'it\'s DELETE UPDATE INSERT' AS words`},
		{"dollar quoted string", "SELECT $$DELETE UPDATE INSERT$$ AS words"},
		{"tagged dollar quoted string", "SELECT $tag$DELETE UPDATE INSERT$tag$ AS words"},
		{"semicolon in string", "SELECT ';' AS semicolon"},
		{"quoted identifier", `SELECT 1 AS "delete", 2 AS "update", 3 AS "insert"`},
		{"line comment", "-- DELETE UPDATE INSERT\nSELECT 1"},
		{"block comment", "SELECT 1 /* DELETE UPDATE INSERT */"},
		{"nested block comment", "SELECT 1 /* outer /* DELETE */ UPDATE INSERT */"},
		{"identifier suffixes", "SELECT deleted_at, updated_at, inserted_at FROM events"},
		{"comment with semicolon", "SELECT 1 -- ; DELETE UPDATE INSERT\n"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := prepareSelectQuery(tc.query, 5); err != nil {
				t.Fatalf("prepareSelectQuery(%q) error = %v, want valid query", tc.query, err)
			}
		})
	}
}

func TestPrepareSelectQueryAllowsOnlyOneStatement(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		wantErr string
	}{
		{"two selects", "SELECT 1; SELECT 2", "multiple SQL statements"},
		{"semicolon before comment", "SELECT 1; -- trailing comment", "multiple SQL statements"},
		{"semicolon after comment", "SELECT 1 /* comment */;", ""},
		{"multiple trailing semicolons", "SELECT 1;;;", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := prepareSelectQuery(tc.query, 5)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("prepareSelectQuery error = %v, want success", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("prepareSelectQuery error = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestPrepareSelectQueryAllowsExplainAnalyze(t *testing.T) {
	tests := []struct {
		name  string
		query string
		want  string
	}{
		{
			name:  "explain analyze",
			query: "EXPLAIN ANALYZE SELECT 1",
			want:  "EXPLAIN ANALYZE SELECT * FROM (\nSELECT 1\n) AS __ask_db_subquery LIMIT 6",
		},
		{
			name:  "lowercase",
			query: "explain analyze select 1",
			want:  "EXPLAIN ANALYZE SELECT * FROM (\nselect 1\n) AS __ask_db_subquery LIMIT 6",
		},
		{
			name:  "explain analyze verbose",
			query: "EXPLAIN ANALYZE VERBOSE SELECT 1",
			want:  "EXPLAIN ANALYZE VERBOSE SELECT * FROM (\nSELECT 1\n) AS __ask_db_subquery LIMIT 6",
		},
		{
			name:  "explain options",
			query: "EXPLAIN (ANALYZE, DISTSQL) SELECT 1",
			want:  "EXPLAIN (ANALYZE, DISTSQL) SELECT * FROM (\nSELECT 1\n) AS __ask_db_subquery LIMIT 6",
		},
		{
			name:  "explain analyze WITH",
			query: "EXPLAIN ANALYZE WITH x AS (SELECT 1) SELECT * FROM x",
			want:  "EXPLAIN ANALYZE SELECT * FROM (\nWITH x AS (SELECT 1) SELECT * FROM x\n) AS __ask_db_subquery LIMIT 6",
		},
		{
			name:  "explain analyze parenthesized query",
			query: "EXPLAIN ANALYZE (SELECT 1)",
			want:  "EXPLAIN ANALYZE SELECT * FROM (\n(SELECT 1)\n) AS __ask_db_subquery LIMIT 6",
		},
		{
			name:  "explain analyze string with keywords",
			query: "EXPLAIN ANALYZE SELECT 'DELETE UPDATE INSERT' AS words",
			want:  "EXPLAIN ANALYZE SELECT * FROM (\nSELECT 'DELETE UPDATE INSERT' AS words\n) AS __ask_db_subquery LIMIT 6",
		},
		{
			name:  "leading comment",
			query: "-- plan\nEXPLAIN ANALYZE SELECT 1",
			want:  "EXPLAIN ANALYZE SELECT * FROM (\nSELECT 1\n) AS __ask_db_subquery LIMIT 6",
		},
		{
			name:  "trailing semicolon",
			query: "EXPLAIN ANALYZE SELECT 1;",
			want:  "EXPLAIN ANALYZE SELECT * FROM (\nSELECT 1\n) AS __ask_db_subquery LIMIT 6",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := prepareSelectQuery(tc.query, 5)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("prepareSelectQuery =\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

func TestPrepareSelectQueryRejectsBadExplain(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		wantErr string
	}{
		{"missing query", "EXPLAIN ANALYZE", "EXPLAIN must analyze"},
		{"show", "EXPLAIN ANALYZE SHOW TABLES", "EXPLAIN must analyze"},
		{"unterminated options", "EXPLAIN (ANALYZE SELECT 1", "unterminated EXPLAIN options"},
		{"empty options", "EXPLAIN () SELECT 1", "EXPLAIN options are empty"},
		{"parenthesized explain", "(EXPLAIN ANALYZE SELECT 1)", "EXPLAIN cannot be wrapped in parentheses"},
		{"explain update", "EXPLAIN UPDATE incidents SET title = 'x'", "forbidden UPDATE keyword"},
		{"explain delete", "EXPLAIN DELETE FROM incidents", "forbidden DELETE keyword"},
		{"explain insert", "EXPLAIN INSERT INTO incidents (title) VALUES ('x')", "forbidden INSERT keyword"},
		{"explain multiple", "EXPLAIN ANALYZE SELECT 1; SELECT 2", "multiple SQL statements"},
		{"explain with delete", "EXPLAIN ANALYZE WITH x AS (DELETE FROM incidents RETURNING *) SELECT * FROM x", "forbidden DELETE keyword"},
		{"explain without analyze", "EXPLAIN SELECT 1", "EXPLAIN must use ANALYZE"},
		{"explain verbose without analyze", "EXPLAIN VERBOSE SELECT 1", "EXPLAIN must use ANALYZE"},
		{"explain options without analyze", "EXPLAIN (DISTSQL) SELECT 1", "EXPLAIN must use ANALYZE"},
		{"unknown shorthand option", "EXPLAIN DISTSQL SELECT 1", "EXPLAIN must use ANALYZE"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := prepareSelectQuery(tc.query, 5)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("prepareSelectQuery error = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestPrepareSelectQueryAllowsOnlyKnownStatementForms(t *testing.T) {
	tests := []struct {
		name  string
		query string
	}{
		{"merge", "MERGE INTO incidents USING source ON incidents.id = source.id WHEN NOT MATCHED THEN DO NOTHING"},
		{"truncate", "TRUNCATE incidents"},
		{"create", "CREATE TABLE incidents (id INT)"},
		{"alter", "ALTER TABLE incidents ADD COLUMN title STRING"},
		{"drop", "DROP TABLE incidents"},
		{"grant", "GRANT SELECT ON incidents TO someone"},
		{"revoke", "REVOKE SELECT ON incidents FROM someone"},
		{"copy", "COPY incidents TO STDOUT"},
		{"vacuum", "VACUUM incidents"},
		{"reindex", "REINDEX TABLE incidents"},
		{"upsert", "UPSERT INTO incidents (id) VALUES (1)"},
		{"show", "SHOW TABLES"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := prepareSelectQuery(tc.query, 5)
			if err == nil || !strings.Contains(err.Error(), "only SELECT, WITH ... SELECT, or EXPLAIN ANALYZE SELECT") {
				t.Fatalf("prepareSelectQuery error = %v, want statement allowlist error", err)
			}
		})
	}
}

func TestTokenizeSQLRejectsUnterminatedValues(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		wantErr string
	}{
		{"string", "SELECT 'unterminated", "unterminated string literal"},
		{"escape string", "SELECT E'unterminated", "unterminated string literal"},
		{"quoted identifier", `SELECT "unterminated`, "unterminated quoted identifier"},
		{"block comment", "SELECT /* unterminated", "unterminated block comment"},
		{"nested block comment", "SELECT /* outer /* inner */", "unterminated block comment"},
		{"dollar string", "SELECT $$unterminated", "unterminated dollar-quoted string"},
		{"tagged dollar string", "SELECT $tag$unterminated$other$", "unterminated dollar-quoted string"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tokenizeSQL(tc.query); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("tokenizeSQL error = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}
