package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordedCall struct {
	path  string
	args  []string
	stdin string
}

func makeExecutable(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("placeholder executable\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func testAsker(t *testing.T, run runFunc, warnf func(string, ...any)) *asker {
	t.Helper()
	if warnf == nil {
		warnf = func(string, ...any) {}
	}
	return &asker{
		slot:       make(chan struct{}, 1),
		sqlfmt:     sqlFormatter{path: "/usr/bin/cockroach", args: []string{"sqlfmt", "-"}},
		clipPath:   makeExecutable(t, "clip.exe"),
		zenityPath: "/usr/bin/zenity",
		run:        run,
		warnf:      warnf,
	}
}

func TestAskWorkflow(t *testing.T) {
	var calls []recordedCall
	run := func(_ context.Context, path string, args []string, stdin string) (runResult, error) {
		calls = append(calls, recordedCall{path: path, args: append([]string(nil), args...), stdin: stdin})
		switch path {
		case "/usr/bin/cockroach":
			return runResult{stdout: "SELECT 1\n"}, nil
		case "/usr/bin/zenity":
			return runResult{stdout: "42\n"}, nil
		default:
			return runResult{}, nil
		}
	}
	a := testAsker(t, run, nil)

	got, err := a.ask(context.Background(), "select 1;")
	if err != nil {
		t.Fatal(err)
	}
	if got != "42" {
		t.Fatalf("ask() = %q, want %q", got, "42")
	}

	if len(calls) != 3 {
		t.Fatalf("got %d external calls, want 3: %#v", len(calls), calls)
	}
	want := []recordedCall{
		{
			path:  "/usr/bin/cockroach",
			args:  []string{"sqlfmt", "-"},
			stdin: "select 1;",
		},
		{
			path:  a.clipPath,
			args:  nil,
			stdin: "SELECT 1",
		},
		{
			path: "/usr/bin/zenity",
			args: []string{
				"--entry",
				"--title=What is the result of this: ",
				"--text=SELECT 1",
			},
			stdin: "",
		},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls:\n got: %#v\nwant: %#v", calls, want)
	}
}

func TestAskRejectsBadQueriesBeforeClipboard(t *testing.T) {
	tests := []struct {
		name       string
		query      string
		format     runResult
		wantErr    string
		wantFormat int
	}{
		{
			name:    "empty query",
			query:   " \t\n",
			wantErr: "no SQL query provided",
		},
		{
			name:       "sqlfmt syntax error",
			query:      "bad sql",
			format:     runResult{stderr: "syntax error at or near bad", exitCode: 1},
			wantErr:    "input is not valid SQL: syntax error at or near bad",
			wantFormat: 1,
		},
		{
			name:       "comment only",
			query:      "-- comment",
			format:     runResult{stdout: "\n"},
			wantErr:    "no statement found",
			wantFormat: 1,
		},
		{
			name:       "multiple statements",
			query:      "select 1; select 2;",
			format:     runResult{stdout: "SELECT 1;\nSELECT 2;\n"},
			wantErr:    "multiple SQL statements; exactly one is allowed",
			wantFormat: 1,
		},
		{
			name:       "not select",
			query:      "delete from users",
			format:     runResult{stdout: "DELETE FROM users\n"},
			wantErr:    "only SELECT statements are allowed",
			wantFormat: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			formatCalls := 0
			run := func(_ context.Context, path string, _ []string, _ string) (runResult, error) {
				switch path {
				case "/usr/bin/cockroach":
					formatCalls++
					return tc.format, nil
				default:
					t.Fatalf("unexpected call to %s after validation failure", path)
					return runResult{}, nil
				}
			}
			a := testAsker(t, run, nil)

			_, err := a.ask(context.Background(), tc.query)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ask() error = %v, want containing %q", err, tc.wantErr)
			}
			if formatCalls != tc.wantFormat {
				t.Fatalf("format calls = %d, want %d", formatCalls, tc.wantFormat)
			}
		})
	}
}

