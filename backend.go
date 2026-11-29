package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const machine = "minic"
const owner = "io.minic.project"
const serviceLabel = "io.minic.service"
const hashLabel = "io.minic.config"

type backend struct {
	mac     bool
	execute func(context.Context, ...string) (string, error)
	timing  *startupTiming
}

func podman(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "podman", args...)
	cmd.WaitDelay = 5 * time.Second
	// Keep ambient Podman settings from redirecting this CLI to another host.
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		switch key {
		case "CONTAINER_HOST", "CONTAINER_CONNECTION", "PODMAN_CONNECTIONS_CONF":
		default:
			cmd.Env = append(cmd.Env, item)
		}
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	action := args[0]
	switch action {
	case "--connection":
		action = args[2]
	case "--remote=false":
		action = args[1]
	}
	if action == "pull" || action == "machine" && len(args) > 1 && args[1] == "init" {
		cmd.Stderr = io.MultiWriter(&stderr, os.Stderr)
	}
	output, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("podman %s: %w", action, ctx.Err())
		}
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			return "", fmt.Errorf("podman %s: %w", action, err)
		}
		// Create arguments may contain environment secrets. Keep backend output
		// for diagnosis without including the argument vector.
		return "", fmt.Errorf("podman %s: %w: %s", action, err, message)
	}
	if action == "logs" {
		output = append(output, stderr.Bytes()...)
	}
	return strings.TrimSpace(string(output)), nil
}

func (b backend) run(ctx context.Context, args ...string) (string, error) {
	if b.mac {
		args = append([]string{"--connection", machine}, args...)
	} else {
		args = append([]string{"--remote=false"}, args...)
	}
	return b.execute(ctx, args...)
}

func lock(name string, exclusive bool) (func(), error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return nil, err
	}
	dir = filepath.Join(dir, "minic", "locks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	mode := syscall.LOCK_SH
	if exclusive {
		mode = syscall.LOCK_EX
	}
	if err := syscall.Flock(int(file.Fd()), mode|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, fmt.Errorf("%s is busy: %w", name, err)
	}
	return func() { file.Close() }, nil
}

type machineInfo struct {
	Name, State string
	Rootful     bool
}

func (b backend) machineInfo(ctx context.Context) (machineInfo, error) {
	out, err := b.execute(ctx, "machine", "list", "--format", "json")
	if err != nil {
		return machineInfo{}, err
	}
	var machines []struct {
		Name              string
		Running, Starting bool
	}
	if err := json.Unmarshal([]byte(out), &machines); err != nil {
		return machineInfo{}, err
	}
	for _, item := range machines {
		if item.Name != machine {
			continue
		}
		out, err := b.execute(ctx, "machine", "inspect", machine)
		if err != nil {
			return machineInfo{}, err
		}
		var info []machineInfo
		if err := json.Unmarshal([]byte(out), &info); err != nil {
			return machineInfo{}, err
		}
		if len(info) != 1 {
			return machineInfo{}, fmt.Errorf("unexpected Podman machine inspect output")
		}
		return info[0], nil
	}
	return machineInfo{}, nil
}

func (b backend) startVM(ctx context.Context, cpus, ram int) error {
	if runtime.GOARCH != "arm64" {
		return fmt.Errorf("local VM support requires Apple Silicon")
	}
	info, err := b.machineInfo(ctx)
	if err != nil {
		return err
	}
	if info.Name == "" {
		_, err = b.execute(ctx, "machine", "init", "--provider", "applehv", "--rootful=false", "--cpus", strconv.Itoa(cpus), "--memory", strconv.Itoa(ram), machine)
		if err != nil {
			return err
		}
	} else {
		if info.Rootful {
			return fmt.Errorf("machine %q is configured rootful", machine)
		}
	}
	if !strings.EqualFold(info.State, "running") {
		startCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		if _, err := b.execute(startCtx, "machine", "start", "--update-connection=false", machine); err != nil {
			return fmt.Errorf("start %s guest: %w", machine, err)
		}
	}
	if err := b.checkEngine(ctx); err != nil {
		return fmt.Errorf("%s guest is not ready; inspect it with podman machine inspect %s: %w", machine, machine, err)
	}
	return nil
}

func (b backend) check(ctx context.Context) error {
	if b.mac && runtime.GOARCH != "arm64" {
		return fmt.Errorf("local VM support requires Apple Silicon")
	}
	if _, err := b.execute(ctx, "--version"); err != nil {
		return err
	}
	if b.mac {
		return nil
	}
	return b.checkEngine(ctx)
}

func (b backend) checkEngine(ctx context.Context) error {
	out, err := b.run(ctx, "info", "--format", "json")
	if err != nil {
		return err
	}
	var engine struct {
		Host struct {
			CgroupVersion string
			Security      struct{ Rootless bool }
		}
	}
	if err := json.Unmarshal([]byte(out), &engine); err != nil {
		return fmt.Errorf("read Podman info: %w", err)
	}
	if !engine.Host.Security.Rootless || engine.Host.CgroupVersion != "v2" {
		return fmt.Errorf("minic requires rootless Podman with cgroup v2 (rootless=%t, cgroups=%q)", engine.Host.Security.Rootless, engine.Host.CgroupVersion)
	}
	return nil
}

func (b backend) exists(ctx context.Context, kind, name string) (bool, error) {
	_, err := b.run(ctx, kind, "exists", name)
	if err == nil {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

func (b backend) owned(ctx context.Context, kind, name, id string) (bool, error) {
	exists, err := b.exists(ctx, kind, name)
	if !exists || err != nil {
		return exists, err
	}
	format := "{{index .Labels \"" + owner + "\"}}"
	if kind == "container" {
		format = "{{index .Config.Labels \"" + owner + "\"}}"
	}
	out, err := b.run(ctx, kind, "inspect", "--format", format, name)
	if err != nil {
		return false, err
	}
	if out != id {
		return false, fmt.Errorf("%s %s is not owned by this project", kind, name)
	}
	return true, nil
}
