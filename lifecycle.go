package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
)

func publish(port types.ServicePortConfig) string {
	host := port.HostIP
	if host == "" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port.Published) + ":" + strconv.Itoa(int(port.Target)) + "/" + port.Protocol
}

func serviceEnvFile(s types.ServiceConfig) (string, []string) {
	var buf strings.Builder
	var fallback []string
	for _, key := range sortedKeys(s.Environment) {
		value := s.Environment[key]
		if value == nil {
			fallback = append(fallback, "--unsetenv", key)
		} else {
			buf.WriteString(key)
			buf.WriteByte('=')
			buf.WriteString(*value)
			buf.WriteByte('\n')
		}
	}
	return buf.String(), fallback
}

func writeTempEnvFile(content string) (string, func(), error) {
	f, err := os.CreateTemp("", "minic-env-*")
	if err != nil {
		return "", nil, err
	}
	path := f.Name()
	cleanup := func() { _ = os.Remove(path) }
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		cleanup()
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", nil, err
	}
	return path, cleanup, nil
}

func serviceOptions(p *project, s types.ServiceConfig) []string {
	var args []string
	for _, port := range s.Ports {
		args = append(args, "--publish", publish(port))
	}
	for _, v := range s.Volumes {
		source := p.volume(v.Source)
		if v.Type == "bind" {
			source = v.Source
		}
		mount := source + ":" + v.Target
		if v.ReadOnly {
			mount += ":ro"
		}
		args = append(args, "--volume", mount)
	}
	if s.MemLimit > 0 {
		args = append(args, "--memory", strconv.FormatInt(int64(s.MemLimit), 10))
	}
	if h := s.HealthCheck; h != nil {
		if healthDisabled(h) {
			args = append(args, "--no-healthcheck")
		} else {
			command := []string(h.Test[1:])
			if h.Test[0] == "CMD-SHELL" {
				command = []string{"/bin/sh", "-c", h.Test[1]}
			}
			test, _ := json.Marshal(command)
			args = append(args, "--health-cmd", string(test))
			for _, entry := range []struct {
				flag     string
				duration *types.Duration
			}{
				{"--health-interval", h.Interval}, {"--health-timeout", h.Timeout}, {"--health-start-period", h.StartPeriod}, {"--health-start-interval", h.StartInterval},
			} {
				if entry.duration != nil {
					args = append(args, entry.flag, time.Duration(*entry.duration).String())
				}
			}
			if h.Retries != nil {
				args = append(args, "--health-retries", strconv.FormatUint(*h.Retries, 10))
			}
		}
	}
	return args
}

type container struct {
	ID            string
	Names         []string
	Labels        map[string]string
	State, Status string
}

func (b backend) containers(ctx context.Context, p *project) ([]container, error) {
	out, err := b.run(ctx, "ps", "--all", "--filter", "label="+owner+"="+p.id, "--format", "json")
	if err != nil {
		return nil, err
	}
	var result []container
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		return nil, err
	}
	return result, nil
}

func (b backend) ensureResource(ctx context.Context, p *project, kind, name string) error {
	exists, err := b.owned(ctx, kind, name, p.id)
	if err != nil || exists {
		return err
	}
	_, err = b.run(ctx, kind, "create", "--label", owner+"="+p.id, name)
	return err
}

func qualifyImage(ref string) string {
	first, _, hasSlash := strings.Cut(ref, "/")
	if !hasSlash {
		return "docker.io/library/" + ref
	}
	if first == "localhost" || strings.ContainsAny(first, ".:") {
		return ref
	}
	return "docker.io/" + ref
}

func (b backend) image(ctx context.Context, image string) (string, error) {
	id, err := b.run(ctx, "image", "inspect", "--format", "{{.Id}}", image)
	if err == nil {
		return id, nil
	}
	if !isNotFound(err, "image") {
		return "", err
	}
	qualified := qualifyImage(image)
	if qualified != image {
		id, err := b.run(ctx, "image", "inspect", "--format", "{{.Id}}", qualified)
		if err == nil {
			return id, nil
		}
		if !isNotFound(err, "image") {
			return "", err
		}
	}
	if _, err := b.run(ctx, "pull", qualified); err != nil {
		return "", err
	}
	return b.run(ctx, "image", "inspect", "--format", "{{.Id}}", qualified)
}

func (b backend) buildImage(ctx context.Context, image string, build *types.BuildConfig) (string, error) {
	args := []string{"build", "-t", image}
	if build.Dockerfile != "" {
		dockerfile := build.Dockerfile
		if !filepath.IsAbs(dockerfile) {
			dockerfile = filepath.Join(build.Context, dockerfile)
		}
		args = append(args, "-f", dockerfile)
	}
	if build.Target != "" {
		args = append(args, "--target", build.Target)
	}
	for _, key := range sortedKeys(build.Args) {
		if val := build.Args[key]; val != nil {
			args = append(args, "--build-arg", key+"="+*val)
		} else {
			args = append(args, "--build-arg", key)
		}
	}
	args = append(args, build.Context)
	if _, err := b.run(ctx, args...); err != nil {
		return "", err
	}
	return b.run(ctx, "image", "inspect", "--format", "{{.Id}}", image)
}