func TestAskValidatesWITHClause(t *testing.T) {
	t.Run("WITH ending in DELETE is rejected", func(t *testing.T) {
		var calls []recordedCall
		run := func(_ context.Context, path string, args []string, stdin string) (runResult, error) {
			calls = append(calls, recordedCall{path: path, args: args, stdin: stdin})
			if len(calls) == 1 {
				return runResult{stdout: "WITH x AS (SELECT 1) DELETE FROM users\n"}, nil
			}
			return runResult{stderr: "query error", exitCode: 1}, nil
		}
		a := testAsker(t, run, nil)

		_, err := a.ask(context.Background(), "with x as (select 1) delete from users")
		if err == nil || !strings.Contains(err.Error(), "WITH clause must end in SELECT") {
			t.Fatalf("ask() error = %v, want WITH clause error", err)
		}
		if len(calls) != 2 {
			t.Fatalf("got %d calls, want 2 format calls and no clipboard/dialog", len(calls))
		}
		wantWrapped := "SELECT * FROM (\nWITH x AS (SELECT 1) DELETE FROM users\n) AS __ask_subquery\n"
		if calls[1].path != "/usr/bin/cockroach" || calls[1].stdin != wantWrapped {
			t.Fatalf("second call = %#v, want wrapped query %q", calls[1], wantWrapped)
		}
	})

	t.Run("WITH ending in SELECT is accepted", func(t *testing.T) {
		var calls []recordedCall
		run := func(_ context.Context, path string, args []string, stdin string) (runResult, error) {
			calls = append(calls, recordedCall{path: path, args: args, stdin: stdin})
			switch path {
			case "/usr/bin/cockroach":
				if strings.HasPrefix(stdin, "SELECT * FROM (") {
					return runResult{stdout: "SELECT * FROM (...)\n"}, nil
				}
				return runResult{stdout: "WITH x AS (SELECT 1) SELECT * FROM x\n"}, nil
			case "/usr/bin/zenity":
				return runResult{stdout: "1\n"}, nil
			default:
				return runResult{}, nil
			}
		}
		a := testAsker(t, run, nil)

		got, err := a.ask(context.Background(), "with x as (select 1) select * from x")
		if err != nil {
			t.Fatal(err)
		}
		if got != "1" {
			t.Fatalf("ask() = %q, want 1", got)
		}
		if len(calls) != 4 {
			t.Fatalf("got %d calls, want 4 (two format, clipboard, dialog)", len(calls))
		}
	})
}

func TestAskAcceptsParenthesizedSelect(t *testing.T) {
	var calls []recordedCall
	run := func(_ context.Context, path string, args []string, stdin string) (runResult, error) {
		calls = append(calls, recordedCall{path: path, args: args, stdin: stdin})
		switch path {
		case "/usr/bin/cockroach":
			return runResult{stdout: "(SELECT 1)\n"}, nil
		case "/usr/bin/zenity":
			return runResult{stdout: "ok\n"}, nil
		default:
			return runResult{}, nil
		}
	}
	a := testAsker(t, run, nil)

	got, err := a.ask(context.Background(), "(select 1)")
	if err != nil {
		t.Fatal(err)
	}
	if got != "ok" {
		t.Fatalf("ask() = %q, want ok", got)
	}
}

func TestAskClipboardFailureWarnsAndContinues(t *testing.T) {
	t.Run("non-zero clip exit", func(t *testing.T) {
		var warnings []string
		run := func(_ context.Context, path string, _ []string, _ string) (runResult, error) {
			switch path {
			case "/usr/bin/cockroach":
				return runResult{stdout: "SELECT 1\n"}, nil
			case "/usr/bin/zenity":
				return runResult{stdout: "7\n"}, nil
			default:
				return runResult{stderr: "no clipboard", exitCode: 1}, nil
			}
		}
		a := testAsker(t, run, func(format string, args ...any) {
			warnings = append(warnings, format)
		})

		got, err := a.ask(context.Background(), "select 1")
		if err != nil {
			t.Fatal(err)
		}
		if got != "7" {
			t.Fatalf("ask() = %q, want 7", got)
		}
		if len(warnings) != 1 || !strings.Contains(warnings[0], "could not copy query to clipboard") {
			t.Fatalf("warnings = %#v, want clipboard warning", warnings)
		}
	})

	t.Run("missing clip executable", func(t *testing.T) {
		var warnings []string
		run := func(_ context.Context, path string, _ []string, _ string) (runResult, error) {
			switch path {
			case "/usr/bin/cockroach":
				return runResult{stdout: "SELECT 1\n"}, nil
			case "/usr/bin/zenity":
				return runResult{stdout: "8\n"}, nil
			default:
				t.Fatalf("unexpected call to %s", path)
				return runResult{}, nil
			}
		}
		a := testAsker(t, run, func(format string, args ...any) {
			warnings = append(warnings, format)
		})
		a.clipPath = filepath.Join(t.TempDir(), "missing-clip.exe")

		got, err := a.ask(context.Background(), "select 1")
		if err != nil {
			t.Fatal(err)
		}
		if got != "8" {
			t.Fatalf("ask() = %q, want 8", got)
		}
		if len(warnings) != 1 || !strings.Contains(warnings[0], "clip.exe not found") {
			t.Fatalf("warnings = %#v, want missing clip warning", warnings)
		}
	})
}

