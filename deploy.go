package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func quadletDir(p *project) (string, error) {
	dir, err := os.UserConfigDir()
	return filepath.Join(dir, "containers", "systemd", p.id), err
}

func ensureInteractive(b backend, p *project) error {
	if b.mac {
		return nil
	}
	dir, err := quadletDir(p)
	if err != nil {
		return err
	}
	if _, err = os.Stat(dir); err == nil {
		return fmt.Errorf("project is managed by Quadlet; use deploy to update it or down to remove its units")
	}
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

var runSystemctl = userSystemctl

func userSystemctl(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "systemctl", append([]string{"--user"}, args...)...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", args[0], err, strings.TrimSpace(string(output)))
	}
	return nil
}

func isUnitMissing(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not loaded") || strings.Contains(msg, "not found") || strings.Contains(msg, "could not be found")
}

func deployedUnits(p *project, dir string) (map[string]bool, []string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	units := make(map[string]bool, len(entries))
	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		isContainer := strings.HasSuffix(name, ".container")
		isEnv := strings.HasSuffix(name, ".env")
		if !entry.Type().IsRegular() || !strings.HasPrefix(name, p.id+"-") || (!isContainer && !isEnv) {
			return nil, nil, fmt.Errorf("unexpected file in managed Quadlet directory: %s", name)
		}
		files = append(files, name)
		if isContainer {
			units[strings.TrimSuffix(name, ".container")] = true
		}
	}
	return units, files, nil
}

func stopUnits(ctx context.Context, units map[string]bool, ignoreMissing bool) error {
	if len(units) == 0 {
		return nil
	}
	if !ignoreMissing {
		args := []string{"stop"}
		for _, name := range sortedKeys(units) {
			args = append(args, name+".service")
		}
		return runSystemctl(ctx, args...)
	}
	for _, name := range sortedKeys(units) {
		if err := runSystemctl(ctx, "stop", name+".service"); err != nil && !isUnitMissing(err) {
			return err
		}
	}
	return nil
}

func undeploy(ctx context.Context, p *project) error {
	dir, err := quadletDir(p)
	if err != nil {
		return err
	}
	return undeployDir(ctx, p, dir)
}

