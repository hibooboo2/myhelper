package main

import (
	"errors"
	"fmt"
	"strings"
)

type sqlTokenKind uint8

const (
	sqlWord sqlTokenKind = iota
	sqlString
	sqlQuotedIdent
	sqlNumber
	sqlPunct
)

type sqlToken struct {
	kind  sqlTokenKind
	start int
	end   int
	text  string
	upper string
}

// Only these statement forms are allowed. All other leading statement
// keywords are rejected without a denylist.
var allowedStatementKeywords = map[string]struct{}{
	"EXPLAIN": {},
	"SELECT":  {},
	"WITH":    {},
}

// UPDATE, DELETE, and INSERT are also rejected anywhere outside comments,
// string literals, and quoted identifiers. The read-only subquery wrapper is a
// second layer of protection, but CockroachDB still permits FOR UPDATE inside a
// subquery, so the lexical check is necessary.
var forbiddenDMLKeywords = map[string]struct{}{
	"DELETE": {},
	"INSERT": {},
	"UPDATE": {},
}

// prepareSelectQuery validates a read-only query and returns SQL that runs it
// as a bounded subquery. It accepts SELECT, WITH ... SELECT, and EXPLAIN
// ANALYZE SELECT forms. UPDATE, DELETE, and INSERT are rejected anywhere in
// the statement.
func prepareSelectQuery(query string, maxRows int) (string, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return "", errors.New("no SQL query provided")
	}
	for strings.HasSuffix(trimmed, ";") {
		trimmed = strings.TrimSpace(strings.TrimSuffix(trimmed, ";"))
	}
	if trimmed == "" {
		return "", errors.New("no SQL query provided")
	}

	tokens, err := tokenizeSQL(trimmed)
	if err != nil {
		return "", err
	}
	if len(tokens) == 0 {
		return "", errors.New("no SQL query provided")
	}

	for _, token := range tokens {
		if token.kind != sqlWord {
			continue
		}
		if _, forbidden := forbiddenDMLKeywords[token.upper]; forbidden {
			return "", fmt.Errorf("query contains forbidden %s keyword", token.upper)
		}
	}
	for _, token := range tokens {
		if token.kind == sqlPunct && token.text == ";" {
			return "", errors.New("multiple SQL statements; exactly one is allowed")
		}
	}

	first := 0
	for first < len(tokens) && tokens[first].kind == sqlPunct && tokens[first].text == "(" {
		first++
	}
	if first >= len(tokens) {
		return "", errors.New("no SQL query provided")
	}
	if tokens[first].kind != sqlWord {
		return "", errors.New("only SELECT, WITH ... SELECT, or EXPLAIN ANALYZE SELECT statements are allowed")
	}
	if _, allowed := allowedStatementKeywords[tokens[first].upper]; !allowed {
		return "", errors.New("only SELECT, WITH ... SELECT, or EXPLAIN ANALYZE SELECT statements are allowed")
	}

	switch tokens[first].upper {
	case "SELECT", "WITH":
		return wrapSelectSubquery(trimmed, maxRows)
	case "EXPLAIN":
		if first != 0 {
			return "", errors.New("EXPLAIN cannot be wrapped in parentheses")
		}
		return prepareExplainQuery(trimmed, tokens, maxRows)
	default:
		panic("unreachable")
	}
}

func wrapSelectSubquery(query string, maxRows int) (string, error) {
	if strings.TrimSpace(query) == "" {
		return "", errors.New("no SQL query provided")
	}
	if maxRows <= 0 {
		maxRows = defaultMaxRows
	}
	return fmt.Sprintf("SELECT * FROM (\n%s\n) AS __ask_db_subquery LIMIT %d", query, maxRows+1), nil
}

func prepareExplainQuery(query string, tokens []sqlToken, maxRows int) (string, error) {
	i := 1
	header := "EXPLAIN"
	hasAnalyze := false

	if i < len(tokens) && tokens[i].kind == sqlPunct && tokens[i].text == "(" {
		openIndex := i
		depth := 0
		closeIndex := -1
		for ; i < len(tokens); i++ {
			if tokens[i].kind != sqlPunct {
				continue
			}
			switch tokens[i].text {
			case "(":
				depth++
			case ")":
				depth--
				if depth == 0 {
					closeIndex = i
					i++
					goto optionsDone
				}
			}
		}
	optionsDone:
		if closeIndex < 0 {
			return "", errors.New("unterminated EXPLAIN options")
		}
		if closeIndex == openIndex+1 {
			return "", errors.New("EXPLAIN options are empty")
		}
		for k := openIndex + 1; k < closeIndex; k++ {
			if tokens[k].kind == sqlWord && tokens[k].upper == "ANALYZE" {
				hasAnalyze = true
				break
			}
		}
		header = "EXPLAIN " + query[tokens[openIndex].start:tokens[closeIndex].end]
	} else {
		for i < len(tokens) && tokens[i].kind == sqlWord &&
			(tokens[i].upper == "ANALYZE" || tokens[i].upper == "VERBOSE") {
			if tokens[i].upper == "ANALYZE" {
				hasAnalyze = true
			}
			header += " " + tokens[i].upper
			i++
		}
	}
	if !hasAnalyze {
		return "", errors.New("EXPLAIN must use ANALYZE, for example: EXPLAIN ANALYZE SELECT ...")
	}

	keyword := i
	for keyword < len(tokens) && tokens[keyword].kind == sqlPunct && tokens[keyword].text == "(" {
		keyword++
	}
	if keyword >= len(tokens) || tokens[keyword].kind != sqlWord ||
		(tokens[keyword].upper != "SELECT" && tokens[keyword].upper != "WITH") {
		return "", errors.New("EXPLAIN must analyze one SELECT or WITH ... SELECT query")
	}

	inner := query[tokens[i].start:]
	wrapped, err := wrapSelectSubquery(inner, maxRows)
	if err != nil {
		return "", err
	}
	return header + " " + wrapped, nil
}

