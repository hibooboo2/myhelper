# myhelper

A native Go MCP server with one tool, `ask_db`. The tool runs a read-only SQL
query against a configured PostgreSQL or CockroachDB database. When SSH hops
are configured, it connects through them before it opens the database
connection.

The server does not use bash or a shell. SSH, TLS, and the database protocol run
inside the Go process.

The server uses MCP Streamable HTTP. Clients only need a URL; there is no
stdio command or authentication.

## Run

```console
go build -o myhelper .
./myhelper
```

The server reads `~/.config/myhelper/config.json` by default. The file contains
database passwords, so keep it private:

```console
chmod 700 ~/.config/myhelper
chmod 600 ~/.config/myhelper/config.json
```

Default MCP URLs (both paths are equivalent):

- `http://127.0.0.1:8765/mcp`
- `http://127.0.0.1:8765/`

OpenCode remote MCP config:

```json
{
  "mcp": {
    "myhelper": {
      "type": "remote",
      "enabled": true,
      "url": "http://127.0.0.1:8765/mcp"
    }
  }
}
```

## Configuration

The config is JSON. Unknown fields are rejected so typos fail at startup.

```json
{
  "default_connection": "lab",
  "max_rows": 200,
  "query_timeout": "30s",
  "connections": {
    "lab": {
      "driver": "postgres",
      "host": "db.lab.example",
      "port": 5432,
      "database": "lab",
      "user": "lab_user",
      "password": "secret",
      "sslmode": "require",
      "ssh": {
        "hops": [
          {
            "host": "jump.example",
            "port": 22,
            "user": "jump_user",
            "key_path": "~/.ssh/id_ed25519"
          },
          {
            "host": "target.example",
            "port": 22,
            "user": "target_user",
            "key_path": "~/.ssh/id_ed25519"
          }
        ],
        "known_hosts_path": "~/.ssh/known_hosts",
        "timeout": "10s"
      }
    }
  }
}
```

`ssh.hops` is an ordered chain. The first hop is reached from this machine.
Each later hop is reached from the previous hop. The final hop opens a TCP
connection to `host:port` of the database. If `ssh` is omitted, the server
connects to the database directly.

### Top-level fields

| Field | Default | Meaning |
| --- | --- | --- |
| `default_connection` | only connection name | Connection used when the tool omits `connection`. Required when there is more than one connection. |
| `max_rows` | `200` | Maximum rows returned. More rows set `truncated` to true. |
| `query_timeout` | `30s` | Time limit for the SSH connection, database connection, and query. |
| `connections` | none | Named database connection objects. |

### Connection fields

| Field | Default | Meaning |
| --- | --- | --- |
| `driver` | `postgres` | `postgres`, `postgresql`, `cockroach`, or `cockroachdb`. |
| `host`, `port` | port `5432` | Database host and port. |
| `database`, `user` | required | Database name and login user. |
| `password` | empty | Database password. Use `password_env` to read it from an environment variable instead. |
| `password_env` | empty | Environment variable that holds the database password. |
| `sslmode` | `disable` | `disable`, `allow`, `prefer`, `require`, `verify-ca`, or `verify-full`. CockroachDB secure clusters usually need `require`. |
| `params` | empty | Extra PostgreSQL DSN parameters, such as `sslrootcert` or `sslcert`. |
| `ssh` | direct | SSH jump chain. |

### SSH fields

| Field | Default | Meaning |
| --- | --- | --- |
| `hops` | required for SSH | Ordered list of SSH hosts. Each hop needs `host` and `user`. `port` defaults to `22`. |
| `key_path` | `~/.ssh/id_ed25519` when no password is set | Private key for the hop. |
| `key_passphrase` / `key_passphrase_env` | empty | Passphrase for an encrypted private key. |
| `password` / `password_env` | empty | SSH password authentication when no key is used. |
| `known_hosts_path` | `~/.ssh/known_hosts` | Host key file used to verify each hop. |
| `host_key_algorithms` | Ed25519 first | Optional list of accepted SSH host key algorithms. |
| `insecure_ignore_host_key` | `false` | Skip host key checks. Set this only for a trusted network. |
| `timeout` | `10s` | TCP connect and SSH handshake time limit for each hop. |

## Tool: `ask_db`

Input:

```json
{
  "query": "select count(*) as incidents from public.incidents",
  "connection": "lab"
}
```

`connection` is optional and uses `default_connection` when omitted. The tool
returns JSON:

```json
{
  "connection": "lab",
  "columns": ["incidents"],
  "rows": [[123]],
  "row_count": 1,
  "truncated": false
}
```

The tool allows only these statement forms: `SELECT`, `WITH ... SELECT`, and
`EXPLAIN ANALYZE SELECT`. Leading comments and parentheses are accepted. A
trailing semicolon is removed. `EXPLAIN (ANALYZE, ...) SELECT ...` and
`EXPLAIN ANALYZE VERBOSE SELECT ...` are accepted. Plain `EXPLAIN` without
`ANALYZE` is rejected.

Before execution, the server tokenizes the SQL. It rejects the `UPDATE`,
`DELETE`, and `INSERT` keywords anywhere in the statement. Other leading
statement forms, such as `SHOW`, `CREATE`, `DROP`, `COPY`, `MERGE`, or
`TRUNCATE`, are rejected by the statement allowlist.

The keyword check ignores keywords inside comments, single-quoted strings,
dollar-quoted strings, and quoted identifiers. A semicolon outside those values
is rejected as multiple statements.

The server then wraps the query, or the query inside `EXPLAIN`, as:

```sql
SELECT * FROM (
<query>
) AS __ask_db_subquery LIMIT <max_rows + 1>
```

For example, `EXPLAIN ANALYZE SELECT 1` runs as `EXPLAIN ANALYZE SELECT * FROM
(\nSELECT 1\n) AS __ask_db_subquery LIMIT 201`. This gives a second layer of
protection against writes and bounds the result set. `EXPLAIN` rows use the same
JSON result format. The connection chain, database connection, and query all
stop when the timeout expires or the server receives a shutdown signal.

## Signals

The server exits with status 0 on `SIGINT` (Ctrl-C), `SIGTERM`, `SIGHUP`, and
`SIGQUIT`. On the first signal, it closes active SSH tunnels and database
connections and stops the HTTP server. A second signal exits immediately.

## Options

| Flag | Environment | Default |
| --- | --- | --- |
| `-addr` | `MYHELPER_ADDR` | `127.0.0.1:8765` |
| `-config` | `MYHELPER_CONFIG` | `~/.config/myhelper/config.json` |

The default listener is loopback-only. Binding to a LAN or public interface
with `-addr 0.0.0.0:8765` lets anyone who can reach it run queries on the
configured connections, so use access control at the network layer.

## Test

```console
go test ./...
```
