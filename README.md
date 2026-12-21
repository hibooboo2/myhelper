# myhelper

A native Go MCP server that exposes one tool, `ask_db`, with the same workflow
as `ask.sh`.

The server does not use bash or a shell. It starts `cockroach`, `docker`,
`clip.exe`, and `zenity` directly as subprocesses with fixed arguments.

The server uses MCP Streamable HTTP. Clients only need a URL; there is no
stdio command or authentication.

## Run

```console
go build -o myhelper .
./myhelper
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

Start the server in the same desktop session as the human who should see the
dialog. It inherits `DISPLAY`, `WAYLAND_DISPLAY`, and `PATH`, so `zenity`,
`clip.exe`, and `cockroach` (or `docker`) must be reachable from that
environment.

## Tool: `ask_db`

Input:

```json
{"query": "select count(*) from dispatches;"}
```

The server then does this without a shell:

1. Runs `cockroach sqlfmt -` directly with the query on stdin. If `cockroach`
   is not in `PATH`, it runs `docker run --rm -i <image> sqlfmt -` instead.
2. Rejects empty input, invalid SQL, multiple statements, and anything that is
   not a single `SELECT` (or `WITH ... SELECT`). A `WITH` statement gets a
   second parse as a subquery to make sure it ends in `SELECT`.
3. Copies the formatted query to the clipboard with `clip.exe`. A clipboard
   failure is logged and does not stop the request.
4. Runs `zenity --entry` with the formatted query in the dialog text and returns
   what the human types.

The query is never executed. Calls are serialized so concurrent tool calls
cannot overwrite each other's clipboard content. A cancelled dialog, missing
Zenity, or invalid SQL becomes an MCP tool error.

## Environment and options

| Flag | Environment | Default |
| --- | --- | --- |
| `-addr` | `MYHELPER_ADDR` | `127.0.0.1:8765` |
| | `COCKROACH_IMAGE` | `cockroachdb/cockroach:latest` |
| | `CLIP` | `clip.exe` from `PATH`, then `/mnt/c/Windows/System32/clip.exe` |

The server fails at startup when neither `cockroach` nor `docker` is in `PATH`.

The default listener is loopback-only. Binding to a LAN or public interface
with `-addr 0.0.0.0:8765` lets anyone who can reach it trigger desktop dialogs,
so only do that on a trusted network or behind your own access control.

## Test

```console
go test ./...
```
