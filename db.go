package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lib/pq"
)

type queryResult struct {
	Connection string   `json:"connection"`
	Columns    []string `json:"columns"`
	Rows       [][]any  `json:"rows"`
	RowCount   int      `json:"row_count"`
	Truncated  bool     `json:"truncated"`
}

type dbExecutor struct {
	config  *Config
	dialers map[string]*sshDialer
	baseCtx context.Context
	queryFn queryFunc
}

type queryFunc func(ctx context.Context, connName string, conn ConnectionConfig, maxRows int, dial func(context.Context, string, string) (net.Conn, error), query string) (*queryResult, error)

func newDBExecutor(cfg *Config) (*dbExecutor, error) {
	e := &dbExecutor{
		config:  cfg,
		dialers: make(map[string]*sshDialer),
		baseCtx: context.Background(),
		queryFn: queryPostgres,
	}
	for _, name := range cfg.ConnectionNames() {
		conn := cfg.Connections[name]
		if conn.SSH == nil {
			continue
		}
		dialer, err := newSSHDialer(name, conn.SSH)
		if err != nil {
			return nil, err
		}
		e.dialers[name] = dialer
	}
	return e, nil
}

func (e *dbExecutor) ask(ctx context.Context, query, connection string) (*queryResult, error) {
	ctx, cancel := linkedContext(ctx, e.baseCtx)
	defer cancel()
	if e.config.queryTimeout > 0 {
		var cancelTimeout context.CancelFunc
		ctx, cancelTimeout = context.WithTimeout(ctx, e.config.queryTimeout)
		defer cancelTimeout()
	}

	connName := strings.TrimSpace(connection)
	if connName == "" {
		connName = e.config.DefaultConnection
	}
	conn, ok := e.config.Connections[connName]
	if !ok {
		return nil, fmt.Errorf("connection %q is not configured; available connections: %s", connName, strings.Join(e.config.ConnectionNames(), ", "))
	}

	wrapped, err := prepareSelectQuery(query, e.config.maxRows)
	if err != nil {
		return nil, err
	}

	dial := e.dialerFor(connName)
	result, err := e.queryFn(ctx, connName, conn, e.config.maxRows, dial, wrapped)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("database query timed out after %s", e.config.queryTimeout)
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		return nil, err
	}
	result.Connection = connName
	return result, nil
}

func (e *dbExecutor) dialerFor(connection string) func(context.Context, string, string) (net.Conn, error) {
	if d := e.dialers[connection]; d != nil {
		return d.DialContext
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, address)
	}
}

