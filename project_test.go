package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func fixture(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "compose.yaml")
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSample(t *testing.T) {
	t.Setenv("APP_PORT", "18431")
	p, err := loadProject(t.Context(), "examples/postgres/compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.order, []string{"db", "web"}) {
		t.Fatalf("unexpected order %v", p.order)
	}
	if got := publish(p.Services["web"].Ports[0]); got != "127.0.0.1:18431:8080/tcp" {
		t.Fatal(got)
	}
	db := serviceOptions(p, p.Services["db"])
	if got := strings.Join(db, " "); !strings.Contains(got, `--health-cmd ["pg_isready",`) || !strings.Contains(got, "--memory 201326592") {
		t.Fatal(got)
	}
	units := unitFiles(p, "/tmp/quadlet", map[string]string{
		p.Services["db"].Image:  "sha256:db",
		p.Services["web"].Image: "sha256:web",
	})
	if !strings.Contains(units[p.container("db")+".container"], "Notify=healthy\n") {
		t.Fatal(units)
	}
	if !strings.Contains(units[p.container("db")+".container"], "EnvironmentFile=/tmp/quadlet/"+p.container("db")+".env\n") {
		t.Fatal(units)
	}
	if strings.Contains(units[p.container("db")+".container"], "minic-local-demo") {
		t.Fatal("secret leaked into .container file")
	}
	if !strings.Contains(units[p.container("db")+".env"], "POSTGRES_PASSWORD=minic-local-demo\n") {
		t.Fatal(units)
	}
	if !strings.Contains(units[p.container("web")+".container"], "After="+p.container("db")+".service") {
		t.Fatal(units)
	}
}

func TestDotEnv(t *testing.T) {
	const name = "MINIC_TEST_COMPOSE_PORT"
	if _, exists := os.LookupEnv(name); exists {
		t.Skip("test environment overrides fixture variable")
	}
	file := fixture(t, `services:
  app:
    image: docker.io/library/nginx:alpine
    ports: ["${MINIC_TEST_COMPOSE_PORT}:80"]
`)
	if err := os.WriteFile(filepath.Join(filepath.Dir(file), ".env"), []byte(name+"=18888\n"), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := loadProject(t.Context(), file)
	if err != nil {
		t.Fatal(err)
	}
	if got := publish(p.Services["app"].Ports[0]); got != "127.0.0.1:18888:80/tcp" {
		t.Fatal(got)
	}
}

func TestValidationBeforeVM(t *testing.T) {
	cases := []struct{ name, field, message string }{
		{"build-ssh", "build: {context: '.', ssh: ['default']}", "services.app.build.ssh"},
		{"anon-volume", "volumes: ['/container']", "named or bind mounts"},
		{"long-port", "ports: [{target: 80, published: '8080'}]", "short syntax"},
		{"random-port", "ports: ['80']", "fixed host:container"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			path := fixture(t, "services:\n  app:\n    image: example:tag\n    "+test.field+"\n")
			b := backend{mac: true, execute: func(context.Context, ...string) (string, error) {
				t.Fatal("called backend for invalid project")
				return "", nil
			}}
			err := run(t.Context(), b, []string{"-f", path, "up"}, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("unexpected error %v", err)
			}
		})
	}
}

