package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
)

const dashboardRefresh = 2 * time.Second
const dashboardStatsRefresh = 6 * time.Second

type dashboardContainer struct {
	ID, Image, Health, State, Status string
	Names                            []string
	Labels                           map[string]string
	Ports                            []dashboardPort
}

type dashboardPort struct {
	HostIP, Protocol        string
	HostPort, ContainerPort uint16
}

func (c dashboardContainer) name() string {
	if len(c.Names) > 0 {
		return c.Names[0]
	}
	return c.ID
}

func (c dashboardContainer) managed() bool {
	return component.MatchString(c.Labels[owner]) && c.Labels[hashLabel] != ""
}

func (c dashboardContainer) health() string {
	if c.Health != "" {
		return c.Health
	}
	for _, state := range []string{"healthy", "unhealthy", "starting"} {
		if strings.Contains(c.Status, "("+state+")") {
			return state
		}
	}
	return "—"
}

type dashboardStats struct {
	ID     string `json:"id"`
	CPU    string `json:"cpu_percent"`
	Memory string `json:"mem_usage"`
}

type dashboardSnapshot struct {
	rows  []dashboardContainer
	guest string
	err   error
}

type dashboardSamples struct {
	stats []dashboardStats
	err   error
}

type dashboardTick struct{}
type dashboardAction struct {
	message string
	err     error
}

const dashboardLogLimit = 64 * 1024

type dashboardLogStream struct {
	id       string
	follow   bool
	cancel   context.CancelFunc
	mu       sync.Mutex
	data     []byte
	finished bool
	err      error
}

func (s *dashboardLogStream) Write(data []byte) (int, error) {
	n := len(data)
	if n > dashboardLogLimit {
		data = data[n-dashboardLogLimit:]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if excess := len(s.data) + len(data) - dashboardLogLimit; excess > 0 {
		copy(s.data, s.data[excess:])
		s.data = s.data[:len(s.data)-excess]
	}
	s.data = append(s.data, data...)
	return n, nil
}

func (s *dashboardLogStream) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.data)
}

type dashboardHealth struct {
	id      string
	summary string
}

type dashboardLogsEnded struct {
	stream *dashboardLogStream
	err    error
}

type dashboard struct {
	statsPending                      bool
	statsChecked, statsAt             time.Time
	statsErr                          error
	health                            dashboardHealth
	healthPending                     bool
	healthChecked                     time.Time
	confirmedRow                      dashboardContainer
	ctx                               context.Context
	engine                            backend
	file                              string
	project                           *project
	projectErr                        error
	snapshot                          dashboardSnapshot
	selected                          string
	tab                               int
	width, height                     int
	loading, busy, actions, filtering bool
	filter, confirmation, notice      string
	logs                              *dashboardLogStream
	history                           map[string][]dashboardStats
}