func linkedContext(primary, secondary context.Context) (context.Context, context.CancelFunc) {
	if secondary == nil {
		return context.WithCancel(primary)
	}
	ctx, cancel := context.WithCancel(primary)
	if secondary.Err() != nil {
		cancel()
		return ctx, func() {}
	}
	stop := context.AfterFunc(secondary, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// prepareSelectQuery returns a read-only subquery that keeps the original
// query and limits the result set. Wrapping a query in a subquery also makes
// the database reject data-changing statements, including WITH ... DELETE.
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

	switch firstSQLKeyword(trimmed) {
	case "SELECT", "WITH":
	default:
		return "", errors.New("only SELECT (or WITH ... SELECT) statements are allowed")
	}
	if maxRows <= 0 {
		maxRows = defaultMaxRows
	}
	return fmt.Sprintf("SELECT * FROM (\n%s\n) AS __ask_db_subquery LIMIT %d", trimmed, maxRows+1), nil
}

func firstSQLKeyword(query string) string {
	i := 0
	for i < len(query) {
		r := rune(query[i])
		if unicode.IsSpace(r) || r == '(' {
			i++
			continue
		}
		if strings.HasPrefix(query[i:], "--") {
			if nl := strings.IndexByte(query[i:], '\n'); nl >= 0 {
				i += nl + 1
				continue
			}
			return ""
		}
		if strings.HasPrefix(query[i:], "/*") {
			if end := strings.Index(query[i+2:], "*/"); end >= 0 {
				i += end + 4
				continue
			}
			return ""
		}
		break
	}
	start := i
	for i < len(query) {
		r := rune(query[i])
		if !unicode.IsLetter(r) {
			break
		}
		i++
	}
	return strings.ToUpper(query[start:i])
}

func queryPostgres(ctx context.Context, connName string, conn ConnectionConfig, maxRows int, dial func(context.Context, string, string) (net.Conn, error), query string) (*queryResult, error) {
	dsn := postgresDSN(conn)
	connector, err := pq.NewConnector(dsn)
	if err != nil {
		return nil, fmt.Errorf("connection %s: configure PostgreSQL client: %w", connName, err)
	}

	sessionDial := newSessionDialer(dial)
	connector.Dialer(sessionDial)
	stopOnCancel := context.AfterFunc(ctx, sessionDial.closeAll)
	defer stopOnCancel()
	defer sessionDial.closeAll()

	db := sql.OpenDB(connector)
	defer db.Close()
	db.SetMaxOpenConns(1)

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("connection %s: %w", connName, err)
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("connection %s: read columns: %w", connName, err)
	}
	result := &queryResult{
		Columns: columns,
		Rows:    make([][]any, 0),
	}

	values := make([]any, len(columns))
	ptrs := make([]any, len(columns))
	for i := range values {
		ptrs[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("connection %s: read row: %w", connName, err)
		}
		row := make([]any, len(values))
		for i, value := range values {
			row[i] = jsonValue(value)
		}
		result.Rows = append(result.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("connection %s: %w", connName, err)
	}
	if len(result.Rows) > maxRows {
		result.Rows = result.Rows[:maxRows]
		result.Truncated = true
	}
	result.RowCount = len(result.Rows)
	return result, nil
}

func postgresDSN(conn ConnectionConfig) string {
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(conn.User, conn.Password),
		Host:   net.JoinHostPort(conn.Host, strconv.Itoa(conn.Port)),
		Path:   "/" + conn.Database,
	}
	q := url.Values{}
	q.Set("sslmode", conn.SSLMode)
	q.Set("application_name", "myhelper")
	q.Set("connect_timeout", "10")
	for key, value := range conn.Params {
		if key != "" {
			q.Set(key, value)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func jsonValue(value any) any {
	switch v := value.(type) {
	case nil:
		return nil
	case []byte:
		return string(v)
	case time.Time:
		return v.Format(time.RFC3339Nano)
	default:
		return v
	}
}

type sessionDialer struct {
	base func(context.Context, string, string) (net.Conn, error)

	mu      sync.Mutex
	closing bool
	conns   map[*sessionConn]struct{}
}

type sessionConn struct {
	net.Conn
	dialer *sessionDialer
	once   sync.Once
	err    error
}

func newSessionDialer(base func(context.Context, string, string) (net.Conn, error)) *sessionDialer {
	return &sessionDialer{
		base:  base,
		conns: make(map[*sessionConn]struct{}),
	}
}

func (d *sessionDialer) Dial(network, address string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, address)
}

func (d *sessionDialer) DialTimeout(network, address string, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return d.DialContext(ctx, network, address)
}

func (d *sessionDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return nil, errors.New("database session is closed")
	}
	d.mu.Unlock()

	conn, err := d.base(ctx, network, address)
	if err != nil {
		return nil, err
	}
	tracked := &sessionConn{Conn: conn, dialer: d}

	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		_ = conn.Close()
		return nil, errors.New("database session is closed")
	}
	d.conns[tracked] = struct{}{}
	d.mu.Unlock()
	return tracked, nil
}

func (d *sessionDialer) closeAll() {
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return
	}
	d.closing = true
	conns := make([]*sessionConn, 0, len(d.conns))
	for conn := range d.conns {
		conns = append(conns, conn)
	}
	d.conns = nil
	d.mu.Unlock()

	for _, conn := range conns {
		_ = conn.Close()
	}
}

func (d *sessionDialer) remove(conn *sessionConn) {
	d.mu.Lock()
	if d.conns != nil {
		delete(d.conns, conn)
	}
	d.mu.Unlock()
}

func (c *sessionConn) Close() error {
	c.once.Do(func() {
		c.err = c.Conn.Close()
		c.dialer.remove(c)
	})
	return c.err
}
