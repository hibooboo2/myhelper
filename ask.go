package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	defaultClipPath     = "/mnt/c/Windows/System32/clip.exe"
	defaultZenityTitle  = "What is the result of this: "
	defaultCockroachImg = "cockroachdb/cockroach:latest"
)

// asker implements the ask.sh workflow natively. It starts external programs
// directly, without a shell, and serializes calls because they share one clipboard.
// The query is only formatted and shown to a human; it is never executed.
type asker struct {
	slot       chan struct{}
	sqlfmt     sqlFormatter
	clipPath   string
	zenityPath string
	run        runFunc
	warnf      func(format string, args ...any)
}

type sqlFormatter struct {
	path string
	args []string
}

type runResult struct {
	stdout   string
	stderr   string
	exitCode int
}

type runFunc func(ctx context.Context, path string, args []string, stdin string) (runResult, error)

func newAsker() (*asker, error) {
	return newAskerWith(os.Getenv, exec.LookPath)
}

func newAskerWith(getenv func(string) string, lookPath func(string) (string, error)) (*asker, error) {
	a := &asker{
		slot:  make(chan struct{}, 1),
		run:   runCommand,
		warnf: log.Printf,
	}

	if path, err := lookPath("cockroach"); err == nil {
		a.sqlfmt = sqlFormatter{path: path, args: []string{"sqlfmt", "-"}}
	} else if path, err := lookPath("docker"); err == nil {
		image := getenv("COCKROACH_IMAGE")
		if image == "" {
			image = defaultCockroachImg
		}
		a.sqlfmt = sqlFormatter{path: path, args: []string{"run", "--rm", "-i", image, "sqlfmt", "-"}}
	} else {
		return nil, errors.New("cockroach not found and docker is unavailable; cannot lint SQL")
	}

	if clip := getenv("CLIP"); clip != "" {
		if !strings.ContainsRune(clip, '/') {
			if path, err := lookPath(clip); err == nil {
				clip = path
			}
		}
		a.clipPath = clip
	} else if path, err := lookPath("clip.exe"); err == nil {
		a.clipPath = path
	} else {
		a.clipPath = defaultClipPath
	}

	if path, err := lookPath("zenity"); err == nil {
		a.zenityPath = path
	}

	return a, nil
}

// ask validates and formats query, copies it to the clipboard, and asks the
// human for its result. The query is never executed.
func (a *asker) ask(ctx context.Context, query string) (string, error) {
	if strings.TrimSpace(query) == "" {
		return "", errors.New("no SQL query provided")
	}

	select {
	case a.slot <- struct{}{}:
		defer func() { <-a.slot }()
	case <-ctx.Done():
		return "", ctx.Err()
	}

	formatted, code, stderr, err := a.format(ctx, query)
	if err != nil {
		return "", err
	}
	if code != 0 {
		if stderr == "" {
			stderr = fmt.Sprintf("sqlfmt exited with status %d", code)
		}
		return "", fmt.Errorf("input is not valid SQL: %s", stderr)
	}
	if strings.TrimSpace(formatted) == "" {
		return "", errors.New("input is not valid SQL (no statement found)")
	}

	trimmed := strings.TrimRightFunc(formatted, unicode.IsSpace)
	if strings.HasSuffix(trimmed, ";") {
		return "", errors.New("multiple SQL statements; exactly one is allowed")
	}

	leading := strings.TrimLeftFunc(trimmed, unicode.IsSpace)
	for strings.HasPrefix(leading, "(") {
		leading = strings.TrimPrefix(leading, "(")
		leading = strings.TrimLeftFunc(leading, unicode.IsSpace)
	}

	if !hasLeadingKeyword(leading, "SELECT") && !hasLeadingKeyword(leading, "WITH") {
		return "", errors.New("only SELECT statements are allowed")
	}

	// A WITH clause must end in SELECT, not INSERT/UPDATE/DELETE/UPSERT.
	// Wrapping it as a subquery lets the SQL parser decide.
	if hasLeadingKeyword(leading, "WITH") {
		wrapped := "SELECT * FROM (\n" + trimmed + "\n) AS __ask_subquery\n"
		_, wrappedCode, _, err := a.format(ctx, wrapped)
		if err != nil {
			return "", err
		}
		if wrappedCode != 0 {
			return "", errors.New("only SELECT statements are allowed (WITH clause must end in SELECT)")
		}
	}

	if err := a.copyToClipboard(ctx, formatted); err != nil {
		return "", err
	}

	if a.zenityPath == "" {
		return "", errors.New("zenity not found")
	}
	result, err := a.run(ctx, a.zenityPath, []string{
		"--entry",
		"--title=" + defaultZenityTitle,
		"--text=" + formatted,
	}, "")
	if err != nil {
		return "", err
	}
	if result.exitCode != 0 {
		detail := strings.TrimSpace(result.stderr)
		if detail != "" {
			return "", fmt.Errorf("response dialog cancelled: %s", detail)
		}
		return "", errors.New("response dialog cancelled")
	}

	return strings.TrimRight(result.stdout, "\r\n"), nil
}

func (a *asker) format(ctx context.Context, query string) (formatted string, exitCode int, stderr string, err error) {
	result, err := a.run(ctx, a.sqlfmt.path, a.sqlfmt.args, query)
	if err != nil {
		return "", 0, "", err
	}
	// Match ask.sh output semantics: strip trailing newlines from sqlfmt output.
	formatted = strings.TrimRight(result.stdout, "\n")
	return formatted, result.exitCode, strings.TrimSpace(result.stderr), nil
}

func (a *asker) copyToClipboard(ctx context.Context, query string) error {
	if !isExecutable(a.clipPath) {
		a.warnf("warning: clip.exe not found, clipboard skipped")
		return nil
	}
	result, err := a.run(ctx, a.clipPath, nil, query)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		a.warnf("warning: could not copy query to clipboard: %v", err)
		return nil
	}
	if result.exitCode != 0 {
		detail := strings.TrimSpace(result.stderr)
		if detail != "" {
			a.warnf("warning: could not copy query to clipboard: %s", detail)
		} else {
			a.warnf("warning: could not copy query to clipboard: clip exited with status %d", result.exitCode)
		}
	}
	return nil
}

func hasLeadingKeyword(s, keyword string) bool {
	if !strings.HasPrefix(s, keyword) {
		return false
	}
	rest := s[len(keyword):]
	if rest == "" {
		return true
	}
	r, _ := utf8.DecodeRuneInString(rest)
	return unicode.IsSpace(r) || r == '('
}

func isExecutable(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return !info.IsDir() && info.Mode()&0o111 != 0
}

func runCommand(ctx context.Context, path string, args []string, stdin string) (runResult, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	result := runResult{stdout: stdout.String(), stderr: stderr.String()}
	if err == nil {
		return result, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return result, ctxErr
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		result.exitCode = exitErr.ExitCode()
		return result, nil
	}
	return result, fmt.Errorf("run %s: %w", path, err)
}