func openDashboard(ctx context.Context, engine backend, file string, output io.Writer) error {
	if !term.IsTerminal(os.Stdin.Fd()) {
		return fmt.Errorf("minic tui needs an interactive terminal")
	}
	if !engine.mac {
		if err := engine.checkEngine(ctx); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m := dashboard{ctx: ctx, engine: engine, file: file, width: 80, height: 24, loading: true, history: map[string][]dashboardStats{}}
	if _, err := os.Stat(file); err == nil || !os.IsNotExist(err) || file != "compose.yaml" {
		m.project, m.projectErr = loadProject(ctx, file)
	}
	_, err := tea.NewProgram(m, tea.WithContext(ctx), tea.WithOutput(output)).Run()
	return err
}

func (m dashboard) Init() tea.Cmd { return m.refresh }

func (m dashboard) refresh() tea.Msg {
	ctx, cancel := context.WithTimeout(m.ctx, 8*time.Second)
	defer cancel()
	s := dashboardSnapshot{guest: "Linux · local rootless Podman"}
	if m.engine.mac {
		info, err := m.engine.machineInfo(ctx)
		if err != nil {
			s.guest, s.err = "Mac VM unavailable", err
			return s
		}
		s.guest = "Mac VM stopped"
		if !strings.EqualFold(info.State, "running") {
			return s
		}
		s.guest = "Mac VM running"
	}
	out, err := m.engine.run(ctx, "ps", "--all", "--no-trunc", "--format", "json")
	if err == nil {
		err = json.Unmarshal([]byte(out), &s.rows)
	}
	if err != nil {
		s.err = err
		return s
	}
	slices.SortFunc(s.rows, func(a, b dashboardContainer) int { return strings.Compare(m.rowLabel(a), m.rowLabel(b)) })
	return s
}

func (m *dashboard) loadStats() tea.Cmd {
	if m.statsPending || time.Since(m.statsChecked) < dashboardStatsRefresh ||
		!slices.ContainsFunc(m.snapshot.rows, func(c dashboardContainer) bool { return strings.EqualFold(c.State, "running") }) {
		return nil
	}
	m.statsPending = true
	m.statsChecked = time.Now()
	return m.fetchStats
}

func (m dashboard) fetchStats() tea.Msg {
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancel()
	out, err := m.engine.run(ctx, "stats", "--no-stream", "--no-trunc", "--format", "json")
	var samples []dashboardStats
	if err == nil {
		err = json.Unmarshal([]byte(out), &samples)
	}
	return dashboardSamples{stats: samples, err: err}
}

func (m dashboard) visible() []dashboardContainer {
	filter := strings.ToLower(m.filter)
	var rows []dashboardContainer
	for _, row := range m.snapshot.rows {
		if strings.Contains(strings.ToLower(m.rowLabel(row)+" "+row.name()+" "+row.Image+" "+row.Labels[owner]+" "+row.State+" "+row.health()), filter) {
			rows = append(rows, row)
		}
	}
	return rows
}

func (m dashboard) current() dashboardContainer {
	for _, row := range m.visible() {
		if row.ID == m.selected {
			return row
		}
	}
	return dashboardContainer{}
}

func (m *dashboard) selectRow(delta int) {
	rows := m.visible()
	if len(rows) == 0 {
		m.selected = ""
		return
	}
	for i, row := range rows {
		if row.ID == m.selected {
			m.selected = rows[max(0, min(len(rows)-1, i+delta))].ID
			return
		}
	}
	m.selected = rows[0].ID
}

func (m *dashboard) loadLogs() tea.Cmd {
	row := m.current()
	follow := strings.EqualFold(row.State, "running")
	if m.logs != nil {
		if m.tab == 1 && m.logs.id == row.ID && m.logs.follow == follow {
			return nil
		}
		m.logs.cancel()
		m.logs = nil
	}
	if m.tab != 1 || row.ID == "" {
		return nil
	}
	ctx, cancel := context.WithCancel(m.ctx)
	stream := &dashboardLogStream{id: row.ID, follow: follow, cancel: cancel}
	m.logs = stream
	engine := m.engine
	return func() tea.Msg {
		defer cancel()
		if !follow {
			var stop context.CancelFunc
			ctx, stop = context.WithTimeout(ctx, 5*time.Second)
			defer stop()
		}
		err := engine.writeLogs(ctx, row.ID, 80, follow, stream)
		return dashboardLogsEnded{stream: stream, err: err}
	}
}

func (m *dashboard) loadHealth() tea.Cmd {
	row := m.current()
	if m.tab != 0 || row.ID == "" || row.health() == "—" || m.healthPending ||
		m.health.id == row.ID && time.Since(m.healthChecked) < 8*time.Second {
		return nil
	}
	m.healthPending = true
	ctx, engine := m.ctx, m.engine
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		output, err := engine.run(ctx, "container", "inspect", "--format", "{{json .State.Health}}", row.ID)
		var health struct {
			Log []struct {
				End      string
				ExitCode int
			}
		}
		summary := "no probe result yet"
		if err != nil || json.Unmarshal([]byte(output), &health) != nil {
			summary = "probe details unavailable"
		} else if len(health.Log) > 0 {
			probe := health.Log[len(health.Log)-1]
			summary = fmt.Sprintf("exit %d", probe.ExitCode)
			if stamp, err := time.Parse(time.RFC3339Nano, probe.End); err == nil {
				summary += " at " + stamp.Local().Format("15:04:05")
			}
		}
		return dashboardHealth{id: row.ID, summary: summary}
	}
}

func (m *dashboard) execute(action string, row dashboardContainer) tea.Cmd {
	if m.busy {
		return nil
	}
	m.busy, m.actions, m.confirmation = true, false, ""
	m.notice = "Working: " + action
	ctx, engine, file := m.ctx, m.engine, m.file
	return func() tea.Msg {
		ctx = context.WithValue(ctx, dashboardContextKey{}, true)
		var err error
		switch action {
		case "up", "down":
			err = run(ctx, engine, []string{"-f", file, action}, io.Discard)
		case "start VM", "stop VM":
			verb, _, _ := strings.Cut(action, " ")
			err = runVM(ctx, engine, []string{verb}, io.Discard)
		default:
			err = dashboardControl(ctx, engine, row, action)
		}
		return dashboardAction{message: action, err: err}
	}
}

