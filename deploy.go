package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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

func userSystemctl(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "systemctl", append([]string{"--user"}, args...)...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", args[0], err, strings.TrimSpace(string(output)))
	}
	return nil
}

func deployedUnits(p *project, dir string) (map[string]bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	units := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasPrefix(entry.Name(), p.id+"-") || !strings.HasSuffix(entry.Name(), ".container") {
			return nil, fmt.Errorf("unexpected file in managed Quadlet directory: %s", entry.Name())
		}
		units[strings.TrimSuffix(entry.Name(), ".container")] = true
	}
	return units, nil
}

func stopUnits(ctx context.Context, units map[string]bool) error {
	if len(units) == 0 {
		return nil
	}
	args := []string{"stop"}
	for _, name := range sortedKeys(units) {
		args = append(args, name+".service")
	}
	return userSystemctl(ctx, args...)
}

func undeploy(ctx context.Context, p *project) error {
	dir, err := quadletDir(p)
	if err != nil {
		return err
	}
	units, err := deployedUnits(p, dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := userSystemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	if err := stopUnits(ctx, units); err != nil {
		return err
	}
	for name := range units {
		if err := os.Remove(filepath.Join(dir, name+".container")); err != nil {
			return err
		}
	}
	if err := os.Remove(dir); err != nil {
		return err
	}
	return userSystemctl(ctx, "daemon-reload")
}

func systemdArgs(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		arg = strings.NewReplacer("%", "%%", "$", "$$").Replace(arg)
		quoted[i] = strconv.QuoteToASCII(arg)
	}
	return strings.Join(quoted, " ")
}

func unitFiles(p *project, images map[string]string) map[string]string {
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
		args := append([]string{"--label", owner + "=" + p.id, "--label", serviceLabel + "=" + name}, serviceOptions(p, s)...)
		unit.WriteString("PodmanArgs=" + systemdArgs(args) + "\n")
		if healthy[name] {
			unit.WriteString("Notify=healthy\n")
		}
		if len(s.Command) > 0 {
			unit.WriteString("Exec=" + systemdArgs(s.Command) + "\n")
		}
		unit.WriteString("\n[Service]\nRestart=on-failure\nTimeoutStartSec=120\n\n[Install]\nWantedBy=default.target\n")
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
	previous, err := deployedUnits(p, dir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	current, err := b.containers(ctx, p)
	if err != nil {
		return err
	}
	for _, c := range current {
		if len(c.Names) != 1 || !previous[c.Names[0]] || c.Labels[hashLabel] != "" {
			return fmt.Errorf("interactive containers exist; run minic down before the first deploy")
		}
	}
	images := map[string]string{}
	for _, name := range p.order {
		s := p.Services[name]
		if images[s.Image] == "" {
			id, err := b.image(ctx, s.Image)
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
	for name, contents := range unitFiles(p, images) {
		if err := os.WriteFile(filepath.Join(stage, name), []byte(contents), 0600); err != nil {
			return err
		}
	}
	if err := stopUnits(ctx, previous); err != nil {
		return err
	}
	// Keep the previous generation available until systemd has started the new one.
	backup := stage + "-previous"
	if previous != nil {
		if err := os.Rename(dir, backup); err != nil {
			return err
		}
	}
	if err := os.Rename(stage, dir); err != nil {
		if previous != nil {
			if restoreErr := os.Rename(backup, dir); restoreErr != nil {
				return fmt.Errorf("install: %w; recover old units from %s: %v", err, backup, restoreErr)
			}
		}
		return err
	}
	if err := userSystemctl(ctx, "daemon-reload"); err != nil {
		return deployError(err, backup, previous != nil)
	}
	args := []string{"start"}
	for _, name := range p.order {
		args = append(args, p.container(name)+".service")
	}
	if err := userSystemctl(ctx, args...); err != nil {
		return deployError(err, backup, previous != nil)
	}
	if previous != nil {
		if err := os.RemoveAll(backup); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "Project %s deployed.\n", p.id)
	return nil
}

func deployError(err error, backup string, hasBackup bool) error {
	if hasBackup {
		return fmt.Errorf("%w; previous Quadlet files are saved in %s", err, backup)
	}
	return err
}
