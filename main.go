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
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

var version = "dev"

const usage = "usage: minic [-f compose.yaml] [--timing] {doctor|build [service...]|pull [service...]|up [--build]|restart [service...]|down [-v|--volumes] [--stop-vm]|ps|logs [--tail N] [--follow] [service]|exec [-T] [-u user] [-w dir] <service> <cmd...>|deploy|tui|vm start|vm stop|vm status|vm config|vm watch|version}"

func run(ctx context.Context, b backend, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("minic", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() { fmt.Fprintln(out, usage) }
	file := "compose.yaml"
	showTiming := false
	showVersion := false
	flags.StringVar(&file, "f", file, "Compose file")
	flags.BoolVar(&showTiming, "timing", false, "report startup timings for up")
	flags.BoolVar(&showVersion, "version", false, "print minic version")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if showVersion {
		fmt.Fprintf(out, "minic %s\n", version)
		return nil
	}
	args = flags.Args()
	if len(args) == 0 {
		return errors.New(usage)
	}
	if args[0] == "version" {
		if len(args) > 1 {
			return errors.New(usage)
		}
		fmt.Fprintf(out, "minic %s\n", version)
		return nil
	}
	if args[0] == "vm" {
		if showTiming {
			return errors.New("--timing applies to up")
		}
		return runVM(ctx, b, args[1:], out)
	}
	command := args[0]
	switch command {
	case "doctor", "build", "pull", "up", "restart", "down", "ps", "deploy", "logs", "exec", "tui":
	default:
		return errors.New(usage)
	}
	subFlags := flag.NewFlagSet("minic "+command, flag.ContinueOnError)
	subFlags.SetOutput(out)
	subFlags.Usage = func() { fmt.Fprintln(out, usage) }
	subFlags.StringVar(&file, "f", file, "Compose file")
	tailLines := 200
	follow := false
	buildOnUp := false
	removeVolumes := false
	stopVM := false
	var execOpts execOptions
	if command == "up" {
		subFlags.BoolVar(&showTiming, "timing", showTiming, "report startup timings for up")
		subFlags.BoolVar(&buildOnUp, "build", false, "build images before starting containers")
	}
	if command == "down" {
		subFlags.BoolVar(&removeVolumes, "v", false, "remove named volumes declared in the Compose file")
		subFlags.BoolVar(&removeVolumes, "volumes", false, "remove named volumes declared in the Compose file")
		subFlags.BoolVar(&stopVM, "stop-vm", false, "stop the macOS minic VM after tearing down if idle")
	}
	if command == "logs" {
		subFlags.BoolVar(&follow, "follow", false, "follow logs for one service")
		subFlags.IntVar(&tailLines, "tail", tailLines, "number of lines to show from the end of logs")
	}
	if command == "exec" {
		subFlags.BoolVar(&execOpts.noTTY, "T", false, "disable pseudo-TTY allocation")
		subFlags.StringVar(&execOpts.user, "u", "", "run command as this user")
		subFlags.StringVar(&execOpts.user, "user", "", "run command as this user")
		subFlags.StringVar(&execOpts.workdir, "w", "", "working directory inside the container")
		subFlags.StringVar(&execOpts.workdir, "workdir", "", "working directory inside the container")
	}
	if err := subFlags.Parse(args[1:]); err != nil {
		return err
	}
	subArgs := subFlags.Args()
	if showTiming && command != "up" {
		return errors.New("--timing applies to up")
	}
	if command == "logs" && tailLines < 1 {
		return errors.New("--tail must be at least 1")
	}
	if command == "exec" && len(subArgs) < 2 {
		return errors.New("exec requires a service and command")
	}
	if (command == "logs" && len(subArgs) > 1) || (command != "logs" && command != "build" && command != "pull" && command != "restart" && command != "exec" && len(subArgs) > 0) {
		return errors.New(usage)
	}
	if command == "tui" {
		return openDashboard(ctx, b, file, out)
	}
	if command == "deploy" && b.mac {
		return errors.New("deploy is available on Linux")
	}
	if command == "down" && stopVM && !b.mac {
		return errors.New("--stop-vm is only supported on macOS")
	}
	if showTiming {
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
	p, err := loadProject(ctx, file)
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
		engineReady := !b.mac
		var info machineInfo
		if b.mac {
			var err error
			info, err = b.machineInfo(ctx)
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
				engineReady = true
			}
		}
		fmt.Fprintf(out, "Project %s and Podman prerequisites checked.\n", p.id)
		if b.mac {
			switch {
			case info.Name == "":
				fmt.Fprintln(out, "  VM: not initialized (starts on demand with minic up)")
			case info.Resources.CPUs > 0 && info.Resources.Memory > 0:
				fmt.Fprintf(out, "  VM: %s (%s, %d vCPU, %d MiB)\n", info.Name, info.State, info.Resources.CPUs, info.Resources.Memory)
			default:
				fmt.Fprintf(out, "  VM: %s (%s)\n", info.Name, info.State)
			}
		}
		if engineReady {
			fmt.Fprintln(out, "  Engine: rootless Podman (cgroup v2)")
			for _, name := range p.order {
				s := p.Services[name]
				status := "cached"
				if _, err := b.run(ctx, "image", "inspect", "--format", "{{.Id}}", s.Image); err != nil {
					if isNotFound(err, "image") && s.Build == nil {
						if qualified := qualifyImage(s.Image); qualified != s.Image {
							_, err = b.run(ctx, "image", "inspect", "--format", "{{.Id}}", qualified)
						}
					}
					if err != nil {
						if isNotFound(err, "image") {
							if s.Build != nil {
								status = "missing (will build)"
							} else {
								status = "missing (will pull)"
							}
						} else {
							status = "unknown"
						}
					}
				}
				fmt.Fprintf(out, "  Service %s: %s [%s]\n", name, s.Image, status)
			}
		}
		return nil
	}
	if command == "build" {
		for _, name := range subArgs {
			s, ok := p.Services[name]
			if !ok {
				return fmt.Errorf("unknown service %q", name)
			}
			if s.Build == nil {
				return fmt.Errorf("service %q does not define a build", name)
			}
		}
	}
	if command == "pull" || command == "restart" {
		for _, name := range subArgs {
			if _, ok := p.Services[name]; !ok {
				return fmt.Errorf("unknown service %q", name)
			}
		}
	}
	if command == "logs" && len(subArgs) == 1 {
		if _, ok := p.Services[subArgs[0]]; !ok {
			return fmt.Errorf("unknown service %q", subArgs[0])
		}
	}
	if command == "exec" {
		if _, ok := p.Services[subArgs[0]]; !ok {
			return fmt.Errorf("unknown service %q", subArgs[0])
		}
		if b.mac {
			info, err := b.machineInfo(ctx)
			if err != nil {
				return err
			}
			if !strings.EqualFold(info.State, "running") {
				return errors.New("minic VM is stopped")
			}
		}
		if err := b.checkEngine(ctx); err != nil {
			return err
		}
		return b.execService(ctx, p, subArgs[0], subArgs[1:], execOpts, os.Stdin, out, os.Stderr)
	}
	if follow {
		if len(subArgs) != 1 {
			return errors.New("--follow requires one service name")
		}
		if b.mac {
			info, err := b.machineInfo(ctx)
			if err != nil {
				return err
			}
			if !strings.EqualFold(info.State, "running") {
				return errors.New("minic VM is stopped")
			}
		}
		if err := b.checkEngine(ctx); err != nil {
			return err
		}
		return b.followProjectLogs(ctx, p, subArgs[0], tailLines, out)
	}
	needsVM := command == "up" || command == "build" || command == "pull"
	if b.mac {
		release, err := lock("vm", needsVM || (command == "down" && stopVM))
		if err != nil {
			return err
		}
		defer release()
		if needsVM {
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
				if command == "logs" || command == "restart" {
					return errors.New("minic VM is stopped")
				}
				fmt.Fprintln(out, "minic VM is stopped.")
				return nil
			}
		}
	}
	if !b.mac || !needsVM {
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
	return runProject(ctx, b, p, command, subArgs, tailLines, buildOnUp, removeVolumes, stopVM, out)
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

func runProject(ctx context.Context, b backend, p *project, command string, args []string, tailLines int, buildOnUp, removeVolumes, stopVM bool, out io.Writer) error {
	switch command {
	case "build":
		return b.buildServices(ctx, p, args, out)
	case "pull":
		return b.pullServices(ctx, p, args, out)
	case "restart":
		if err := ensureInteractive(b, p); err != nil {
			return err
		}
		return b.restartServices(ctx, p, args, out)
	case "up":
		if err := ensureInteractive(b, p); err != nil {
			return err
		}
		if err := b.upWithOptions(ctx, p, buildOnUp); err != nil {
			return err
		}
		b.maybeSpawnIdleWatcher()
		fmt.Fprintf(out, "Project %s started.\n", p.id)
	case "down":
		if !b.mac {
			if err := undeploy(ctx, p); err != nil {
				return err
			}
		}
		if err := b.downWithOptions(ctx, p, removeVolumes); err != nil {
			return err
		}
		if stopVM && b.mac {
			active, err := b.run(ctx, "ps", "--format", "{{.Names}}")
			if err != nil {
				return err
			}
			if active != "" {
				return errors.New("project stopped, but VM still has running containers; stop those projects or run minic vm stop --force")
			}
			_, err = b.execute(ctx, "machine", "stop", machine)
			return err
		}
		b.maybeSpawnIdleWatcher()
		return nil
	case "ps":
		rows, err := b.containers(ctx, p)
		if err != nil {
			return err
		}
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "SERVICE\tSTATUS")
		for _, row := range rows {
			fmt.Fprintf(w, "%s\t%s\n", row.Labels[serviceLabel], row.Status)
		}
		return w.Flush()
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
			logs, err := b.run(ctx, "logs", "--tail", strconv.Itoa(tailLines), row.Names[0])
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
	var idleTimeoutStr, watchTimeoutStr string
	watchInterval := 30 * time.Second
	switch args[0] {
	case "start":
		flags.IntVar(&cpus, "cpus", cpus, "guest CPU count on first initialization")
		flags.IntVar(&ram, "memory", ram, "guest memory in MiB on first initialization")
	case "stop":
		flags.BoolVar(&force, "force", false, "stop even when containers are running")
	case "status":
	case "config":
		flags.StringVar(&idleTimeoutStr, "idle-timeout", "", "auto-stop the VM after this idle duration (e.g. 30m, or off)")
	case "watch":
		flags.StringVar(&watchTimeoutStr, "timeout", "", "idle duration before stopping the VM")
		flags.DurationVar(&watchInterval, "interval", watchInterval, "poll interval for idle checks")
	default:
		return errors.New(usage)
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 || cpus < 1 || ram < 512 {
		return errors.New("invalid VM arguments")
	}
	if args[0] == "config" {
		setIdle := false
		flags.Visit(func(f *flag.Flag) {
			if f.Name == "idle-timeout" {
				setIdle = true
			}
		})
		cfg, err := loadVMConfig()
		if err != nil {
			return err
		}
		if setIdle {
			d, err := parseIdleTimeout(idleTimeoutStr)
			if err != nil {
				return err
			}
			if d == 0 {
				cfg.IdleTimeout = ""
			} else {
				cfg.IdleTimeout = d.String()
			}
			if err := saveVMConfig(cfg); err != nil {
				return err
			}
		}
		display := cfg.IdleTimeout
		if display == "" {
			display = "off"
		}
		fmt.Fprintf(out, "idle_timeout: %s\n", display)
		return nil
	}
	if args[0] == "watch" {
		var timeout time.Duration
		if watchTimeoutStr != "" {
			var err error
			timeout, err = parseIdleTimeout(watchTimeoutStr)
			if err != nil {
				return err
			}
		} else {
			cfg, err := loadVMConfig()
			if err != nil {
				return err
			}
			timeout, err = parseIdleTimeout(cfg.IdleTimeout)
			if err != nil {
				return err
			}
		}
		if timeout <= 0 {
			return nil
		}
		release, err := lock("vm-idle", true)
		if err != nil {
			return nil
		}
		defer release()
		return b.watchVMIdle(ctx, timeout, watchInterval)
	}
	release, err := lock("vm", args[0] != "status")
	if err != nil {
		return err
	}
	defer release()
	switch args[0] {
	case "start":
		if err := b.startVM(ctx, cpus, ram); err != nil {
			return err
		}
		b.maybeSpawnIdleWatcher()
		return nil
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
	if err := run(ctx, backend{mac: runtime.GOOS == "darwin", autoWatch: true, execute: podman}, os.Args[1:], os.Stdout); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "minic:", err)
		os.Exit(1)
	}
}