func dashboardControl(ctx context.Context, engine backend, row dashboardContainer, action string) error {
	if !row.managed() || row.ID == "" {
		return fmt.Errorf("only interactive minic containers can be changed here")
	}
	if engine.mac {
		release, err := lock("vm", false)
		if err != nil {
			return err
		}
		defer release()
	}
	release, err := lock(row.Labels[owner], true)
	if err != nil {
		return err
	}
	defer release()
	owned, err := engine.owned(ctx, "container", row.ID, row.Labels[owner])
	if err != nil {
		return err
	}
	if !owned {
		return fmt.Errorf("container changed; refresh and select it again")
	}
	_, err = engine.run(ctx, action, row.ID)
	return err
}

type dashboardContextKey struct{}

func (m dashboard) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case dashboardSnapshot:
		m.snapshot, m.loading = msg, false
		m.selectRow(0)
		history := make(map[string][]dashboardStats, len(msg.rows))
		for _, row := range msg.rows {
			history[row.ID] = m.history[row.ID]
		}
		m.history = history
		logs, health, stats := m.loadLogs(), m.loadHealth(), m.loadStats()
		return m, tea.Batch(tea.Tick(dashboardRefresh, func(time.Time) tea.Msg { return dashboardTick{} }), logs, health, stats)
	case dashboardSamples:
		m.statsPending, m.statsErr = false, msg.err
		if msg.err == nil {
			m.statsAt = time.Now()
			for _, sample := range msg.stats {
				prev, known := m.history[sample.ID]
				if !known {
					continue
				}
				if len(prev) >= 12 {
					prev = prev[len(prev)-11:]
				}
				m.history[sample.ID] = append(prev, sample)
			}
		}

	case dashboardTick:
		if !m.loading {
			m.loading = true
			return m, m.refresh
		}
	case dashboardHealth:
		m.healthPending = false
		m.health, m.healthChecked = msg, time.Now()
		cmd := m.loadHealth()
		return m, cmd
	case dashboardLogsEnded:
		if m.logs == msg.stream {
			m.logs.finished, m.logs.err = true, msg.err
		}

	case dashboardAction:
		m.busy = false
		m.notice = msg.message + " completed"
		if msg.err != nil {
			m.notice = msg.err.Error()
		}
		if !m.loading {
			m.loading = true
			return m, m.refresh
		}
	case tea.KeyPressMsg:
		key := msg.String()
		if key == "ctrl+c" {
			return m, tea.Quit
		}
		if m.confirmation != "" {
			switch key {
			case "y":
				cmd := m.execute(m.confirmation, m.confirmedRow)
				return m, cmd
			case "n", "esc":
				m.confirmation = ""
			}
			return m, nil
		}
		if m.filtering {
			switch key {
			case "esc", "enter":
				m.filtering = false
			case "backspace":
				r := []rune(m.filter)
				if len(r) > 0 {
					m.filter = string(r[:len(r)-1])
				}
			default:
				m.filter += msg.Key().Text
			}
			m.selectRow(0)
			cmd := tea.Batch(m.loadLogs(), m.loadHealth())
			return m, cmd
		}
		switch key {
		case "q":
			if m.busy {
				m.notice = "Wait for the current action to finish"
				break
			}
			return m, tea.Quit
		case "/":
			m.filtering = true
		case "up", "k":
			m.selectRow(-1)
			cmd := tea.Batch(m.loadLogs(), m.loadHealth())
			return m, cmd
		case "down", "j":
			m.selectRow(1)
			cmd := tea.Batch(m.loadLogs(), m.loadHealth())
			return m, cmd
		case "tab":
			m.tab = (m.tab + 1) % 4
			m.actions = false
			cmd := tea.Batch(m.loadLogs(), m.loadHealth())
			return m, cmd
		case "esc":
			if m.actions {
				m.actions = false
			} else if m.filter != "" {
				m.filter = ""
				m.selectRow(0)
				cmd := m.loadLogs()
				return m, cmd
			}
		case "enter":
			m.actions = !m.actions
		case "g":
			if !m.loading {
				m.loading = true
				m.healthChecked = time.Time{}
				if m.logs != nil && m.logs.finished {
					m.logs.cancel()
					m.logs = nil
				}
				logs := m.loadLogs()
				return m, tea.Batch(m.refresh, logs)
			}
		case "v":
			if m.snapshot.guest == "Mac VM stopped" {
				cmd := m.execute("start VM", dashboardContainer{})
				return m, cmd
			}
		case "V":
			if m.snapshot.guest == "Mac VM running" && !m.busy {
				m.confirmation, m.confirmedRow = "stop VM", dashboardContainer{}
			}
		case "u":
			if m.project != nil && (m.tab == 3 || m.emptyInventory()) {
				cmd := m.execute("up", dashboardContainer{})
				return m, cmd
			}
		case "d":
			if m.tab == 3 && m.project != nil && !m.busy {
				m.confirmation = "down"
			}
		case "s", "r", "x":
			if m.actions && !m.busy {
				row := m.current()
				if !row.managed() {
					m.notice = "This container is view-only"
					break
				}
				running := strings.EqualFold(row.State, "running")
				switch {
				case key == "s" && !running:
					cmd := m.execute("start", row)
					return m, cmd
				case key == "r" && running:
					m.confirmation, m.confirmedRow = "restart", row
				case key == "x" && running:
					m.confirmation, m.confirmedRow = "stop", row
				}
			}
		}
	}
	return m, nil
}