func TestAskZenityErrors(t *testing.T) {
	t.Run("dialog cancelled", func(t *testing.T) {
		run := func(_ context.Context, path string, _ []string, _ string) (runResult, error) {
			switch path {
			case "/usr/bin/cockroach":
				return runResult{stdout: "SELECT 1\n"}, nil
			case "/usr/bin/zenity":
				return runResult{exitCode: 1}, nil
			default:
				return runResult{}, nil
			}
		}
		a := testAsker(t, run, nil)
		_, err := a.ask(context.Background(), "select 1")
		if err == nil || err.Error() != "response dialog cancelled" {
			t.Fatalf("ask() error = %v, want response dialog cancelled", err)
		}
	})

	t.Run("zenity missing", func(t *testing.T) {
		run := func(_ context.Context, path string, _ []string, _ string) (runResult, error) {
			if path == "/usr/bin/cockroach" {
				return runResult{stdout: "SELECT 1\n"}, nil
			}
			t.Fatalf("unexpected call to %s", path)
			return runResult{}, nil
		}
		a := testAsker(t, run, nil)
		a.clipPath = ""
		a.zenityPath = ""
		_, err := a.ask(context.Background(), "select 1")
		if err == nil || err.Error() != "zenity not found" {
			t.Fatalf("ask() error = %v, want zenity not found", err)
		}
	})
}

func TestAskSerializesConcurrentCalls(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondEntered := make(chan struct{}, 1)
	var orderMu sync.Mutex
	var order []string

	run := func(_ context.Context, path string, _ []string, stdin string) (runResult, error) {
		if path == "/usr/bin/cockroach" {
			orderMu.Lock()
			order = append(order, stdin)
			orderMu.Unlock()
			if stdin == "select 1" {
				close(firstStarted)
				<-releaseFirst
			} else {
				secondEntered <- struct{}{}
			}
			return runResult{stdout: "SELECT 1\n"}, nil
		}
		return runResult{stdout: "ok\n"}, nil
	}
	a := testAsker(t, run, nil)

	firstDone := make(chan error, 1)
	go func() {
		_, err := a.ask(context.Background(), "select 1")
		firstDone <- err
	}()
	<-firstStarted

	secondDone := make(chan error, 1)
	go func() {
		_, err := a.ask(context.Background(), "select 2")
		secondDone <- err
	}()

	select {
	case <-secondEntered:
		t.Fatal("second call entered before first call released the slot")
	case <-time.After(75 * time.Millisecond):
	}

	close(releaseFirst)
	if err := <-firstDone; err != nil {
		t.Fatalf("first ask: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second ask: %v", err)
	}
	if want := []string{"select 1", "select 2"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("format order = %#v, want %#v", order, want)
	}
}

func TestAskHonorsCancelledContextWhileWaiting(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	run := func(_ context.Context, path string, _ []string, _ string) (runResult, error) {
		if path == "/usr/bin/cockroach" {
			close(firstStarted)
			<-releaseFirst
			return runResult{stdout: "SELECT 1\n"}, nil
		}
		return runResult{stdout: "ok\n"}, nil
	}
	a := testAsker(t, run, nil)

	firstDone := make(chan error, 1)
	go func() {
		_, err := a.ask(context.Background(), "select 1")
		firstDone <- err
	}()
	<-firstStarted

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.ask(ctx, "select 2"); !errors.Is(err, context.Canceled) {
		t.Fatalf("second ask error = %v, want context.Canceled", err)
	}

	close(releaseFirst)
	if err := <-firstDone; err != nil {
		t.Fatalf("first ask: %v", err)
	}
}

