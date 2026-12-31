package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLoadProjectValidationEdgeCases(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "multi-doc",
			yaml:    "services:\n  app:\n    image: a:1\n---\nservices:\n  b:\n    image: b:1\n",
			wantErr: "expected one YAML document",
		},
		{
			name:    "cycle",
			yaml:    "services:\n  a:\n    image: a:1\n    depends_on: [b]\n  b:\n    image: b:1\n    depends_on: [a]\n",
			wantErr: "dependency cycle",
		},
		{
			name:    "disabled-healthcheck-dependency",
			yaml:    "services:\n  db:\n    image: db:1\n    healthcheck:\n      disable: true\n  web:\n    image: web:1\n    depends_on:\n      db:\n        condition: service_healthy\n",
			wantErr: "disables healthcheck",
		},
		{
			name:    "none-healthcheck-dependency",
			yaml:    "services:\n  db:\n    image: db:1\n    healthcheck:\n      test: ['NONE']\n  web:\n    image: web:1\n    depends_on:\n      db:\n        condition: service_healthy\n",
			wantErr: "disables healthcheck",
		},
		{
			name:    "empty-command",
			yaml:    "services:\n  app:\n    image: a:1\n    command: []\n",
			wantErr: "empty command override",
		},
		{
			name:    "invalid-healthcheck-test",
			yaml:    "services:\n  app:\n    image: a:1\n    healthcheck:\n      test: ['CMD']\n",
			wantErr: "healthcheck requires",
		},
		{
			name:    "unsupported-depends-condition",
			yaml:    "services:\n  db:\n    image: db:1\n  web:\n    image: web:1\n    depends_on:\n      db:\n        condition: service_completed_successfully\n",
			wantErr: "unsupported condition",
		},
		{
			name:    "invalid-volume-options",
			yaml:    "services:\n  app:\n    image: a:1\nvolumes:\n  data:\n    external: true\n",
			wantErr: "unsupported Compose options for volumes.data",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadProject(t.Context(), fixture(t, tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestDiamondDAGAndHealthTimeout(t *testing.T) {
	path := fixture(t, `services:
  base:
    image: base:1
    healthcheck:
      test: ["CMD-SHELL", "true"]
      start_period: 3m
      interval: 10s
      timeout: 5s
      retries: 4
  left:
    image: left:1
    depends_on: [base]
  right:
    image: right:1
    depends_on: [base]
  top:
    image: top:1
    depends_on: [left, right]
`)
	p, err := loadProject(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.order, []string{"base", "left", "right", "top"}) {
		t.Fatalf("unexpected order %v", p.order)
	}
	// 3m + 4*(10s+5s) + 30s = 4m30s
	if got := healthTimeout(p.Services["base"]); got != 4*time.Minute+30*time.Second {
		t.Fatalf("unexpected healthTimeout: %v", got)
	}
	if got := healthTimeout(p.Services["top"]); got != 2*time.Minute {
		t.Fatalf("unexpected default healthTimeout: %v", got)
	}
	units := unitFiles(p, "/cfg/quadlet", map[string]string{
		"base:1": "sha256:base", "left:1": "sha256:left", "right:1": "sha256:right", "top:1": "sha256:top",
	})
	if !strings.Contains(units[p.container("base")+".container"], "TimeoutStartSec=270\n") {
		t.Fatalf("expected TimeoutStartSec=270, got:\n%s", units[p.container("base")+".container"])
	}
}

func TestServiceEnvFileAndSystemdArgs(t *testing.T) {
	path := fixture(t, `services:
  app:
    image: example:1
    environment:
      SECRET: "p@ss%$$word café"
      UNSET_ME:
    healthcheck:
      disable: true
`)
	p, err := loadProject(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	content, fallback := serviceEnvFile(p.Services["app"])
	if !strings.Contains(content, "SECRET=p@ss%$word café\n") {
		t.Fatalf("unexpected env file content: %q", content)
	}
	fb := strings.Join(fallback, " ")
	if !strings.Contains(fb, "--unsetenv UNSET_ME") {
		t.Fatalf("unexpected fallback args: %v", fallback)
	}
	opts := serviceOptions(p, p.Services["app"])
	if !slices.Contains(opts, "--no-healthcheck") {
		t.Fatalf("expected --no-healthcheck in %v", opts)
	}
	// systemdArgs preserves UTF-8 and escapes % and $.
	quoted := systemdArgs([]string{"café", "100%$HOME"})
	if !strings.Contains(quoted, `"café"`) || !strings.Contains(quoted, `"100%%$$HOME"`) {
		t.Fatalf("unexpected systemdArgs: %s", quoted)
	}
}

func TestWaitHealthy(t *testing.T) {
	t.Run("starts empty then healthy", func(t *testing.T) {
		responses := []string{"true", "true starting", "true healthy"}
		calls := 0
		b := backend{execute: func(_ context.Context, args ...string) (string, error) {
			resp := responses[calls]
			calls++
			return resp, nil
		}}
		if err := b.waitHealthy(t.Context(), "c1", 10*time.Second); err != nil {
			t.Fatalf("expected healthy, got %v", err)
		}
		if calls != 3 {
			t.Fatalf("expected 3 polls, got %d", calls)
		}
	})

	t.Run("no healthcheck fails immediately", func(t *testing.T) {
		b := backend{execute: func(_ context.Context, args ...string) (string, error) {
			return "true none", nil
		}}
		err := b.waitHealthy(t.Context(), "c1", 5*time.Second)
		if err == nil || !strings.Contains(err.Error(), "no passing health check") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("stopped container fails", func(t *testing.T) {
		b := backend{execute: func(_ context.Context, args ...string) (string, error) {
			return "false starting", nil
		}}
		err := b.waitHealthy(t.Context(), "c1", 5*time.Second)
		if err == nil || !strings.Contains(err.Error(), "stopped before becoming healthy") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestBackendMachineInfoAndOwned(t *testing.T) {
	t.Run("machine missing", func(t *testing.T) {
		b := backend{mac: true, execute: func(_ context.Context, args ...string) (string, error) {
			if !slices.Equal(args, []string{"machine", "inspect", machine}) {
				t.Fatalf("unexpected args: %v", args)
			}
			return "", errors.New("podman machine: exit status 125: Error: minic: VM does not exist")
		}}
		info, err := b.machineInfo(t.Context())
		if err != nil || info.Name != "" {
			t.Fatalf("got info=%+v err=%v", info, err)
		}
	})

	t.Run("owned single inspect call", func(t *testing.T) {
		calls := 0
		b := backend{execute: func(_ context.Context, args ...string) (string, error) {
			calls++
			switch args[len(args)-1] {
			case "missing":
				return "", errors.New("podman network: exit status 125: Error: no such network")
			case "foreign":
				return "other-project", nil
			default:
				return "proj-1", nil
			}
		}}
		ok, err := b.owned(t.Context(), "network", "missing", "proj-1")
		if err != nil || ok {
			t.Fatalf("missing: ok=%v err=%v", ok, err)
		}
		ok, err = b.owned(t.Context(), "network", "foreign", "proj-1")
		if err == nil || !strings.Contains(err.Error(), "not owned") {
			t.Fatalf("foreign: ok=%v err=%v", ok, err)
		}
		ok, err = b.owned(t.Context(), "network", "mine", "proj-1")
		if err != nil || !ok {
			t.Fatalf("mine: ok=%v err=%v", ok, err)
		}
		if calls != 3 {
			t.Fatalf("expected 3 inspect calls (1 per check), got %d", calls)
		}
	})
}

func TestUpLifecycleAndReuse(t *testing.T) {
	path := fixture(t, `services:
  app:
    image: example:1
    environment:
      API_KEY: super-secret
volumes:
  data:
`)
	p, err := loadProject(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}

	var envFilePath string
	var capturedHash string
	var runningContainers []container
	pulls, runs, removes := 0, 0, 0
	netExists, volExists := false, false

	b := backend{execute: func(_ context.Context, args ...string) (string, error) {
		cmd := args[1:]
		switch cmd[0] {
		case "ps":
			data, _ := json.Marshal(runningContainers)
			return string(data), nil
		case "image":
			if cmd[1] == "inspect" && pulls == 0 {
				return "", errors.New("podman image: exit status 125: Error: image not known")
			}
			return "sha256:img1", nil
		case "pull":
			pulls++
			return "", nil
		case "container":
			if cmd[1] == "inspect" {
				return "", fmt.Errorf("podman container: exit status 125: Error: no such container %q", cmd[len(cmd)-1])
			}
		case "network":
			if cmd[1] == "inspect" {
				if !netExists {
					return "", errors.New("Error: no such network")
				}
				return p.id, nil
			}
			if cmd[1] == "create" {
				netExists = true
				return "", nil
			}
		case "volume":
			if cmd[1] == "inspect" {
				if !volExists {
					return "", errors.New("Error: no such volume")
				}
				return p.id, nil
			}
			if cmd[1] == "create" {
				volExists = true
				return "", nil
			}
		case "run":
			runs++
			if slices.Contains(cmd, "API_KEY=super-secret") {
				t.Fatalf("secret leaked on command line: %v", cmd)
			}
			for i, a := range cmd {
				if a == "--env-file" && i+1 < len(cmd) {
					envFilePath = cmd[i+1]
					st, err := os.Stat(envFilePath)
					if err != nil {
						t.Fatalf("env file missing during run: %v", err)
					}
					if st.Mode().Perm() != 0600 {
						t.Fatalf("expected 0600 env file, got %v", st.Mode().Perm())
					}
					body, _ := os.ReadFile(envFilePath)
					if !strings.Contains(string(body), "API_KEY=super-secret\n") {
						t.Fatalf("env file missing secret: %q", string(body))
					}
				}
				if a == "--label" && i+1 < len(cmd) && strings.HasPrefix(cmd[i+1], hashLabel+"=") {
					capturedHash = strings.TrimPrefix(cmd[i+1], hashLabel+"=")
				}
			}
			runningContainers = []container{{
				Names:  []string{p.container("app")},
				Labels: map[string]string{owner: p.id, serviceLabel: "app", hashLabel: capturedHash},
				State:  "running",
				Status: "Up 1 second",
			}}
			return "cid-1", nil
		case "stop", "rm":
			if cmd[0] == "rm" {
				removes++
				runningContainers = nil
			}
			return "", nil
		}
		t.Fatalf("unexpected podman call: %v", args)
		return "", nil
	}}

	// 1. Fresh up pulls image, creates network/volume, runs container with temp env-file.
	if err := b.up(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if pulls != 1 || runs != 1 || envFilePath == "" {
		t.Fatalf("pulls=%d runs=%d envFile=%q", pulls, runs, envFilePath)
	}
	if _, err := os.Stat(envFilePath); !os.IsNotExist(err) {
		t.Fatalf("temp env file was not cleaned up: %s", envFilePath)
	}

	// 2. Re-running up on healthy running container does not re-pull or re-run.
	if err := b.up(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if pulls != 1 || runs != 1 || removes != 0 {
		t.Fatalf("expected reuse, got pulls=%d runs=%d removes=%d", pulls, runs, removes)
	}

	// 3. Changing hash causes container replacement.
	runningContainers[0].Labels[hashLabel] = "stale-hash"
	if err := b.up(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if removes != 1 || runs != 2 {
		t.Fatalf("expected replacement, got removes=%d runs=%d", removes, runs)
	}
}

func TestDownReverseOrderAndOrphan(t *testing.T) {
	path := fixture(t, `services:
  db:
    image: db:1
  web:
    image: web:1
    depends_on: [db]
`)
	p, err := loadProject(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	rows := []container{
		{Names: []string{p.container("db")}, Labels: map[string]string{owner: p.id, serviceLabel: "db"}},
		{Names: []string{p.container("web")}, Labels: map[string]string{owner: p.id, serviceLabel: "web"}},
		{Names: []string{p.container("old")}, Labels: map[string]string{owner: p.id, serviceLabel: "old"}},
	}
	var removed []string
	netRemoved := false
	b := backend{execute: func(_ context.Context, args ...string) (string, error) {
		cmd := args[1:]
		switch cmd[0] {
		case "ps":
			data, _ := json.Marshal(rows)
			return string(data), nil
		case "stop":
			return "", nil
		case "rm":
			removed = append(removed, cmd[2])
			return "", nil
		case "network":
			if cmd[1] == "inspect" {
				return p.id, nil
			}
			if cmd[1] == "rm" {
				netRemoved = true
				return "", nil
			}
		}
		t.Fatalf("unexpected call: %v", args)
		return "", nil
	}}
	if err := b.down(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	want := []string{p.container("web"), p.container("db"), p.container("old")}
	if !slices.Equal(removed, want) || !netRemoved {
		t.Fatalf("removed=%v want=%v netRemoved=%v", removed, want, netRemoved)
	}
}

func TestUndeployToleratesMissingUnits(t *testing.T) {
	path := fixture(t, "services:\n  app:\n    image: app:1\n")
	p, err := loadProject(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), p.id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{p.container("app") + ".container", p.container("app") + ".env"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("test"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	orig := runSystemctl
	t.Cleanup(func() { runSystemctl = orig })
	reloads := 0
	runSystemctl = func(_ context.Context, args ...string) error {
		switch args[0] {
		case "daemon-reload":
			reloads++
			return nil
		case "stop":
			return fmt.Errorf("systemctl stop: exit status 5: Unit %s not loaded.", args[1])
		}
		return fmt.Errorf("unexpected systemctl args: %v", args)
	}

	if err := undeployDir(t.Context(), p, dir); err != nil {
		t.Fatalf("expected undeployDir to tolerate missing unit, got %v", err)
	}
	if reloads != 2 {
		t.Fatalf("expected 2 daemon-reloads, got %d", reloads)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("expected Quadlet dir to be removed")
	}
}

func TestCLICommandsAndFlags(t *testing.T) {
	t.Run("version", func(t *testing.T) {
		var out bytes.Buffer
		if err := run(t.Context(), backend{}, []string{"--version"}, &out); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(out.String(), "minic ") {
			t.Fatalf("unexpected version output: %q", out.String())
		}
		out.Reset()
		if err := run(t.Context(), backend{}, []string{"version"}, &out); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(out.String(), "minic ") {
			t.Fatalf("unexpected version output: %q", out.String())
		}
	})

	t.Run("doctor linux rootless check", func(t *testing.T) {
		path := fixture(t, "services:\n  app:\n    image: app:1\n")
		var out bytes.Buffer
		b := backend{mac: false, execute: func(_ context.Context, args ...string) (string, error) {
			if args[0] == "--version" {
				return "podman version 5.0", nil
			}
			return `{"Host":{"CgroupVersion":"v2","Security":{"Rootless":true}}}`, nil
		}}
		// Test -f after subcommand as well.
		if err := run(t.Context(), b, []string{"doctor", "-f", path}, &out); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "prerequisites checked") {
			t.Fatalf("unexpected output: %q", out.String())
		}
	})

	t.Run("ps tabwriter and logs --tail", func(t *testing.T) {
		path := fixture(t, "services:\n  db:\n    image: db:1\n  web:\n    image: web:1\n")
		p, err := loadProject(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		rows, _ := json.Marshal([]container{
			{Names: []string{p.container("db")}, Labels: map[string]string{owner: p.id, serviceLabel: "db"}, Status: "Up 5s"},
			{Names: []string{p.container("web")}, Labels: map[string]string{owner: p.id, serviceLabel: "web"}, Status: "Up 2s"},
		})
		var gotTail string
		b := backend{mac: false, execute: func(_ context.Context, args ...string) (string, error) {
			switch args[1] {
			case "info":
				return `{"Host":{"CgroupVersion":"v2","Security":{"Rootless":true}}}`, nil
			case "ps":
				return string(rows), nil
			case "logs":
				gotTail = args[3]
				return "hello log", nil
			}
			t.Fatalf("unexpected args: %v", args)
			return "", nil
		}}
		var out bytes.Buffer
		if err := run(t.Context(), b, []string{"ps", "-f", path}, &out); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "SERVICE  STATUS") || !strings.Contains(out.String(), "db       Up 5s") {
			t.Fatalf("unexpected ps output:\n%s", out.String())
		}
		out.Reset()
		if err := run(t.Context(), b, []string{"logs", "-f", path, "--tail", "42", "db"}, &out); err != nil {
			t.Fatal(err)
		}
		if gotTail != "42" || !strings.Contains(out.String(), "== db ==\nhello log") {
			t.Fatalf("tail=%q out=%q", gotTail, out.String())
		}
	})

	t.Run("vm status and stop", func(t *testing.T) {
		if runtime.GOARCH != "arm64" {
			t.Skip("vm tests require arm64")
		}
		stopped := false
		b := backend{mac: true, execute: func(_ context.Context, args ...string) (string, error) {
			if args[0] == "machine" && args[1] == "inspect" {
				return `[{"Name":"minic","State":"running","Rootful":false}]`, nil
			}
			if args[0] == "--connection" && args[2] == "ps" {
				return "some-container", nil
			}
			if args[0] == "machine" && args[1] == "stop" {
				stopped = true
				return "", nil
			}
			t.Fatalf("unexpected vm args: %v", args)
			return "", nil
		}}
		var out bytes.Buffer
		if err := run(t.Context(), b, []string{"vm", "status"}, &out); err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(out.String()) != "running" {
			t.Fatalf("unexpected status: %q", out.String())
		}
		err := run(t.Context(), b, []string{"vm", "stop"}, &out)
		if err == nil || !strings.Contains(err.Error(), "running containers") {
			t.Fatalf("expected running container refusal, got %v", err)
		}
		if err := run(t.Context(), b, []string{"vm", "stop", "--force"}, &out); err != nil {
			t.Fatal(err)
		}
		if !stopped {
			t.Fatal("expected machine stop to be called")
		}
	})
}

func TestEnvironmentValidationPrecedesPodman(t *testing.T) {
	for _, value := range []string{`"line1\nline2"`, `"line1\rline2"`, `"line1\0line2"`} {
		path := fixture(t, "services:\n  app:\n    image: app:1\n    environment:\n      SECRET: "+value+"\n")
		engine := backend{execute: func(context.Context, ...string) (string, error) {
			t.Fatal("invalid environment reached Podman")
			return "", nil
		}}
		for _, command := range []string{"up", "deploy"} {
			err := run(t.Context(), engine, []string{"-f", path, command}, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), "variable SECRET must be a single line") || strings.Contains(err.Error(), "line1") {
				t.Fatalf("%s: unexpected validation error: %v", command, err)
			}
		}
	}
}

func TestInspectPreservesOperationalErrors(t *testing.T) {
	for _, failure := range []error{
		&exec.Error{Name: "podman", Err: exec.ErrNotFound},
		errors.New("dial unix /some/socket: no such file or directory"),
		errors.New("connection profile not found"),
		exec.Command("false").Run(),
	} {
		b := backend{execute: func(context.Context, ...string) (string, error) { return "", failure }}
		if _, err := b.machineInfo(t.Context()); !errors.Is(err, failure) {
			t.Fatalf("machine info: got %v, want %v", err, failure)
		}
		if _, err := b.owned(t.Context(), "network", "example", "example"); !errors.Is(err, failure) {
			t.Fatalf("ownership check: got %v, want %v", err, failure)
		}
	}
}

func TestActivateQuadletsRollsBack(t *testing.T) {
	for _, failure := range []string{"daemon-reload", "start"} {
		t.Run(failure, func(t *testing.T) {
			parent := t.TempDir()
			dir, stage := filepath.Join(parent, "active"), filepath.Join(parent, "stage")
			for path, contents := range map[string]string{dir: "old", stage: "new"} {
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "app.container"), []byte(contents), 0600); err != nil {
					t.Fatal(err)
				}
			}
			original := runSystemctl
			t.Cleanup(func() { runSystemctl = original })
			var calls []string
			cause := errors.New("injected failure")
			failed := false
			runSystemctl = func(_ context.Context, args ...string) error {
				calls = append(calls, strings.Join(args, " "))
				if args[0] == failure && !failed {
					failed = true
					return cause
				}
				if args[0] == "start" && failed {
					data, err := os.ReadFile(filepath.Join(dir, "app.container"))
					if err != nil || string(data) != "old" {
						t.Fatalf("previous units were not restored before restart: %q, %v", data, err)
					}
				}
				return nil
			}
			previous := map[string]bool{"old-active": true, "old-stopped": true}
			err := activateQuadlets(t.Context(), dir, stage, previous, map[string]bool{"old-active": true}, map[string]bool{"new": true})
			if !errors.Is(err, cause) || !strings.Contains(err.Error(), "restored previous deployment") {
				t.Fatalf("unexpected error: %v", err)
			}
			want := []string{"stop old-active.service", "stop old-stopped.service", "daemon-reload"}
			if failure == "start" {
				want = append(want, "start new.service", "stop new.service")
			}
			want = append(want, "daemon-reload", "start old-active.service")
			if !slices.Equal(calls, want) {
				t.Fatalf("calls = %v, want %v", calls, want)
			}
			if _, err := os.Stat(stage + "-previous"); !os.IsNotExist(err) {
				t.Fatalf("previous files should be back in place: %v", err)
			}
		})
	}
}

func TestBuildSupportAndUpBuild(t *testing.T) {
	t.Run("short build assigns default image", func(t *testing.T) {
		path := fixture(t, "services:\n  app:\n    build: .\n")
		p, err := loadProject(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.Services["app"].Image; got != p.defaultImage("app") {
			t.Fatalf("got default image %q, want %q", got, p.defaultImage("app"))
		}
		if p.Services["app"].Build == nil || p.Services["app"].Build.Context == "" {
			t.Fatalf("expected resolved build context, got %+v", p.Services["app"].Build)
		}
	})

	t.Run("long build options and minic build command", func(t *testing.T) {
		t.Setenv("EMPTY_ARG", "from-env")
		path := fixture(t, `services:
  db:
    image: docker.io/library/postgres:17-alpine
  app:
    image: localhost/my-app:dev
    build:
      context: .
      dockerfile: Dockerfile.dev
      target: runtime
      args:
        NODE_ENV: production
        EMPTY_ARG:
`)
		var builtArgs []string
		b := backend{mac: false, execute: func(_ context.Context, args ...string) (string, error) {
			cmd := args[1:]
			switch cmd[0] {
			case "info":
				return `{"Host":{"CgroupVersion":"v2","Security":{"Rootless":true}}}`, nil
			case "build":
				builtArgs = slices.Clone(cmd)
				return "", nil
			case "image":
				return "sha256:built1", nil
			}
			t.Fatalf("unexpected podman call: %v", args)
			return "", nil
		}}

		// Reject building a non-buildable service before touching podman.
		if err := run(t.Context(), b, []string{"-f", path, "build", "db"}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "does not define a build") {
			t.Fatalf("expected non-buildable error, got %v", err)
		}

		var out bytes.Buffer
		if err := run(t.Context(), b, []string{"-f", path, "build"}, &out); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "Built app (localhost/my-app:dev).") {
			t.Fatalf("unexpected output: %q", out.String())
		}
		joined := strings.Join(builtArgs, " ")
		if !strings.Contains(joined, "build -t localhost/my-app:dev") ||
			!strings.Contains(joined, "Dockerfile.dev") ||
			!strings.Contains(joined, "--target runtime") ||
			!strings.Contains(joined, "--build-arg NODE_ENV=production") ||
			!strings.Contains(joined, "--build-arg EMPTY_ARG=from-env") {
			t.Fatalf("unexpected build args: %v", builtArgs)
		}
	})

	t.Run("up builds missing image and --build forces rebuild", func(t *testing.T) {
		path := fixture(t, `services:
  app:
    image: localhost/app:local
    build: .
`)
		p, err := loadProject(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		builds, runs, removes := 0, 0, 0
		var running []container
		var capturedHash string
		b := backend{mac: false, execute: func(_ context.Context, args ...string) (string, error) {
			cmd := args[1:]
			switch cmd[0] {
			case "info":
				return `{"Host":{"CgroupVersion":"v2","Security":{"Rootless":true}}}`, nil
			case "ps":
				data, _ := json.Marshal(running)
				return string(data), nil
			case "image":
				if builds == 0 {
					return "", errors.New("podman image: exit status 125: Error: image not known")
				}
				return fmt.Sprintf("sha256:build%d", builds), nil
			case "build":
				builds++
				return "", nil
			case "container":
				return "", errors.New("Error: no such container")
			case "network":
				if cmd[1] == "inspect" {
					return p.id, nil
				}
				return "", nil
			case "run":
				runs++
				for i, a := range cmd {
					if a == "--label" && i+1 < len(cmd) && strings.HasPrefix(cmd[i+1], hashLabel+"=") {
						capturedHash = strings.TrimPrefix(cmd[i+1], hashLabel+"=")
					}
				}
				running = []container{{
					Names:  []string{p.container("app")},
					Labels: map[string]string{owner: p.id, serviceLabel: "app", hashLabel: capturedHash},
					State:  "running",
				}}
				return "cid", nil
			case "stop":
				return "", nil
			case "rm":
				removes++
				running = nil
				return "", nil
			}
			t.Fatalf("unexpected podman call: %v", args)
			return "", nil
		}}

		// First up builds missing image automatically.
		if err := run(t.Context(), b, []string{"-f", path, "up"}, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		if builds != 1 || runs != 1 {
			t.Fatalf("first up: builds=%d runs=%d", builds, runs)
		}

		// Second up without --build reuses existing image and container.
		if err := run(t.Context(), b, []string{"-f", path, "up"}, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		if builds != 1 || runs != 1 || removes != 0 {
			t.Fatalf("second up: builds=%d runs=%d removes=%d", builds, runs, removes)
		}

		// Third up with --build rebuilds image and replaces container due to new image ID.
		if err := run(t.Context(), b, []string{"-f", path, "up", "--build"}, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		if builds != 2 || removes != 1 || runs != 2 {
			t.Fatalf("up --build: builds=%d removes=%d runs=%d", builds, removes, runs)
		}
	})
}

func TestDownVolumesAndStopVM(t *testing.T) {
	path := fixture(t, `services:
  db:
    image: db:1
    volumes:
      - data:/var/lib/postgresql/data
volumes:
  data:
`)
	p, err := loadProject(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("down -v removes project volumes", func(t *testing.T) {
		var removedVols []string
		b := backend{mac: false, execute: func(_ context.Context, args ...string) (string, error) {
			cmd := args[1:]
			switch cmd[0] {
			case "info":
				return `{"Host":{"CgroupVersion":"v2","Security":{"Rootless":true}}}`, nil
			case "ps":
				return "[]", nil
			case "network":
				return "", errors.New("Error: no such network")
			case "volume":
				if cmd[1] == "inspect" {
					return p.id, nil
				}
				if cmd[1] == "rm" {
					removedVols = append(removedVols, cmd[2])
					return "", nil
				}
			}
			t.Fatalf("unexpected podman call: %v", args)
			return "", nil
		}}

		if err := run(t.Context(), b, []string{"-f", path, "down", "-v"}, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(removedVols, []string{p.volume("data")}) {
			t.Fatalf("removedVols=%v want %v", removedVols, []string{p.volume("data")})
		}
	})

	t.Run("down --stop-vm rejected on linux", func(t *testing.T) {
		b := backend{mac: false, execute: func(context.Context, ...string) (string, error) {
			t.Fatal("called backend on linux --stop-vm")
			return "", nil
		}}
		err := run(t.Context(), b, []string{"-f", path, "down", "--stop-vm"}, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "only supported on macOS") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("down --stop-vm stops idle VM and refuses when busy", func(t *testing.T) {
		active := ""
		stopped := false
		b := backend{mac: true, execute: func(_ context.Context, args ...string) (string, error) {
			if args[0] == "machine" && args[1] == "inspect" {
				return `[{"Name":"minic","State":"running","Rootful":false}]`, nil
			}
			if args[0] == "machine" && args[1] == "stop" {
				stopped = true
				return "", nil
			}
			cmd := args[2:]
			switch cmd[0] {
			case "info":
				return `{"Host":{"CgroupVersion":"v2","Security":{"Rootless":true}}}`, nil
			case "ps":
				if slices.Contains(cmd, "--all") {
					return "[]", nil
				}
				return active, nil
			case "network":
				return "", errors.New("Error: no such network")
			}
			t.Fatalf("unexpected podman call: %v", args)
			return "", nil
		}}

		if err := run(t.Context(), b, []string{"-f", path, "down", "--stop-vm"}, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		if !stopped {
			t.Fatal("expected machine stop to be called")
		}

		active = "other-project-app"
		stopped = false
		err := run(t.Context(), b, []string{"-f", path, "down", "--stop-vm"}, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "still has running containers") || stopped {
			t.Fatalf("expected busy VM error without stop, got err=%v stopped=%v", err, stopped)
		}
	})
}

func TestPullAndRestartCommands(t *testing.T) {
	path := fixture(t, `services:
  db:
    image: docker.io/library/postgres:17-alpine
  cache:
    image: docker.io/library/redis:7-alpine
  app:
    build: .
    image: localhost/app:local
    depends_on: [db]
`)
	p, err := loadProject(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("pull skips buildable services by default and validates unknown service", func(t *testing.T) {
		var pulled []string
		b := backend{mac: false, execute: func(_ context.Context, args ...string) (string, error) {
			cmd := args[1:]
			switch cmd[0] {
			case "info":
				return `{"Host":{"CgroupVersion":"v2","Security":{"Rootless":true}}}`, nil
			case "pull":
				pulled = append(pulled, cmd[1])
				return "", nil
			}
			t.Fatalf("unexpected podman call: %v", args)
			return "", nil
		}}

		if err := run(t.Context(), b, []string{"-f", path, "pull", "nope"}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), `unknown service "nope"`) {
			t.Fatalf("expected unknown service error, got %v", err)
		}

		var out bytes.Buffer
		if err := run(t.Context(), b, []string{"-f", path, "pull"}, &out); err != nil {
			t.Fatal(err)
		}
		want := []string{"docker.io/library/postgres:17-alpine", "docker.io/library/redis:7-alpine"}
		if !slices.Equal(pulled, want) {
			t.Fatalf("pulled=%v want %v", pulled, want)
		}
		if !strings.Contains(out.String(), "Pulled db (docker.io/library/postgres:17-alpine).") {
			t.Fatalf("unexpected output: %q", out.String())
		}
	})

	t.Run("restart restarts target or all services and errors if container missing", func(t *testing.T) {
		rows, _ := json.Marshal([]container{
			{Names: []string{p.container("db")}, Labels: map[string]string{owner: p.id, serviceLabel: "db"}, State: "running"},
			{Names: []string{p.container("app")}, Labels: map[string]string{owner: p.id, serviceLabel: "app"}, State: "running"},
		})
		var restarted []string
		b := backend{mac: false, execute: func(_ context.Context, args ...string) (string, error) {
			cmd := args[1:]
			switch cmd[0] {
			case "info":
				return `{"Host":{"CgroupVersion":"v2","Security":{"Rootless":true}}}`, nil
			case "ps":
				return string(rows), nil
			case "restart":
				restarted = append(restarted, cmd[1])
				return "", nil
			}
			t.Fatalf("unexpected podman call: %v", args)
			return "", nil
		}}

		var out bytes.Buffer
		if err := run(t.Context(), b, []string{"-f", path, "restart", "app"}, &out); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(restarted, []string{p.container("app")}) || !strings.Contains(out.String(), "Restarted app.") {
			t.Fatalf("restarted=%v out=%q", restarted, out.String())
		}

		if err := run(t.Context(), b, []string{"-f", path, "restart", "cache"}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "has no container") {
			t.Fatalf("expected missing container error, got %v", err)
		}
	})
}

func TestQualifyImageAndPull(t *testing.T) {
	cases := []struct{ in, want string }{
		{"postgres:17-alpine", "docker.io/library/postgres:17-alpine"},
		{"redis", "docker.io/library/redis"},
		{"bitnami/postgresql:16", "docker.io/bitnami/postgresql:16"},
		{"docker.io/library/postgres:17-alpine", "docker.io/library/postgres:17-alpine"},
		{"ghcr.io/org/app:1", "ghcr.io/org/app:1"},
		{"localhost/fundar:local", "localhost/fundar:local"},
		{"registry.local:5000/app:1", "registry.local:5000/app:1"},
	}
	for _, tc := range cases {
		if got := qualifyImage(tc.in); got != tc.want {
			t.Errorf("qualifyImage(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	var pulled string
	pulledOnce := false
	b := backend{execute: func(_ context.Context, args ...string) (string, error) {
		cmd := args[1:]
		switch cmd[0] {
		case "image":
			ref := cmd[len(cmd)-1]
			if !pulledOnce {
				return "", errors.New("Error: image not known")
			}
			if ref != "docker.io/library/postgres:17-alpine" {
				t.Fatalf("expected qualified inspect after pull, got %q", ref)
			}
			return "sha256:pg17", nil
		case "pull":
			pulled = cmd[1]
			pulledOnce = true
			return "", nil
		}
		t.Fatalf("unexpected podman call: %v", args)
		return "", nil
	}}
	id, err := b.image(t.Context(), "postgres:17-alpine")
	if err != nil {
		t.Fatal(err)
	}
	if pulled != "docker.io/library/postgres:17-alpine" || id != "sha256:pg17" {
		t.Fatalf("pulled=%q id=%q", pulled, id)
	}
}

func TestDoctorDetailedOutput(t *testing.T) {
	path := fixture(t, `name: demo
services:
  db:
    image: docker.io/library/postgres:17-alpine
  app:
    build: .
    image: localhost/demo-app:local
`)

	t.Run("macOS running VM reports resources and image cache status", func(t *testing.T) {
		if runtime.GOARCH != "arm64" {
			t.Skip("macOS doctor test requires arm64")
		}
		b := backend{mac: true, execute: func(_ context.Context, args ...string) (string, error) {
			switch args[0] {
			case "--version":
				return "podman version 5.0", nil
			case "machine":
				return `[{"Name":"minic","State":"running","Rootful":false,"Resources":{"CPUs":1,"Memory":1024}}]`, nil
			case "--connection":
				switch args[2] {
				case "info":
					return `{"Host":{"CgroupVersion":"v2","Security":{"Rootless":true}}}`, nil
				case "image":
					if args[len(args)-1] == "docker.io/library/postgres:17-alpine" {
						return "sha256:pg", nil
					}
					return "", errors.New("Error: image not known")
				}
			}
			t.Fatalf("unexpected podman call: %v", args)
			return "", nil
		}}

		var out bytes.Buffer
		if err := run(t.Context(), b, []string{"-f", path, "doctor"}, &out); err != nil {
			t.Fatal(err)
		}
		got := out.String()
		for _, want := range []string{
			"Project demo and Podman prerequisites checked.",
			"VM: minic (running, 1 vCPU, 1024 MiB)",
			"Engine: rootless Podman (cgroup v2)",
			"Service db: docker.io/library/postgres:17-alpine [cached]",
			"Service app: localhost/demo-app:local [missing (will build)]",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("expected %q in doctor output:\n%s", want, got)
			}
		}
	})

	t.Run("macOS stopped VM reports state without probing engine", func(t *testing.T) {
		if runtime.GOARCH != "arm64" {
			t.Skip("macOS doctor test requires arm64")
		}
		b := backend{mac: true, execute: func(_ context.Context, args ...string) (string, error) {
			switch args[0] {
			case "--version":
				return "podman version 5.0", nil
			case "machine":
				return `[{"Name":"minic","State":"stopped","Rootful":false,"Resources":{"CPUs":2,"Memory":2048}}]`, nil
			}
			t.Fatalf("unexpected podman call for stopped VM: %v", args)
			return "", nil
		}}

		var out bytes.Buffer
		if err := run(t.Context(), b, []string{"-f", path, "doctor"}, &out); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "VM: minic (stopped, 2 vCPU, 2048 MiB)") {
			t.Fatalf("unexpected output:\n%s", out.String())
		}
	})
}
