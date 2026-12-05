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
	if snapshot.err != nil || !slices.Equal(calls, []string{"ps"}) {
		t.Fatalf("inventory did not complete independently of stats: %v %v", snapshot.err, calls)
	}
	m.snapshot = snapshot
	samples := m.loadStats()().(dashboardSamples)
	if samples.err != nil || len(samples.stats) != 1 || m.loadStats() != nil {
		t.Fatalf("unexpected sampling result: %+v", samples)
	}
	if len(snapshot.rows) != 2 || snapshot.rows[0].name() != "db" || snapshot.rows[1].health() != "healthy" ||
		samples.stats[0].Memory != "34 MiB / 128 MiB" || !slices.Equal(calls, []string{"ps", "stats"}) {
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

func TestDashboardThinksThroughEmptyStates(t *testing.T) {
	m := dashboard{snapshot: dashboardSnapshot{guest: "Mac VM stopped"}}
	if got := m.emptyState(); !strings.Contains(got, "Press v") {
		t.Fatal(got)
	}
	m.project = &project{displayName: "rideshare"}
	if got := m.emptyState(); !strings.Contains(got, "Press u to start rideshare") {
		t.Fatal(got)
	}
	next, cmd := m.Update(tea.KeyPressMsg{Code: 'u', Text: "u"})
	if cmd == nil || !next.(dashboard).busy {
		t.Fatal("empty inventory did not allow project startup")
	}
	m.snapshot = dashboardSnapshot{guest: "Mac VM running", rows: []dashboardContainer{{ID: "existing"}}}
	m.filter = "other"
	if got := m.emptyState(); !strings.Contains(got, "match the filter") {
		t.Fatal(got)
	}
	updated, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if updated.(dashboard).filter != "" {
		t.Fatal("escape did not clear the filter")
	}
}

func TestDashboardProjectLabelsKeepContainerIdentity(t *testing.T) {
	m := dashboard{}
	row := dashboardContainer{ID: "abc", Names: []string{"minic-deadbeef-api"}, Labels: map[string]string{
		owner: "minic-deadbeef", serviceLabel: "api", projectNameLabel: "rideshare",
	}}
	if got := m.rowLabel(row); got != "rideshare / api" || row.name() != "minic-deadbeef-api" {
		t.Fatalf("label %q; identity %q", got, row.name())
	}
	delete(row.Labels, projectNameLabel)
	m.project = &project{id: "minic-deadbeef", displayName: "rideshare"}
	if got := m.rowLabel(row); got != "rideshare / api" {
		t.Fatal(got)
	}
}

func TestDashboardLogBufferIsBounded(t *testing.T) {
	stream := &dashboardLogStream{}
	data := strings.Repeat("x", dashboardLogLimit+4)
	if n, err := stream.Write([]byte(data)); n != len(data) || err != nil {
		t.Fatalf("write length %d, error %v", n, err)
	}
	_, _ = stream.Write([]byte("latest"))
	if got := stream.text(); len(got) != dashboardLogLimit || !strings.HasSuffix(got, "latest") {
		t.Fatalf("unexpected bounded log data, size %d", len(got))
	}
}

func TestDashboardLeavingLogsCancelsStream(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	m := dashboard{logs: &dashboardLogStream{id: "old", cancel: cancel}, tab: 2}
	if cmd := m.loadLogs(); cmd != nil || m.logs != nil || ctx.Err() == nil {
		t.Fatal("stream survived leaving the Logs tab")
	}
}

func TestDashboardShowsLatestHealthProbe(t *testing.T) {
	m := dashboard{ctx: t.Context(), selected: "db", snapshot: dashboardSnapshot{rows: []dashboardContainer{{ID: "db", Health: "healthy"}}}}
	m.engine.execute = func(_ context.Context, args ...string) (string, error) {
		if !slices.Equal(args[1:], []string{"container", "inspect", "--format", "{{json .State.Health}}", "db"}) {
			t.Fatalf("unexpected inspect arguments: %v", args)
		}
		return `{"Log":[{"ExitCode":1},{"ExitCode":0}]}`, nil
	}
	got := m.loadHealth()().(dashboardHealth)
	if got.id != "db" || got.summary != "exit 0" {
		t.Fatalf("got %+v", got)
	}
}
