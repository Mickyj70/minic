package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
)

func (b backend) writeLogs(ctx context.Context, name string, tail int, follow bool, out io.Writer) error {
	args := []string{"logs", "--tail", strconv.Itoa(tail)}
	if follow {
		args = append(args, "--follow")
	}
	cmd := podmanCommand(ctx, b.commandArgs(append(args, name)...)...)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("podman logs: %w", err)
	}
	return nil
}

func (b backend) followProjectLogs(ctx context.Context, p *project, service string, tail int, out io.Writer) error {
	rows, err := b.containers(ctx, p)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.Labels[serviceLabel] == service && row.ID != "" {
			return b.writeLogs(ctx, row.ID, tail, true, out)
		}
	}
	return fmt.Errorf("service %q has no container; run minic up first", service)
}