func (b backend) ensureServiceImage(ctx context.Context, s types.ServiceConfig, forceBuild bool) (string, error) {
	if s.Build != nil {
		if forceBuild {
			return b.buildImage(ctx, s.Image, s.Build)
		}
		id, err := b.run(ctx, "image", "inspect", "--format", "{{.Id}}", s.Image)
		if err == nil {
			return id, nil
		}
		if !isNotFound(err, "image") {
			return "", err
		}
		return b.buildImage(ctx, s.Image, s.Build)
	}
	return b.image(ctx, s.Image)
}

func (b backend) buildServices(ctx context.Context, p *project, targets []string, out io.Writer) error {
	var names []string
	if len(targets) == 0 {
		for _, name := range p.order {
			if p.Services[name].Build != nil {
				names = append(names, name)
			}
		}
		if len(names) == 0 {
			fmt.Fprintf(out, "Project %s has no buildable services.\n", p.id)
			return nil
		}
	} else {
		seen := map[string]bool{}
		for _, name := range targets {
			s, ok := p.Services[name]
			if !ok {
				return fmt.Errorf("unknown service %q", name)
			}
			if s.Build == nil {
				return fmt.Errorf("service %q does not define a build", name)
			}
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	for _, name := range names {
		s := p.Services[name]
		if _, err := b.buildImage(ctx, s.Image, s.Build); err != nil {
			return fmt.Errorf("service %s build: %w", name, err)
		}
		fmt.Fprintf(out, "Built %s (%s).\n", name, s.Image)
	}
	return nil
}

func (b backend) pullServices(ctx context.Context, p *project, targets []string, out io.Writer) error {
	var names []string
	if len(targets) == 0 {
		for _, name := range p.order {
			if p.Services[name].Build == nil {
				names = append(names, name)
			}
		}
		if len(names) == 0 {
			fmt.Fprintf(out, "Project %s has no pullable services.\n", p.id)
			return nil
		}
	} else {
		seen := map[string]bool{}
		for _, name := range targets {
			if _, ok := p.Services[name]; !ok {
				return fmt.Errorf("unknown service %q", name)
			}
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	pulled := map[string]bool{}
	for _, name := range names {
		image := qualifyImage(p.Services[name].Image)
		if !pulled[image] {
			if _, err := b.run(ctx, "pull", image); err != nil {
				return fmt.Errorf("service %s pull: %w", name, err)
			}
			pulled[image] = true
		}
		fmt.Fprintf(out, "Pulled %s (%s).\n", name, image)
	}
	return nil
}

func (b backend) restartServices(ctx context.Context, p *project, targets []string, out io.Writer) error {
	names := p.order
	if len(targets) > 0 {
		names = make([]string, 0, len(targets))
		seen := map[string]bool{}
		for _, name := range targets {
			if _, ok := p.Services[name]; !ok {
				return fmt.Errorf("unknown service %q", name)
			}
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	rows, err := b.containers(ctx, p)
	if err != nil {
		return err
	}
	byService := make(map[string]container, len(rows))
	for _, row := range rows {
		byService[row.Labels[serviceLabel]] = row
	}
	for _, name := range names {
		c, ok := byService[name]
		if !ok || len(c.Names) == 0 {
			return fmt.Errorf("service %q has no container; run minic up first", name)
		}
		if _, err := b.run(ctx, "restart", c.Names[0]); err != nil {
			return fmt.Errorf("service %s restart: %w", name, err)
		}
		fmt.Fprintf(out, "Restarted %s.\n", name)
	}
	return nil
}

func (b backend) waitHealthy(ctx context.Context, name string, timeout time.Duration) error {
	if b.timing != nil {
		started := time.Now()
		defer func() { b.timing.health += time.Since(started) }()
	}
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		out, err := b.run(waitCtx, "container", "inspect", "--format", "{{.State.Running}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}", name)
		if err != nil {
			return err
		}
		fields := strings.Fields(out)
		if len(fields) == 0 || fields[0] != "true" {
			return fmt.Errorf("%s stopped before becoming healthy", name)
		}
		status := ""
		if len(fields) > 1 {
			status = fields[1]
		}
		switch status {
		case "healthy":
			return nil
		case "none", "<no value>", "unhealthy":
			return fmt.Errorf("%s has no passing health check (%s)", name, out)
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("health check for %s: %w", name, waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func (b backend) removeContainer(ctx context.Context, name string) error {
	if _, err := b.run(ctx, "stop", "--ignore", name); err != nil {
		return err
	}
	_, err := b.run(ctx, "rm", "--ignore", name)
	return err
}

func (b backend) up(ctx context.Context, p *project) error {
	return b.upWithOptions(ctx, p, false)
}

func (b backend) upWithOptions(ctx context.Context, p *project, forceBuild bool) error {
	current, err := b.containers(ctx, p)
	if err != nil {
		return err
	}
	existing := make(map[string]container, len(current))
	for _, c := range current {
		name := c.Labels[serviceLabel]
		if len(c.Names) == 0 || p.container(name) != c.Names[0] {
			return fmt.Errorf("unexpected container for service %q", name)
		}
		existing[name] = c
	}
	images := map[string]string{}
	built := map[string]bool{}
	hashes := map[string]string{}
	for _, name := range p.order {
		s := p.Services[name]
		if imageID := images[s.Image]; imageID == "" || (forceBuild && s.Build != nil && !built[s.Image]) {
			id, err := b.ensureServiceImage(ctx, s, forceBuild)
			if err != nil {
				return fmt.Errorf("service %s image: %w", name, err)
			}
			images[s.Image] = id
			if s.Build != nil {
				built[s.Image] = true
			}
		}
		encoded, err := json.Marshal([]any{s, images[s.Image]})
		if err != nil {
			return err
		}
		hashes[name] = fmt.Sprintf("%x", sha256.Sum256(encoded))
		if _, ok := existing[name]; !ok {
			if _, err := b.owned(ctx, "container", p.container(name), p.id); err != nil {
				return fmt.Errorf("service %s: %w", name, err)
			}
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
	// Remove obsolete containers in advance so a port can move between services.
	for _, c := range current {
		name := c.Labels[serviceLabel]
		if hashes[name] != c.Labels[hashLabel] || hashes[name] == "" {
			if err := b.removeContainer(ctx, c.Names[0]); err != nil {
				return fmt.Errorf("replace service %s: %w", name, err)
			}
			delete(existing, name)
		}
	}
	for _, name := range p.order {
		if err := b.startService(ctx, p, name, images[p.Services[name].Image], hashes[name], existing); err != nil {
			return fmt.Errorf("service %s: %w", name, err)
		}
	}
	return nil
}

func (b backend) startService(ctx context.Context, p *project, name, imageID, hash string, existing map[string]container) error {
	service := p.Services[name]
	for _, dep := range sortedKeys(service.DependsOn) {
		if service.DependsOn[dep].Condition == "service_healthy" {
			if err := b.waitHealthy(ctx, p.container(dep), healthTimeout(p.Services[dep])); err != nil {
				return err
			}
		}
	}
	cname := p.container(name)
	if c, ok := existing[name]; ok {
		if strings.EqualFold(c.State, "running") {
			return nil
		}
		_, err := b.run(ctx, "start", cname)
		return err
	}
	args := []string{"run", "-d", "--pull=never", "--name", cname, "--network", p.network(), "--network-alias", name,
		"--label", owner + "=" + p.id, "--label", projectNameLabel + "=" + p.displayName, "--label", serviceLabel + "=" + name, "--label", hashLabel + "=" + hash}
	envContent, envFallback := serviceEnvFile(service)
	if envContent != "" {
		envPath, cleanup, err := writeTempEnvFile(envContent)
		if err != nil {
			return err
		}
		defer cleanup()
		args = append(args, "--env-file", envPath)
	}
	args = append(args, envFallback...)
	args = append(args, serviceOptions(p, service)...)
	args = append(args, imageID)
	args = append(args, service.Command...)
	_, err := b.run(ctx, args...)
	return err
}

func (b backend) down(ctx context.Context, p *project) error {
	return b.downWithOptions(ctx, p, false)
}

func (b backend) downWithOptions(ctx context.Context, p *project, removeVolumes bool) error {
	current, err := b.containers(ctx, p)
	if err != nil {
		return err
	}
	order := slices.Clone(p.order)
	slices.Reverse(order)
	for _, name := range order {
		for _, c := range current {
			if c.Labels[serviceLabel] == name {
				if len(c.Names) != 1 || c.Names[0] != p.container(name) {
					return fmt.Errorf("unexpected container for service %q", name)
				}
				if err := b.removeContainer(ctx, c.Names[0]); err != nil {
					return err
				}
			}
		}
	}
	for _, c := range current {
		if _, defined := p.Services[c.Labels[serviceLabel]]; !defined && len(c.Names) > 0 {
			if c.Names[0] != p.container(c.Labels[serviceLabel]) {
				return fmt.Errorf("unexpected container %q", c.Names[0])
			}
			if err := b.removeContainer(ctx, c.Names[0]); err != nil {
				return err
			}
		}
	}
	exists, err := b.owned(ctx, "network", p.network(), p.id)
	if err != nil {
		return err
	}
	if exists {
		if _, err := b.run(ctx, "network", "rm", p.network()); err != nil {
			return err
		}
	}
	if removeVolumes {
		for _, name := range sortedKeys(p.Volumes) {
			vol := p.volume(name)
			exists, err := b.owned(ctx, "volume", vol, p.id)
			if err != nil {
				return err
			}
			if !exists {
				continue
			}
			if _, err := b.run(ctx, "volume", "rm", vol); err != nil {
				return err
			}
		}
	}
	return nil
}
