package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"
)

const usage = "usage: minic [-f compose.yaml] [--timing] {doctor|up|down|ps|logs [service]|deploy|vm start|vm stop|vm status}"

func run(ctx context.Context, b backend, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("minic", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() { fmt.Fprintln(out, usage) }
	file := flags.String("f", "compose.yaml", "Compose file")
	showTiming := flags.Bool("timing", false, "report startup timings for up")
	if err := flags.Parse(args); err != nil {
		return err
	}
	args = flags.Args()
	if len(args) == 0 {
		return errors.New(usage)
	}
	if *showTiming && args[0] != "up" {
		return errors.New("--timing applies to up")
	}
	if args[0] == "vm" {
		return runVM(ctx, b, args[1:], out)
	}
	command := args[0]
	switch command {
	case "doctor", "up", "down", "ps", "deploy", "logs":
	default:
		return errors.New(usage)
	}
	if (command == "logs" && len(args) > 2) || (command != "logs" && len(args) > 1) {
		return errors.New(usage)
	}
	if command == "deploy" && b.mac {
		return errors.New("deploy is available on Linux")
	}
	if *showTiming {
		timing := &startupTiming{started: time.Now()}
		b.timing = timing
		execute := b.execute
		b.execute = func(ctx context.Context, args ...string) (string, error) {
			start := time.Now()
			result, err := execute(ctx, args...)
			timing.podman += time.Since(start)
			timing.calls++
			return result, err
		}
		defer timing.report(out)
	}
	parseStarted := time.Now()
	p, err := loadProject(ctx, *file)
	if b.timing != nil {
		b.timing.config = time.Since(parseStarted)
	}
	if err != nil {
		return fmt.Errorf("Compose project: %w", err)
	}
	if command == "doctor" {
		if err := b.check(ctx); err != nil {
			return err
		}
		if b.mac {
			info, err := b.machineInfo(ctx)
			if err != nil {
				return err
			}
			if info.Rootful {
				return fmt.Errorf("machine %q is configured rootful", machine)
			}
			if strings.EqualFold(info.State, "running") {
				if err := b.checkEngine(ctx); err != nil {
					return err
				}
			}
		}
		fmt.Fprintf(out, "Project %s and Podman prerequisites checked.\n", p.id)
		return nil
	}
	if command == "logs" && len(args) == 2 {
		if _, ok := p.Services[args[1]]; !ok {
			return fmt.Errorf("unknown service %q", args[1])
		}
	}
	if b.mac {
		release, err := lock("vm", command == "up")
		if err != nil {
			return err
		}
		defer release()
		if command == "up" {
			vmStarted := time.Now()
			err := b.startVM(ctx, 2, 2048)
			if b.timing != nil {
				b.timing.vm = time.Since(vmStarted)
			}
			if err != nil {
				return err
			}
		} else {
			info, err := b.machineInfo(ctx)
			if err != nil {
				return err
			}
			if !strings.EqualFold(info.State, "running") {
				if command == "logs" {
					return errors.New("minic VM is stopped")
				}
				fmt.Fprintln(out, "minic VM is stopped.")
				return nil
			}
		}
	}
	if !b.mac || command != "up" {
		engineStarted := time.Now()
		err := b.checkEngine(ctx)
		if b.timing != nil {
			b.timing.vm = time.Since(engineStarted)
		}
		if err != nil {
			return err
		}
	}
	release, err := lock(p.id, true)
	if err != nil {
		return err
	}
	defer release()
	return runProject(ctx, b, p, command, args[1:], out)
}

type startupTiming struct {
	started                    time.Time
	config, vm, health, podman time.Duration
	calls                      int
}

func (t *startupTiming) report(out io.Writer) {
	fmt.Fprintf(out, "Startup timing (overlapping phases)\n  Total: %v\n  Compose config: %v\n  VM and engine check: %v\n  Podman calls: %d in %v\n  Dependency health waits: %v\n",
		time.Since(t.started).Round(time.Millisecond), t.config.Round(time.Millisecond), t.vm.Round(time.Millisecond),
		t.calls, t.podman.Round(time.Millisecond), t.health.Round(time.Millisecond))
}

func runProject(ctx context.Context, b backend, p *project, command string, args []string, out io.Writer) error {
	switch command {
	case "up":
		if err := ensureInteractive(b, p); err != nil {
			return err
		}
		if err := b.up(ctx, p); err != nil {
			return err
		}
		fmt.Fprintf(out, "Project %s started.\n", p.id)
	case "down":
		if !b.mac {
			if err := undeploy(ctx, p); err != nil {
				return err
			}
		}
		return b.down(ctx, p)
	case "ps":
		rows, err := b.containers(ctx, p)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, "SERVICE\tSTATUS")
		for _, row := range rows {
			fmt.Fprintf(out, "%s\t%s\n", row.Labels[serviceLabel], row.Status)
		}
	case "logs":
		rows, err := b.containers(ctx, p)
		if err != nil {
			return err
		}
		found := false
		for _, row := range rows {
			name := row.Labels[serviceLabel]
			if len(row.Names) == 0 || (len(args) > 0 && args[0] != name) {
				continue
			}
			logs, err := b.run(ctx, "logs", "--tail", "200", row.Names[0])
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "== %s ==\n%s\n", name, logs)
			found = true
		}
		if !found {
			return errors.New("no matching project containers")
		}
	case "deploy":
		return deploy(ctx, b, p, out)
	}
	return nil
}

func runVM(ctx context.Context, b backend, args []string, out io.Writer) error {
	if !b.mac || runtime.GOARCH != "arm64" {
		return errors.New("vm commands require macOS on Apple Silicon")
	}
	if len(args) == 0 {
		return errors.New(usage)
	}
	flags := flag.NewFlagSet("vm "+args[0], flag.ContinueOnError)
	flags.SetOutput(out)
	cpus, ram, force := 2, 2048, false
	switch args[0] {
	case "start":
		flags.IntVar(&cpus, "cpus", cpus, "guest CPU count on first initialization")
		flags.IntVar(&ram, "memory", ram, "guest memory in MiB on first initialization")
	case "stop":
		flags.BoolVar(&force, "force", false, "stop even when containers are running")
	case "status":
	default:
		return errors.New(usage)
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 || cpus < 1 || ram < 512 {
		return errors.New("invalid VM arguments")
	}
	release, err := lock("vm", args[0] != "status")
	if err != nil {
		return err
	}
	defer release()
	switch args[0] {
	case "start":
		return b.startVM(ctx, cpus, ram)
	case "status":
		info, err := b.machineInfo(ctx)
		if err != nil {
			return err
		}
		if info.Name == "" {
			fmt.Fprintln(out, "not initialized")
		} else {
			fmt.Fprintln(out, info.State)
		}
	case "stop":
		info, err := b.machineInfo(ctx)
		if err != nil || !strings.EqualFold(info.State, "running") {
			return err
		}
		if !force {
			active, err := b.run(ctx, "ps", "--format", "{{.Names}}")
			if err != nil {
				return err
			}
			if active != "" {
				return errors.New("VM has running containers; stop those projects or pass --force")
			}
		}
		_, err = b.execute(ctx, "machine", "stop", machine)
		return err
	}
	return nil
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, backend{mac: runtime.GOOS == "darwin", execute: podman}, os.Args[1:], os.Stdout); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "minic:", err)
		os.Exit(1)
	}
}