func cleanDashboardText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
			return -1
		}
		return r
	}, ansi.Strip(s))
}

func dashboardCell(s string, width int) string {
	s = ansi.Truncate(cleanDashboardText(s), width, "…")
	return s + strings.Repeat(" ", max(0, width-ansi.StringWidth(s)))
}

func (m dashboard) rowLabel(c dashboardContainer) string {
	id, service := c.Labels[owner], c.Labels[serviceLabel]
	if id == "" || service == "" {
		return c.name()
	}
	if m.project != nil && id == m.project.id {
		return m.project.displayName + " / " + service
	}
	if name := c.Labels[projectNameLabel]; name != "" {
		return name + " / " + service
	}
	return id + " / " + service
}

func (m dashboard) emptyInventory() bool {
	return m.snapshot.guest != "" && m.snapshot.err == nil && len(m.snapshot.rows) == 0
}

func (m dashboard) emptyState() string {
	switch {
	case m.snapshot.err != nil:
		return " Press g to retry the connection."
	case m.snapshot.guest == "":
		return " Connecting to Podman…"
	case m.snapshot.guest == "Mac VM stopped" && m.project != nil:
		return " VM is stopped. Press u to start " + m.project.displayName + " and its VM."
	case m.snapshot.guest == "Mac VM stopped":
		return " VM is stopped. Press v to start it or open a Compose project."
	case !m.emptyInventory():
		return " No containers match the filter. Press Esc to clear it."
	case m.project != nil:
		return " No containers yet. Press u to start " + m.project.displayName + "."
	case m.projectErr != nil:
		return " Compose configuration needs attention. Open Projects for details."
	default:
		return " No containers yet. Open a project with minic tui -f compose.yaml."
	}
}

func (m dashboard) View() tea.View {
	width := max(1, m.width)
	var lines []string
	line := func(s string) { lines = append(lines, ansi.Truncate(cleanDashboardText(s), width, "…")) }
	if width < 40 || m.height < 12 {
		line("minic · enlarge terminal")
		line("q Quit")
	} else {
		line(dashboardCell(" minic / containers", width/2) + m.snapshot.guest)
		line(strings.Repeat("─", width))
		line(" / " + m.filter + "    " + fmt.Sprint(len(m.visible())) + " containers")
		if m.snapshot.err != nil {
			line(m.snapshot.err.Error())
		}
		nameWidth := max(9, min(32, width-52))
		if width < 68 {
			nameWidth = max(9, width-32)
		}
		rowText := func(name, state, health, cpu, mem string) string {
			full := dashboardCell(name, nameWidth) + " " + dashboardCell(state, 11) + " " + dashboardCell(health, 12)
			if width >= 68 {
				full += " " + dashboardCell(cpu, 8) + " " + mem
			}
			return full
		}
		line(" " + rowText("NAME", "STATE", "HEALTH", "CPU", "MEMORY"))
		rows := m.visible()
		limit := max(1, (m.height-11)/2)
		start := 0
		for i, row := range rows {
			if row.ID == m.selected && i >= limit {
				start = i - limit + 1
			}
		}
		for _, row := range rows[start:min(len(rows), start+limit)] {
			marker := " "
			if row.ID == m.selected {
				marker = "›"
			}
			var sample dashboardStats
			if history := m.history[row.ID]; len(history) > 0 && strings.EqualFold(row.State, "running") {
				sample = history[len(history)-1]
			}
			line(marker + rowText(m.rowLabel(row), row.State, row.health(), orDash(sample.CPU), orDash(sample.Memory)))
		}
		if len(rows) == 0 {
			line(m.emptyState())
		}
		line(strings.Repeat("─", width))
		row := m.current()
		section := []string{"Overview", "Logs", "Resources", "Projects"}[m.tab]
		if row.ID != "" && m.tab != 3 {
			section += " / " + m.rowLabel(row)
		}
		line(" " + section)
		details := m.detailLines(row)
		available := max(0, m.height-len(lines)-3)
		if m.tab == 1 && len(details) > available {
			details = details[len(details)-available:]
		}
		for _, detail := range details[:min(available, len(details))] {
			line(detail)
		}
		if m.confirmation != "" {
			target := m.confirmedRow.name()
			if target != "" {
				target = " " + target
			}
			line(" Confirm " + m.confirmation + target + " (y/n)")
		} else if m.actions {
			line(" s Start  x Stop  r Restart  Esc Close actions")
		} else if m.notice != "" {
			line(" " + m.notice)
		}
		footer := " ↑↓ Select  Tab Views  / Filter  Enter Actions  g Refresh  q Quit"
		if m.snapshot.guest == "Mac VM stopped" {
			footer = " v Start VM  " + footer
		}
		if m.snapshot.guest == "Mac VM running" {
			footer = " V Stop VM  " + footer
		}
		if m.tab == 3 {
			footer = " u Up  d Down  " + footer
		} else if m.emptyInventory() && m.project != nil {
			footer = " u Up  " + footer
		}
		line(footer)
	}
	view := tea.NewView(strings.Join(lines, "\n"))
	view.AltScreen = true
	return view
}

