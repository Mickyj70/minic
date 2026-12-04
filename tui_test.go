package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestDashboardSnapshotAndStats(t *testing.T) {
	var calls []string
	m := dashboard{ctx: t.Context(), engine: backend{execute: func(_ context.Context, args ...string) (string, error) {
		calls = append(calls, args[1])
		switch args[1] {
		case "ps":
			return `[{"Id":"2","Names":["web"],"State":"running","Status":"Up (healthy)"},{"Id":"1","Names":["db"],"State":"exited"}]`, nil
		case "stats":
			return `[{"id":"2","cpu_percent":"0.25%","mem_usage":"34 MiB / 128 MiB"}]`, nil
		default:
			return "", fmt.Errorf("unexpected command: %v", args)
		}
	}}}
	snapshot := m.refresh().(dashboardSnapshot)
	if snapshot.err != nil || snapshot.statsErr != nil {
		t.Fatalf("snapshot failed: %v %v", snapshot.err, snapshot.statsErr)
	}
	if len(snapshot.rows) != 2 || snapshot.rows[0].name() != "db" || snapshot.rows[1].health() != "healthy" ||
		snapshot.stats["2"].Memory != "34 MiB / 128 MiB" || !slices.Equal(calls, []string{"ps", "stats"}) {
		t.Fatalf("unexpected snapshot: %+v; calls: %v", snapshot, calls)
	}
}

func TestDashboardStopConfirmationKeepsOriginalSelection(t *testing.T) {
	first := dashboardContainer{ID: "first", Names: []string{"first"}, State: "running", Labels: map[string]string{owner: "minic-project", hashLabel: "hash"}}
	second := dashboardContainer{ID: "second", Names: []string{"second"}, State: "running"}
	m := dashboard{snapshot: dashboardSnapshot{rows: []dashboardContainer{first, second}}, selected: first.ID, actions: true}
	next, cmd := m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	confirming := next.(dashboard)
	if cmd != nil || confirming.confirmation != "stop" {
		t.Fatal("stop did not wait for confirmation")
	}
	next, _ = confirming.Update(dashboardSnapshot{rows: []dashboardContainer{second}})
	if got := next.(dashboard); got.selected != second.ID || got.confirmedRow.ID != first.ID {
		t.Fatalf("confirmation moved to a different container: %+v", got)
	}
	if err := dashboardControl(t.Context(), backend{}, second, "stop"); err == nil {
		t.Fatal("dashboard tried to manage a foreign container")
	}
}

func TestDashboardSanitizesTerminalText(t *testing.T) {
	display := cleanDashboardText("\x1b]0;untrusted title\x07\x1b[31mready\x1b[0m\u202e")
	if strings.ContainsAny(display, "\x1b\x07\u202e") || display != "ready" {
		t.Fatalf("unexpected display text %q", display)
	}
}
