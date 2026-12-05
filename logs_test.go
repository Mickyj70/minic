package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestFollowRequiresServiceBeforeBackendAccess(t *testing.T) {
	file := fixture(t, "services:\n  app:\n    image: example:1\n")
	b := backend{execute: func(context.Context, ...string) (string, error) {
		t.Fatal("missing service should be rejected before backend calls")
		return "", nil
	}}
	err := run(t.Context(), b, []string{"logs", "--follow", "-f", file}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "requires one service") {
		t.Fatalf("unexpected error: %v", err)
	}
}