func undeployDir(ctx context.Context, p *project, dir string) error {
	units, files, err := deployedUnits(p, dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := runSystemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	if err := stopUnits(ctx, units, true); err != nil {
		return err
	}
	for _, name := range files {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	if err := os.Remove(dir); err != nil {
		return err
	}
	return runSystemctl(ctx, "daemon-reload")
}

func systemdArgs(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		arg = strings.NewReplacer("%", "%%", "$", "$$").Replace(arg)
		quoted[i] = strconv.Quote(arg)
	}
	return strings.Join(quoted, " ")
}

func unitFiles(p *project, dir string, images map[string]string) map[string]string {
	files := map[string]string{}
	healthy := map[string]bool{}
	for _, s := range p.Services {
		for dep, condition := range s.DependsOn {
			if condition.Condition == "service_healthy" {
				healthy[dep] = true
			}
		}
	}
	for _, name := range p.order {
		s := p.Services[name]
		var unit strings.Builder
		unit.WriteString("[Unit]\nDescription=minic service " + name + "\n")
		for _, dep := range sortedKeys(s.DependsOn) {
			unit.WriteString("Requires=" + p.container(dep) + ".service\nAfter=" + p.container(dep) + ".service\n")
		}
		unit.WriteString("\n[Container]\nImage=" + images[s.Image] + "\nPull=never\nContainerName=" + p.container(name) + "\n")
		unit.WriteString("Network=" + p.network() + "\nNetworkAlias=" + name + "\n")
		envContent, envFallback := serviceEnvFile(s)
		if envContent != "" {
			envFile := p.container(name) + ".env"
			files[envFile] = envContent
			unit.WriteString("EnvironmentFile=" + filepath.Join(dir, envFile) + "\n")
		}
		args := append([]string{"--label", owner + "=" + p.id, "--label", projectNameLabel + "=" + p.displayName, "--label", serviceLabel + "=" + name}, envFallback...)
		args = append(args, serviceOptions(p, s)...)
		unit.WriteString("PodmanArgs=" + systemdArgs(args) + "\n")
		if healthy[name] {
			unit.WriteString("Notify=healthy\n")
		}
		if len(s.Command) > 0 {
			unit.WriteString("Exec=" + systemdArgs(s.Command) + "\n")
		}
		timeoutSec := int(healthTimeout(s).Seconds())
		unit.WriteString("\n[Service]\nRestart=on-failure\nTimeoutStartSec=" + strconv.Itoa(timeoutSec) + "\n\n[Install]\nWantedBy=default.target\n")
		files[p.container(name)+".container"] = unit.String()
	}
	return files
}

func deploy(ctx context.Context, b backend, p *project, out io.Writer) error {
	linger, err := exec.CommandContext(ctx, "loginctl", "show-user", strconv.Itoa(os.Getuid()), "--property=Linger", "--value").Output()
	if err != nil || strings.TrimSpace(string(linger)) != "yes" {
		return fmt.Errorf("enable systemd lingering for the deployment user before deploying")
	}
	dir, err := quadletDir(p)
	if err != nil {
		return err
	}
	previous, _, err := deployedUnits(p, dir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	current, err := b.containers(ctx, p)
	if err != nil {
		return err
	}
	running := map[string]bool{}
	for _, c := range current {
		if len(c.Names) != 1 || !previous[c.Names[0]] || c.Labels[hashLabel] != "" {
			return fmt.Errorf("interactive containers exist; run minic down before the first deploy")
		}
		if strings.EqualFold(c.State, "running") {
			running[c.Names[0]] = true
		}
	}
	images := map[string]string{}
	for _, name := range p.order {
		s := p.Services[name]
		if images[s.Image] == "" {
			id, err := b.ensureServiceImage(ctx, s, false)
			if err != nil {
				return fmt.Errorf("service %s image: %w", name, err)
			}
			images[s.Image] = id
		}
		if _, err := b.owned(ctx, "container", p.container(name), p.id); err != nil {
			return err
		}
	}
	if err := b.ensureResource(ctx, p, "network", p.network()); err != nil {
		return err
	}
	for _, name := range sortedKeys(p.Volumes) {
		if err := b.ensureResource(ctx, p, "volume", p.volume(name)); err != nil {
			return err
		}
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	// Stage outside the Quadlet search path.
	stage, err := os.MkdirTemp(filepath.Dir(parent), ".minic-quadlet-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	for name, contents := range unitFiles(p, dir, images) {
		if err := os.WriteFile(filepath.Join(stage, name), []byte(contents), 0600); err != nil {
			return err
		}
	}
	next := make(map[string]bool, len(p.order))
	for _, name := range p.order {
		next[p.container(name)] = true
	}
	if err := activateQuadlets(ctx, dir, stage, previous, running, next); err != nil {
		return err
	}
	fmt.Fprintf(out, "Project %s deployed.\n", p.id)
	return nil
}

func startUnits(ctx context.Context, units map[string]bool) error {
	if len(units) == 0 {
		return nil
	}
	args := []string{"start"}
	for _, name := range sortedKeys(units) {
		args = append(args, name+".service")
	}
	return runSystemctl(ctx, args...)
}

// The previous generation stays outside the Quadlet search path until the replacement starts.
func activateQuadlets(ctx context.Context, dir, stage string, previous, running, next map[string]bool) error {
	backup := stage + "-previous"
	recoverDeployment := func(cause error, hadBackup, installed, attemptedStart bool) error {
		recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		defer cancel()
		if attemptedStart {
			if err := stopUnits(recovery, next, true); err != nil {
				return errors.Join(cause, fmt.Errorf("stop replacement units (previous files, if any, at %s): %w", backup, err))
			}
		}
		if installed {
			if err := os.Rename(dir, stage); err != nil {
				return errors.Join(cause, fmt.Errorf("move failed generation aside (previous files, if any, at %s): %w", backup, err))
			}
		}
		if hadBackup {
			if err := os.Rename(backup, dir); err != nil {
				return errors.Join(cause, fmt.Errorf("restore previous Quadlet files from %s: %w", backup, err))
			}
		}
		if installed {
			if err := runSystemctl(recovery, "daemon-reload"); err != nil {
				return errors.Join(cause, fmt.Errorf("reload after rollback: %w", err))
			}
		}
		if err := startUnits(recovery, running); err != nil {
			return errors.Join(cause, fmt.Errorf("restart previous services: %w", err))
		}
		if previous != nil {
			return fmt.Errorf("%w; restored previous deployment", cause)
		}
		return cause
	}

	if err := stopUnits(ctx, previous, true); err != nil {
		return recoverDeployment(err, false, false, false)
	}
	if previous != nil {
		if err := os.Rename(dir, backup); err != nil {
			return recoverDeployment(err, false, false, false)
		}
	}
	if err := os.Rename(stage, dir); err != nil {
		return recoverDeployment(err, previous != nil, false, false)
	}
	if err := runSystemctl(ctx, "daemon-reload"); err != nil {
		return recoverDeployment(err, previous != nil, true, false)
	}
	if err := startUnits(ctx, next); err != nil {
		return recoverDeployment(err, previous != nil, true, true)
	}
	if previous != nil {
		return os.RemoveAll(backup)
	}
	return nil
}