func TestNewAskerWithDetectsPrograms(t *testing.T) {
	t.Run("cockroach and clip.exe in PATH", func(t *testing.T) {
		env := map[string]string{"COCKROACH_IMAGE": "ignored"}
		paths := map[string]string{
			"cockroach": "/bin/cockroach",
			"clip.exe":  "/bin/clip.exe",
			"zenity":    "/bin/zenity",
		}
		a, err := newAskerWith(
			func(key string) string { return env[key] },
			func(name string) (string, error) {
				if path, ok := paths[name]; ok {
					return path, nil
				}
				return "", exec.ErrNotFound
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		if a.sqlfmt.path != "/bin/cockroach" || !reflect.DeepEqual(a.sqlfmt.args, []string{"sqlfmt", "-"}) {
			t.Fatalf("sqlfmt = %#v, want cockroach sqlfmt -", a.sqlfmt)
		}
		if a.clipPath != "/bin/clip.exe" {
			t.Fatalf("clipPath = %q, want /bin/clip.exe", a.clipPath)
		}
		if a.zenityPath != "/bin/zenity" {
			t.Fatalf("zenityPath = %q, want /bin/zenity", a.zenityPath)
		}
	})

	t.Run("docker fallback and explicit clip", func(t *testing.T) {
		env := map[string]string{
			"COCKROACH_IMAGE": "example/cockroach:v1",
			"CLIP":            "/tmp/my-clip",
		}
		a, err := newAskerWith(
			func(key string) string { return env[key] },
			func(name string) (string, error) {
				if name == "docker" {
					return "/bin/docker", nil
				}
				return "", exec.ErrNotFound
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		wantArgs := []string{"run", "--rm", "-i", "example/cockroach:v1", "sqlfmt", "-"}
		if a.sqlfmt.path != "/bin/docker" || !reflect.DeepEqual(a.sqlfmt.args, wantArgs) {
			t.Fatalf("sqlfmt = %#v, want docker with args %#v", a.sqlfmt, wantArgs)
		}
		if a.clipPath != "/tmp/my-clip" {
			t.Fatalf("clipPath = %q, want /tmp/my-clip", a.clipPath)
		}
		if a.zenityPath != "" {
			t.Fatalf("zenityPath = %q, want empty", a.zenityPath)
		}
	})

	t.Run("docker default image", func(t *testing.T) {
		a, err := newAskerWith(
			func(string) string { return "" },
			func(name string) (string, error) {
				if name == "docker" {
					return "/bin/docker", nil
				}
				return "", exec.ErrNotFound
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"run", "--rm", "-i", defaultCockroachImg, "sqlfmt", "-"}
		if !reflect.DeepEqual(a.sqlfmt.args, want) {
			t.Fatalf("docker args = %#v, want %#v", a.sqlfmt.args, want)
		}
	})

	t.Run("no formatter", func(t *testing.T) {
		_, err := newAskerWith(
			func(string) string { return "" },
			func(string) (string, error) { return "", exec.ErrNotFound },
		)
		if err == nil || !strings.Contains(err.Error(), "cockroach not found and docker is unavailable") {
			t.Fatalf("newAskerWith error = %v, want missing formatter error", err)
		}
	})
}

func TestRunCommandUsesDirectExec(t *testing.T) {
	stdinFile := filepath.Join(t.TempDir(), "stdin")
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("HELPER_STDIN_FILE", stdinFile)
	t.Setenv("HELPER_STDOUT", "direct stdout\n")
	t.Setenv("HELPER_STDERR", "direct stderr\n")
	t.Setenv("HELPER_EXIT", "3")

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	res, err := runCommand(context.Background(), exe, []string{"-test.run=^TestHelperProcess$", "--"}, "direct stdin")
	if err != nil {
		t.Fatal(err)
	}
	if res.exitCode != 3 || res.stdout != "direct stdout\n" || res.stderr != "direct stderr\n" {
		t.Fatalf("runCommand result = %#v", res)
	}
	gotStdin, err := os.ReadFile(stdinFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotStdin) != "direct stdin" {
		t.Fatalf("stdin = %q, want %q", gotStdin, "direct stdin")
	}
}

func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	stdin, _ := io.ReadAll(os.Stdin)
	if path := os.Getenv("HELPER_STDIN_FILE"); path != "" {
		_ = os.WriteFile(path, stdin, 0o600)
	}
	io.WriteString(os.Stdout, os.Getenv("HELPER_STDOUT"))
	io.WriteString(os.Stderr, os.Getenv("HELPER_STDERR"))
	code, _ := strconv.Atoi(os.Getenv("HELPER_EXIT"))
	os.Exit(code)
}
