package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/types"
	"go.yaml.in/yaml/v4"
)

var (
	component      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)
	projectNamePat = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,47}$`)
	nonSlugChars   = regexp.MustCompile(`[^a-z0-9_-]+`)
)

func projectSlug(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = nonSlugChars.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-_")
	if len(s) > 32 {
		s = strings.TrimRight(s[:32], "-_")
	}
	if s == "" || !((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= '0' && s[0] <= '9')) {
		return "minic"
	}
	return s
}

type project struct {
	*types.Project
	id          string
	displayName string
	order       []string
}

func keys(m map[string]any, path string, allowed ...string) error {
	for key := range m {
		if !slices.Contains(allowed, key) {
			return fmt.Errorf("unsupported Compose key %s%s", path, key)
		}
	}
	return nil
}

func validateSubset(raw map[string]any) error {
	if err := keys(raw, "", "name", "services", "volumes", "version"); err != nil {
		return err
	}
	volumes, _ := raw["volumes"].(map[string]any)
	for name, value := range volumes {
		config, _ := value.(map[string]any)
		if len(config) != 0 {
			return fmt.Errorf("unsupported Compose options for volumes.%s", name)
		}
	}
	services, _ := raw["services"].(map[string]any)
	for name, value := range services {
		service, _ := value.(map[string]any)
		prefix := "services." + name + "."
		if err := keys(service, prefix, "image", "build", "command", "environment", "env_file", "ports", "volumes", "mem_limit", "healthcheck", "depends_on"); err != nil {
			return err
		}
		if envFileVal, ok := service["env_file"]; ok && envFileVal != nil {
			switch v := envFileVal.(type) {
			case string:
			case []any:
				for _, entry := range v {
					switch item := entry.(type) {
					case string:
					case map[string]any:
						if err := keys(item, prefix+"env_file.", "path", "required"); err != nil {
							return err
						}
					default:
						return fmt.Errorf("%senv_file entries must be paths or {path, required} mappings", prefix)
					}
				}
			default:
				return fmt.Errorf("%senv_file must be a path or list of paths", prefix)
			}
		}
		if buildVal, ok := service["build"]; ok && buildVal != nil {
			if _, short := buildVal.(string); !short {
				buildCfg, mapping := buildVal.(map[string]any)
				if !mapping {
					return fmt.Errorf("%sbuild must be a path or mapping", prefix)
				}
				if err := keys(buildCfg, prefix+"build.", "context", "dockerfile", "args", "target"); err != nil {
					return err
				}
			}
		}
		for _, field := range []string{"ports", "volumes"} {
			entries, _ := service[field].([]any)
			for _, entry := range entries {
				if _, long := entry.(map[string]any); long {
					return fmt.Errorf("%s%s requires short syntax", prefix, field)
				}
			}
		}
		health, _ := service["healthcheck"].(map[string]any)
		if err := keys(health, prefix+"healthcheck.", "test", "interval", "timeout", "retries", "start_period", "start_interval", "disable"); err != nil {
			return err
		}
		deps, _ := service["depends_on"].(map[string]any)
		for dep, options := range deps {
			config, _ := options.(map[string]any)
			if err := keys(config, prefix+"depends_on."+dep+".", "condition"); err != nil {
				return err
			}
		}
	}
	return nil
}

func loadProject(ctx context.Context, path string) (*project, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	decoder := yaml.NewDecoder(f)
	var raw map[string]any
	if err := decoder.Decode(&raw); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("expected one YAML document in %s", abs)
	}
	if err := validateSubset(raw); err != nil {
		return nil, err
	}

	dir := filepath.Dir(abs)
	hash := sha256.Sum256([]byte(abs))
	displayName := filepath.Base(dir)
	var id string
	if rawName, exists := raw["name"]; exists && rawName != nil {
		name, ok := rawName.(string)
		if !ok || !projectNamePat.MatchString(name) {
			return nil, fmt.Errorf("invalid project name %v", rawName)
		}
		id = strings.ToLower(name)
		displayName = name
	} else {
		id = fmt.Sprintf("%s-%x", projectSlug(displayName), hash[:4])
	}
	opts, err := cli.NewProjectOptions([]string{abs}, cli.WithWorkingDirectory(dir), cli.WithName(id),
		cli.WithOsEnv, cli.WithEnvFiles(), cli.WithDotEnv)
	if err != nil {
		return nil, err
	}
	model, err := opts.LoadProject(ctx)
	if err != nil {
		return nil, err
	}
	p := &project{Project: model, id: id, displayName: displayName}
	if len(p.Services) == 0 {
		return nil, fmt.Errorf("no services declared")
	}
	for name := range p.Volumes {
		if !component.MatchString(name) {
			return nil, fmt.Errorf("invalid volume name %q", name)
		}
	}
	for name, service := range p.Services {
		if !component.MatchString(name) {
			return nil, fmt.Errorf("service %q has an invalid name", name)
		}
		if service.Image == "" && service.Build == nil {
			return nil, fmt.Errorf("service %q must define an image or build", name)
		}
		if strings.HasPrefix(service.Image, "-") {
			return nil, fmt.Errorf("service %q has an invalid image", name)
		}
		if service.Build != nil {
			if service.Build.Context == "" || strings.HasPrefix(service.Build.Context, "-") {
				return nil, fmt.Errorf("service %s: build requires a valid context path", name)
			}
			if strings.HasPrefix(service.Build.Dockerfile, "-") {
				return nil, fmt.Errorf("service %s: invalid build dockerfile", name)
			}
			if strings.HasPrefix(service.Build.Target, "-") {
				return nil, fmt.Errorf("service %s: invalid build target", name)
			}
			for _, key := range sortedKeys(service.Build.Args) {
				value := service.Build.Args[key]
				if value != nil && strings.ContainsAny(*value, "\r\n\x00") {
					return nil, fmt.Errorf("service %s: build arg %s must be a single line without NUL bytes", name, key)
				}
			}
			if service.Image == "" {
				service.Image = p.defaultImage(name)
				p.Services[name] = service
			}
		}
		for _, key := range sortedKeys(service.Environment) {
			value := service.Environment[key]
			if value != nil && strings.ContainsAny(*value, "\r\n\x00") {
				return nil, fmt.Errorf("service %s: environment variable %s must be a single line without NUL bytes", name, key)
			}
		}
		if service.Command != nil && len(service.Command) == 0 {
			return nil, fmt.Errorf("service %s: empty command override is unsupported", name)
		}
		for _, volume := range service.Volumes {
			if (volume.Type != "volume" && volume.Type != "bind") || volume.Source == "" || !strings.HasPrefix(volume.Target, "/") || strings.Contains(volume.Target, ":") || volume.Consistency != "" {
				return nil, fmt.Errorf("service %s: volumes must be named or bind mounts with absolute targets", name)
			}
			if volume.Type == "bind" && (!filepath.IsAbs(volume.Source) || strings.Contains(volume.Source, ":")) {
				return nil, fmt.Errorf("service %s: bind mount source %q must be a valid path without colons", name, volume.Source)
			}
		}
		for _, port := range service.Ports {
			n, err := strconv.ParseUint(port.Published, 10, 16)
			if err != nil || n == 0 || port.Target == 0 || port.Target > 65535 || (port.HostIP != "" && net.ParseIP(port.HostIP) == nil) ||
				(port.Protocol != "tcp" && port.Protocol != "udp") {
				return nil, fmt.Errorf("service %s: use a fixed host:container port with TCP or UDP", name)
			}
		}
		if service.MemLimit < 0 {
			return nil, fmt.Errorf("service %s: invalid memory limit", name)
		}
		if h := service.HealthCheck; h != nil && !h.Disable {
			test := h.Test
			if !(len(test) == 1 && test[0] == "NONE" ||
				len(test) > 1 && test[0] == "CMD" ||
				len(test) == 2 && test[0] == "CMD-SHELL") {
				return nil, fmt.Errorf("service %s: healthcheck requires a CMD or CMD-SHELL test, or disable", name)
			}
		}
		for dep, condition := range service.DependsOn {
			if condition.Condition != "service_started" && condition.Condition != "service_healthy" {
				return nil, fmt.Errorf("service %s: unsupported condition for %s", name, dep)
			}
			if condition.Condition == "service_healthy" {
				if depSvc, ok := p.Services[dep]; ok && healthDisabled(depSvc.HealthCheck) {
					return nil, fmt.Errorf("service %s: depends_on %s with service_healthy, but %s disables healthcheck", name, dep, dep)
				}
			}
		}
	}
	seen := map[string]bool{}
	visiting := map[string]bool{}
	var visit func(string) error
	visit = func(name string) error {
		if seen[name] {
			return nil
		}
		if visiting[name] {
			return fmt.Errorf("dependency cycle involving %s", name)
		}
		visiting[name] = true
		service, ok := p.Services[name]
		if !ok {
			return fmt.Errorf("undefined dependency %s", name)
		}
		for _, dep := range sortedKeys(service.DependsOn) {
			if err := visit(dep); err != nil {
				return err
			}
		}
		visiting[name] = false
		seen[name] = true
		p.order = append(p.order, name)
		return nil
	}
	for _, name := range sortedKeys(p.Services) {
		if err := visit(name); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	slices.Sort(out)
	return out
}

func (p *project) container(name string) string { return p.id + "-" + name }
func (p *project) defaultImage(name string) string {
	return "localhost/" + p.container(name) + ":latest"
}
func (p *project) volume(name string) string { return p.id + "-vol-" + name }
func (p *project) network() string           { return p.id + "-net" }

func healthDisabled(h *types.HealthCheckConfig) bool {
	return h != nil && (h.Disable || (len(h.Test) > 0 && h.Test[0] == "NONE"))
}

func healthTimeout(s types.ServiceConfig) time.Duration {
	const minTimeout = 2 * time.Minute
	h := s.HealthCheck
	if h == nil || healthDisabled(h) {
		return minTimeout
	}
	var startPeriod time.Duration
	if h.StartPeriod != nil {
		startPeriod = time.Duration(*h.StartPeriod)
	}
	interval := 30 * time.Second
	if h.Interval != nil {
		interval = time.Duration(*h.Interval)
	}
	timeout := 30 * time.Second
	if h.Timeout != nil {
		timeout = time.Duration(*h.Timeout)
	}
	retries := uint64(3)
	if h.Retries != nil {
		retries = *h.Retries
	}
	calc := startPeriod + time.Duration(retries)*(interval+timeout) + 30*time.Second
	if calc < minTimeout {
		return minTimeout
	}
	return calc
}
