package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type vmConfig struct {
	IdleTimeout string `json:"idle_timeout,omitempty"`
}

var vmConfigDir = os.UserConfigDir

func vmConfigPath() (string, error) {
	dir, err := vmConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "minic", "vm.json"), nil
}

func loadVMConfig() (vmConfig, error) {
	path, err := vmConfigPath()
	if err != nil {
		return vmConfig{}, err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return vmConfig{}, nil
	}
	if err != nil {
		return vmConfig{}, err
	}
	var cfg vmConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return vmConfig{}, fmt.Errorf("read %s: %w", path, err)
	}
	return cfg, nil
}

func saveVMConfig(cfg vmConfig) error {
	path, err := vmConfigPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0600)
}

func parseIdleTimeout(raw string) (time.Duration, error) {
	s := strings.TrimSpace(strings.ToLower(raw))
	switch s {
	case "", "0", "off", "disabled":
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid idle timeout %q (use a Go duration like 30m, or off)", raw)
	}
	return d, nil
}

func (b backend) watchVMIdle(ctx context.Context, timeout, interval time.Duration) error {
	if timeout <= 0 {
		return nil
	}
	if interval <= 0 {
		interval = 30 * time.Second
	}
	if interval > timeout {
		interval = timeout
	}
	var idleSince time.Time
	check := func() (bool, error) {
		info, err := b.machineInfo(ctx)
		if err != nil {
			return false, err
		}
		if !strings.EqualFold(info.State, "running") {
			return true, nil
		}
		active, err := b.run(ctx, "ps", "--format", "{{.Names}}")
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(active) != "" {
			idleSince = time.Time{}
			return false, nil
		}
		now := time.Now()
		if idleSince.IsZero() {
			idleSince = now
			return false, nil
		}
		if now.Sub(idleSince) < timeout {
			return false, nil
		}
		release, err := lock("vm", true)
		if err != nil {
			// Another minic operation holds the VM lock; retry on the next tick.
			return false, nil
		}
		defer release()
		active, err = b.run(ctx, "ps", "--format", "{{.Names}}")
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(active) != "" {
			idleSince = time.Time{}
			return false, nil
		}
		if _, err := b.execute(ctx, "machine", "stop", machine); err != nil {
			return false, err
		}
		return true, nil
	}

	if done, err := check(); err != nil || done {
		return err
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil
			}
			return ctx.Err()
		case <-ticker.C:
			if done, err := check(); err != nil || done {
				return err
			}
		}
	}
}

var spawnIdleWatcher = startDetachedIdleWatcher

func startDetachedIdleWatcher(timeout time.Duration) {
	if timeout <= 0 {
		return
	}
	release, err := lock("vm-idle", true)
	if err != nil {
		// Another idle watcher is already active.
		return
	}
	release()
	exe, err := os.Executable()
	if err != nil {
		return
	}
	cmd := exec.Command(exe, "vm", "watch", "--timeout", timeout.String())
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	_ = cmd.Start()
}

func (b backend) maybeSpawnIdleWatcher() {
	if !b.mac || !b.autoWatch {
		return
	}
	cfg, err := loadVMConfig()
	if err != nil || cfg.IdleTimeout == "" {
		return
	}
	timeout, err := parseIdleTimeout(cfg.IdleTimeout)
	if err != nil || timeout <= 0 {
		return
	}
	spawnIdleWatcher(timeout)
}