func TestProjectIdentity(t *testing.T) {
	const config = "services:\n  app:\n    image: example:tag\n"
	a, err := loadProject(t.Context(), fixture(t, config))
	if err != nil {
		t.Fatal(err)
	}
	b, err := loadProject(t.Context(), fixture(t, config))
	if err != nil {
		t.Fatal(err)
	}
	if a.id == b.id || a.container("app") == b.container("app") {
		t.Fatal("project collision")
	}

	// Unnamed project in a readable directory uses <slug>-<short-hash>.
	namedDir := filepath.Join(t.TempDir(), "My App")
	if err := os.MkdirAll(namedDir, 0700); err != nil {
		t.Fatal(err)
	}
	unnamedPath := filepath.Join(namedDir, "compose.yaml")
	if err := os.WriteFile(unnamedPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	unnamed, err := loadProject(t.Context(), unnamedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(unnamed.id, "my-app-") {
		t.Fatalf("expected readable slug prefix, got %q", unnamed.id)
	}

	// Explicit name: in compose.yaml is honored directly and remains stable across directories.
	explicitA, err := loadProject(t.Context(), fixture(t, "name: fundar\n"+config))
	if err != nil {
		t.Fatal(err)
	}
	explicitB, err := loadProject(t.Context(), fixture(t, "name: fundar\n"+config))
	if err != nil {
		t.Fatal(err)
	}
	if explicitA.id != "fundar" || explicitA.container("app") != "fundar-app" || explicitA.id != explicitB.id {
		t.Fatalf("unexpected explicit project id: a=%q b=%q", explicitA.id, explicitB.id)
	}

	// Invalid explicit name is rejected.
	if _, err := loadProject(t.Context(), fixture(t, "name: 'bad name!'\n"+config)); err == nil || !strings.Contains(err.Error(), "invalid project name") {
		t.Fatalf("expected invalid project name error, got %v", err)
	}
}

func TestResumeAfterInterruptedStart(t *testing.T) {
	p, err := loadProject(t.Context(), fixture(t, "services:\n  app:\n    image: example:tag\n"))
	if err != nil {
		t.Fatal(err)
	}
	runs, starts := 0, 0
	b := backend{execute: func(_ context.Context, args ...string) (string, error) {
		switch args[1] {
		case "run":
			runs++
			return "", context.Canceled
		case "start":
			starts++
			return "", nil
		}
		t.Fatalf("unexpected backend arguments: %v", args)
		return "", nil
	}}
	err = b.startService(t.Context(), p, "app", "sha256:test", "hash", map[string]container{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("wanted canceled first start, got %v", err)
	}
	existing := map[string]container{
		"app": {
			Names:  []string{p.container("app")},
			Labels: map[string]string{owner: p.id, serviceLabel: "app", hashLabel: "hash"},
			State:  "created",
		},
	}
	if err := b.startService(t.Context(), p, "app", "sha256:test", "hash", existing); err != nil {
		t.Fatal(err)
	}
	if runs != 1 || starts != 1 {
		t.Fatalf("got %d runs and %d starts", runs, starts)
	}
}

func TestEnvFileSupport(t *testing.T) {
	t.Run("loads env_file list with precedence and optional missing file", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "base.env"), []byte("APP_MODE=base\nSHARED=from-base\nONLY_BASE=1\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "override.env"), []byte("SHARED=from-override\n"), 0600); err != nil {
			t.Fatal(err)
		}
		composePath := filepath.Join(dir, "compose.yaml")
		cfg := `services:
  app:
    image: docker.io/library/nginx:alpine
    env_file:
      - base.env
      - override.env
      - path: optional.env
        required: false
    environment:
      APP_MODE: from-env
`
		if err := os.WriteFile(composePath, []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
		p, err := loadProject(t.Context(), composePath)
		if err != nil {
			t.Fatal(err)
		}
		env := p.Services["app"].Environment
		if env["APP_MODE"] == nil || *env["APP_MODE"] != "from-env" {
			t.Fatalf("expected environment to override env_file, got %v", env["APP_MODE"])
		}
		if env["SHARED"] == nil || *env["SHARED"] != "from-override" {
			t.Fatalf("expected later env_file to override earlier, got %v", env["SHARED"])
		}
		if env["ONLY_BASE"] == nil || *env["ONLY_BASE"] != "1" {
			t.Fatalf("expected ONLY_BASE=1, got %v", env["ONLY_BASE"])
		}
	})

	t.Run("single string env_file works", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "app.env"), []byte("TOKEN=abc123\n"), 0600); err != nil {
			t.Fatal(err)
		}
		composePath := filepath.Join(dir, "compose.yaml")
		if err := os.WriteFile(composePath, []byte("services:\n  app:\n    image: example:1\n    env_file: app.env\n"), 0600); err != nil {
			t.Fatal(err)
		}
		p, err := loadProject(t.Context(), composePath)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.Services["app"].Environment["TOKEN"]; got == nil || *got != "abc123" {
			t.Fatalf("expected TOKEN=abc123, got %v", got)
		}
	})

	t.Run("rejects unsupported env_file option and missing required file", func(t *testing.T) {
		badOpt := fixture(t, "services:\n  app:\n    image: example:1\n    env_file:\n      - path: app.env\n        format: raw\n")
		if _, err := loadProject(t.Context(), badOpt); err == nil || !strings.Contains(err.Error(), "services.app.env_file.format") {
			t.Fatalf("expected unsupported env_file.format error, got %v", err)
		}
		missing := fixture(t, "services:\n  app:\n    image: example:1\n    env_file: does-not-exist.env\n")
		if _, err := loadProject(t.Context(), missing); err == nil {
			t.Fatal("expected error for missing required env_file")
		}
	})
}

func TestBindMounts(t *testing.T) {
	path := fixture(t, `services:
  db:
    image: docker.io/library/postgres:17-alpine
    volumes:
      - data:/var/lib/postgresql/data
      - ./init.sql:/docker-entrypoint-initdb.d/init.sql:ro
      - ./extra:/mnt/extra
volumes:
  data:
`)
	p, err := loadProject(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	opts := strings.Join(serviceOptions(p, p.Services["db"]), " ")
	wantNamed := "--volume " + p.volume("data") + ":/var/lib/postgresql/data"
	wantRO := "--volume " + filepath.Join(dir, "init.sql") + ":/docker-entrypoint-initdb.d/init.sql:ro"
	wantRW := "--volume " + filepath.Join(dir, "extra") + ":/mnt/extra"
	for _, want := range []string{wantNamed, wantRO, wantRW} {
		if !strings.Contains(opts, want) {
			t.Fatalf("expected %q in serviceOptions: %s", want, opts)
		}
	}
}
