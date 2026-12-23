package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/charmbracelet/x/term"
)

type execOptions struct {
	user    string
	workdir string
	noTTY   bool
}

var runPodmanInteractive = func(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	cmd := podmanCommand(ctx, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("podman exec: %w", err)
	}
	return nil
}

func isTerminal(stream any) bool {
	f, ok := stream.(interface{ Fd() uintptr })
	if !ok {
		return false
	}
	return term.IsTerminal(f.Fd())
}

func (b backend) execService(ctx context.Context, p *project, service string, command []string, opts execOptions, stdin io.Reader, stdout, stderr io.Writer) error {
	rows, err := b.containers(ctx, p)
	if err != nil {
		return err
	}
	var target *container
	for i := range rows {
		if rows[i].Labels[serviceLabel] == service {
			target = &rows[i]
			break
		}
	}
	if target == nil {
		return fmt.Errorf("service %q has no container; run minic up first", service)
	}
	if !strings.EqualFold(target.State, "running") {
		return fmt.Errorf("service %q is not running (%s)", service, target.State)
	}
	ref := target.ID
	if ref == "" && len(target.Names) > 0 {
		ref = target.Names[0]
	}
	if ref == "" {
		return fmt.Errorf("service %q container has no identifier", service)
	}

	args := []string{"exec"}
	if stdin != nil {
		args = append(args, "-i")
	}
	if !opts.noTTY && isTerminal(stdin) && isTerminal(stdout) {
		args = append(args, "-t")
	}
	if opts.user != "" {
		args = append(args, "--user", opts.user)
	}
	if opts.workdir != "" {
		args = append(args, "--workdir", opts.workdir)
	}
	args = append(args, ref)
	args = append(args, command...)
	return runPodmanInteractive(ctx, b.commandArgs(args...), stdin, stdout, stderr)
}
