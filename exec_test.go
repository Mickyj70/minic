package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestExecService(t *testing.T) {
	path := fixture(t, "services:\n  db:\n    image: db:1\n  app:\n    image: app:1\n")
	p, err := loadProject(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("runs command in running service container", func(t *testing.T) {
		rows, _ := json.Marshal([]container{
			{ID: "cid-db", Names: []string{p.container("db")}, Labels: map[string]string{owner: p.id, serviceLabel: "db"}, State: "running"},
		})
		b := backend{mac: false, execute: func(_ context.Context, args ...string) (string, error) {
			switch args[1] {
			case "info":
				return `{"Host":{"CgroupVersion":"v2","Security":{"Rootless":true}}}`, nil
			case "ps":
				return string(rows), nil
			}
			t.Fatalf("unexpected podman call: %v", args)
			return "", nil
		}}

		orig := runPodmanInteractive
		t.Cleanup(func() { runPodmanInteractive = orig })
		var gotArgs []string
		runPodmanInteractive = func(_ context.Context, args []string, _ io.Reader, stdout, _ io.Writer) error {
			gotArgs = slices.Clone(args)
			_, _ = io.WriteString(stdout, "postgres-ok\n")
			return nil
		}

		var out bytes.Buffer
		if err := run(t.Context(), b, []string{"-f", path, "exec", "-T", "-u", "postgres", "-w", "/tmp", "db", "psql", "-c", "SELECT 1"}, &out); err != nil {
			t.Fatal(err)
		}
		want := []string{"--remote=false", "exec", "-i", "--user", "postgres", "--workdir", "/tmp", "cid-db", "psql", "-c", "SELECT 1"}
		if !slices.Equal(gotArgs, want) {
			t.Fatalf("got args %v, want %v", gotArgs, want)
		}
		if strings.TrimSpace(out.String()) != "postgres-ok" {
			t.Fatalf("unexpected stdout: %q", out.String())
		}
	})

	t.Run("rejects unknown service before VM or podman", func(t *testing.T) {
		b := backend{mac: true, execute: func(context.Context, ...string) (string, error) {
			t.Fatal("called backend for unknown service")
			return "", nil
		}}
		err := run(t.Context(), b, []string{"-f", path, "exec", "missing", "sh"}, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), `unknown service "missing"`) {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("rejects missing command", func(t *testing.T) {
		b := backend{mac: true, execute: func(context.Context, ...string) (string, error) {
			t.Fatal("called backend for missing command")
			return "", nil
		}}
		err := run(t.Context(), b, []string{"-f", path, "exec", "db"}, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "exec requires a service and command") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("rejects stopped or missing container", func(t *testing.T) {
		rows, _ := json.Marshal([]container{
			{ID: "cid-db", Names: []string{p.container("db")}, Labels: map[string]string{owner: p.id, serviceLabel: "db"}, State: "exited"},
		})
		b := backend{mac: false, execute: func(_ context.Context, args ...string) (string, error) {
			switch args[1] {
			case "info":
				return `{"Host":{"CgroupVersion":"v2","Security":{"Rootless":true}}}`, nil
			case "ps":
				return string(rows), nil
			}
			return "", nil
		}}

		err := run(t.Context(), b, []string{"-f", path, "exec", "db", "sh"}, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "is not running") {
			t.Fatalf("expected not running error, got %v", err)
		}
		err = run(t.Context(), b, []string{"-f", path, "exec", "app", "sh"}, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "has no container") {
			t.Fatalf("expected no container error, got %v", err)
		}
	})
}