func tokenizeSQL(query string) ([]sqlToken, error) {
	var tokens []sqlToken
	for i := 0; i < len(query); {
		c := query[i]
		switch {
		case isSQLSpace(c):
			i++
		case c == '-' && i+1 < len(query) && query[i+1] == '-':
			i += 2
			for i < len(query) && query[i] != '\n' && query[i] != '\r' {
				i++
			}
		case c == '/' && i+1 < len(query) && query[i+1] == '*':
			start := i
			i += 2
			depth := 1
			for i < len(query) && depth > 0 {
				if i+1 < len(query) && query[i] == '/' && query[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if i+1 < len(query) && query[i] == '*' && query[i+1] == '/' {
					depth--
					i += 2
					continue
				}
				i++
			}
			if depth != 0 {
				return nil, fmt.Errorf("unterminated block comment at byte %d", start)
			}
		case c == '\'':
			end, err := scanSQLQuoted(query, i, '\'', false)
			if err != nil {
				return nil, fmt.Errorf("unterminated string literal at byte %d", i)
			}
			tokens = append(tokens, sqlToken{kind: sqlString, start: i, end: end, text: query[i:end]})
			i = end
		case (c == 'e' || c == 'E') && i+1 < len(query) && query[i+1] == '\'':
			end, err := scanSQLQuoted(query, i+1, '\'', true)
			if err != nil {
				return nil, fmt.Errorf("unterminated string literal at byte %d", i)
			}
			tokens = append(tokens, sqlToken{kind: sqlString, start: i, end: end, text: query[i:end]})
			i = end
		case c == '"' || c == '`':
			end, err := scanSQLQuoted(query, i, c, false)
			if err != nil {
				return nil, fmt.Errorf("unterminated quoted identifier at byte %d", i)
			}
			tokens = append(tokens, sqlToken{kind: sqlQuotedIdent, start: i, end: end, text: query[i:end]})
			i = end
		case c == '$':
			delim, ok := dollarQuoteDelimiter(query, i)
			if !ok {
				tokens = append(tokens, sqlToken{kind: sqlPunct, start: i, end: i + 1, text: "$"})
				i++
				continue
			}
			closeOffset := strings.Index(query[i+len(delim):], delim)
			if closeOffset < 0 {
				return nil, fmt.Errorf("unterminated dollar-quoted string at byte %d", i)
			}
			end := i + len(delim) + closeOffset + len(delim)
			tokens = append(tokens, sqlToken{kind: sqlString, start: i, end: end, text: query[i:end]})
			i = end
		case isSQLWordStart(c):
			start := i
			i++
			for i < len(query) && isSQLWordPart(query[i]) {
				i++
			}
			text := query[start:i]
			tokens = append(tokens, sqlToken{
				kind:  sqlWord,
				start: start,
				end:   i,
				text:  text,
				upper: strings.ToUpper(text),
			})
		case c >= '0' && c <= '9':
			start := i
			i++
			for i < len(query) && query[i] >= '0' && query[i] <= '9' {
				i++
			}
			if i+1 < len(query) && query[i] == '.' && query[i+1] >= '0' && query[i+1] <= '9' {
				i++
				for i < len(query) && query[i] >= '0' && query[i] <= '9' {
					i++
				}
			}
			if i < len(query) && (query[i] == 'e' || query[i] == 'E') {
				j := i + 1
				if j < len(query) && (query[j] == '+' || query[j] == '-') {
					j++
				}
				if j < len(query) && query[j] >= '0' && query[j] <= '9' {
					i = j + 1
					for i < len(query) && query[i] >= '0' && query[i] <= '9' {
						i++
					}
				}
			}
			tokens = append(tokens, sqlToken{kind: sqlNumber, start: start, end: i, text: query[start:i]})
		default:
			tokens = append(tokens, sqlToken{kind: sqlPunct, start: i, end: i + 1, text: string(c)})
			i++
		}
	}
	return tokens, nil
}

func scanSQLQuoted(query string, start int, quote byte, backslashEscapes bool) (int, error) {
	for i := start + 1; i < len(query); i++ {
		if backslashEscapes && query[i] == '\\' {
			i++
			continue
		}
		if query[i] == quote {
			if i+1 < len(query) && query[i+1] == quote {
				i++
				continue
			}
			return i + 1, nil
		}
	}
	return 0, errors.New("unterminated quoted value")
}

func dollarQuoteDelimiter(query string, i int) (string, bool) {
	if i >= len(query) || query[i] != '$' {
		return "", false
	}
	j := i + 1
	if j < len(query) && query[j] == '$' {
		return "$$", true
	}
	if j >= len(query) || !isSQLWordStart(query[j]) {
		return "", false
	}
	j++
	for j < len(query) && (isSQLWordPart(query[j]) || (query[j] >= '0' && query[j] <= '9')) && query[j] != '$' {
		j++
	}
	if j < len(query) && query[j] == '$' {
		return query[i : j+1], true
	}
	return "", false
}

func isSQLSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func isSQLWordStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}

func isSQLWordPart(c byte) bool {
	return isSQLWordStart(c) || (c >= '0' && c <= '9') || c == '$'
}
