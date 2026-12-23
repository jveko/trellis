package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func tokenLine(t *testing.T, output string) string {
	t.Helper()
	var found []string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "tok-") {
			found = append(found, line)
		}
	}
	if len(found) != 1 {
		t.Fatalf("output has %d token lines, want 1:\n%s", len(found), output)
	}
	return found[0]
}

func TestRunTokensAdminRoleAndLastAdminGuard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trellis.db")
	run := func(args ...string) (string, error) {
		return captureStdout(t, func() error {
			return runTokens(path, 60, 0, args)
		})
	}

	out, err := run("add", "--admin", "console")
	if err != nil {
		t.Fatalf("tokens add --admin error = %v", err)
	}
	if !strings.Contains(out, "role=admin") {
		t.Fatalf("tokens add --admin output missing role=admin:\n%s", out)
	}
	if !strings.Contains(out, "tok-") {
		t.Fatalf("tokens add --admin output missing token:\n%s", out)
	}
	adminToken := tokenLine(t, out)

	out, err = run("list")
	if err != nil {
		t.Fatalf("tokens list error = %v", err)
	}
	if !strings.Contains(out, "role=admin") {
		t.Fatalf("tokens list output missing role=admin:\n%s", out)
	}
	if !strings.Contains(out, maskKey(adminToken)) {
		t.Fatalf("tokens list output missing masked token %q:\n%s", maskKey(adminToken), out)
	}
	if strings.Contains(out, adminToken) {
		t.Fatalf("tokens list exposed the full admin token:\n%s", out)
	}
	if !strings.Contains(out, "...") && !strings.Contains(out, "****") {
		t.Fatalf("tokens list output has no mask marker:\n%s", out)
	}

	out, err = run("add", "agent")
	if err != nil {
		t.Fatalf("tokens add agent error = %v", err)
	}
	if !strings.Contains(out, "role=standard") {
		t.Fatalf("tokens add agent output missing role=standard:\n%s", out)
	}

	if _, err := run("disable", "1"); err == nil {
		t.Fatal("tokens disable last admin error = nil, want guard error")
	} else if !strings.Contains(err.Error(), "last active admin") {
		t.Fatalf("tokens disable last admin error = %q, want last active admin message", err)
	}
	if _, err := run("remove", "1"); err == nil {
		t.Fatal("tokens remove last admin error = nil, want guard error")
	} else if !strings.Contains(err.Error(), "last active admin") {
		t.Fatalf("tokens remove last admin error = %q, want last active admin message", err)
	}

	if _, err := run("add", "--admin", "second"); err != nil {
		t.Fatalf("tokens add --admin second error = %v", err)
	}
	out, err = run("disable", "1")
	if err != nil {
		t.Fatalf("tokens disable 1 with second admin error = %v", err)
	}
	if !strings.Contains(out, "now disabled") {
		t.Fatalf("tokens disable output missing now disabled:\n%s", out)
	}
}

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() error = %v", err)
	}
	os.Stdout = w
	defer func() { os.Stdout = old }()
	defer func() { _ = r.Close() }()

	runErr := fn()
	if err := w.Close(); err != nil {
		t.Fatalf("close stdout pipe error = %v", err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read stdout pipe error = %v", err)
	}
	return string(out), runErr
}