func orDash(value string) string {
	if value == "" || value == "--" {
		return "—"
	}
	return value
}

func (m dashboard) detailLines(row dashboardContainer) []string {
	switch m.tab {
	case 1:
		if row.ID == "" {
			return []string{" Select a container to see recent logs."}
		}
		if m.logs == nil || m.logs.id != row.ID {
			return []string{" Loading logs…"}
		}
		var lines []string
		content := strings.TrimRight(m.logs.text(), "\r\n")
		if content != "" {
			lines = strings.Split(content, "\n")
		} else if !m.logs.finished {
			lines = []string{" Waiting for logs…"}
		} else {
			lines = []string{" No log output."}
		}
		if m.logs.err != nil {
			lines = append(lines, m.logs.err.Error())
		}
		return lines
	case 2:
		var lines []string
		if m.statsErr != nil {
			lines = append(lines, " Latest sample failed; readings may be stale: "+m.statsErr.Error())
		} else if !m.statsAt.IsZero() {
			lines = append(lines, " Last sample "+time.Since(m.statsAt).Round(time.Second).String()+" ago")
		}
		for _, sample := range m.history[row.ID] {
			lines = append(lines, " CPU "+orDash(sample.CPU)+"    Memory "+orDash(sample.Memory))
		}
		if len(m.history[row.ID]) == 0 {
			lines = append(lines, " Resource samples appear after the container starts.")
		}
		return lines
	case 3:
		if m.projectErr != nil {
			return []string{m.projectErr.Error()}
		}
		if m.project == nil {
			return []string{" Open minic tui from a project or pass -f compose.yaml."}
		}
		lines := []string{" " + m.file + "  ·  u Up project  d Down project"}
		states := map[string]string{}
		for _, container := range m.snapshot.rows {
			if container.Labels[owner] == m.project.id {
				states[container.Labels[serviceLabel]] = container.State
			}
		}
		for _, name := range m.project.order {
			state := states[name]
			if state == "" {
				state = "not created"
			}
			lines = append(lines, " "+name+"  "+state)
		}
		return lines
	default:
		if row.ID == "" {
			return nil
		}
		ownership := "View-only"
		if row.managed() {
			ownership = "Managed by minic"
		}
		details := []string{" Image    " + row.Image, " Status   " + row.Status, " Control  " + ownership}
		if m.health.id == row.ID {
			details = append(details, " Probe    "+m.health.summary)
		}
		if id := row.Labels[owner]; id != "" {
			details = append(details, " Project  "+id, " Container "+row.name())
		}
		for _, port := range row.Ports {
			if port.HostPort != 0 {
				address := net.JoinHostPort(port.HostIP, strconv.Itoa(int(port.HostPort)))
				details = append(details, fmt.Sprintf(" Port     %s → %d/%s", address, port.ContainerPort, port.Protocol))
			}
		}
		return details
	}
}
