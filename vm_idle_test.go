package main

import (
	"bytes"
	"context"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestVMConfigAndIdleTimeoutParsing(t *testing.T) {
	origDir := vmConfigDir
	tmp := t.TempDir()
	vmConfigDir = func() (string, error) { return tmp, nil }
	t.Cleanup(func() { vmConfigDir = origDir })

	if d, err := parseIdleTimeout("off"); err != nil || d != 0 {
		t.Fatalf("off: d=%v err=%v", d, err)
	}
	if d, err := parseIdleTimeout("15m"); err != nil || d != 15*time.Minute {
		t.Fatalf("15m: d=%v err=%v", d, err)
	}
	if _, err := parseIdleTimeout("-5m"); err == nil {
		t.Fatal("expected error for negative duration")
	}

	if runtime.GOARCH != "arm64" {
		t.Skip("vm config CLI test requires arm64")
	}
	b := backend{mac: true}
	var out bytes.Buffer
	if err := run(t.Context(), b, []string{"vm", "config"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "idle_timeout: off") {
		t.Fatalf("unexpected default config output: %q", out.String())
	}

	out.Reset()
	if err := run(t.Context(), b, []string{"vm", "config", "--idle-timeout", "20m"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "idle_timeout: 20m0s") {
		t.Fatalf("unexpected updated output: %q", out.String())
	}

	cfg, err := loadVMConfig()
	if err != nil || cfg.IdleTimeout != "20m0s" {
		t.Fatalf("persisted cfg=%+v err=%v", cfg, err)
	}

	out.Reset()
	if err := run(t.Context(), b, []string{"vm", "config", "--idle-timeout", "off"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "idle_timeout: off") {
		t.Fatalf("unexpected disabled output: %q", out.String())
	}
}

func TestWatchVMIdleStopsAfterTimeout(t *testing.T) {
	polls := 0
	stopped := false
	b := backend{mac: true, execute: func(_ context.Context, args ...string) (string, error) {
		if args[0] == "machine" && args[1] == "inspect" {
			return `[{"Name":"minic","State":"running","Rootful":false}]`, nil
		}
		if args[0] == "machine" && args[1] == "stop" {
			stopped = true
			return "", nil
		}
		if args[0] == "--connection" && args[2] == "ps" {
			polls++
			// First poll has a running container, then becomes idle.
			if polls == 1 {
				return "fundar-app", nil
			}
			return "", nil
		}
		t.Fatalf("unexpected podman call: %v", args)
		return "", nil
	}}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := b.watchVMIdle(ctx, 30*time.Millisecond, 10*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if !stopped {
		t.Fatal("expected idle watcher to stop VM once idle timeout elapsed")
	}
}

func TestWatchVMIdleExitsWhenVMAlreadyStopped(t *testing.T) {
	b := backend{mac: true, execute: func(_ context.Context, args ...string) (string, error) {
		if args[0] == "machine" && args[1] == "inspect" {
			return `[{"Name":"minic","State":"stopped","Rootful":false}]`, nil
		}
		t.Fatalf("unexpected podman call: %v", args)
		return "", nil
	}}
	if err := b.watchVMIdle(t.Context(), 50*time.Millisecond, 10*time.Millisecond); err != nil {
		t.Fatal(err)
	}
}
