package monitor

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"

	"codexmux/internal/state"
)

const refreshInterval = time.Second

type snapshotMessage struct {
	snapshot Snapshot
	err      error
}

type refreshMessage time.Time

type paneClosedMessage struct{ err error }

type dashboardModel struct {
	ctx      context.Context
	observer Observer
	snapshot Snapshot
	err      error

	width      int
	height     int
	selectedID string
	detail     bool
	filtering  bool
	filter     string
	paneStatus string
	loading    bool
}

// Run opens the interactive, read-only monitor. The observer is the only
// capability granted to the UI.
func Run(ctx context.Context, observer Observer, input io.Reader, output io.Writer) error {
	model := newDashboardModel(ctx, observer)
	options := []tea.ProgramOption{tea.WithContext(ctx), tea.WithAltScreen()}
	if input != nil {
		options = append(options, tea.WithInput(input))
	}
	if output != nil {
		options = append(options, tea.WithOutput(output))
	}
	_, err := tea.NewProgram(model, options...).Run()
	return err
}

func newDashboardModel(ctx context.Context, observer Observer) dashboardModel {
	return dashboardModel{ctx: ctx, observer: observer, width: 100, height: 30, loading: true}
}

func (m dashboardModel) Init() tea.Cmd {
	return m.loadSnapshot()
}

func (m dashboardModel) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	switch message := message.(type) {
	case tea.WindowSizeMsg:
		m.width = message.Width
		m.height = message.Height
		return m, nil
	case snapshotMessage:
		m.loading = false
		m.err = message.err
		if message.err == nil {
			m.snapshot = message.snapshot
			m.keepValidSelection()
		}
		return m, scheduleRefresh()
	case refreshMessage:
		if m.loading {
			return m, nil
		}
		m.loading = true
		return m, m.loadSnapshot()
	case paneClosedMessage:
		if message.err != nil {
			m.paneStatus = "raw view: " + SanitizeSummary(message.err.Error())
		} else {
			m.paneStatus = "returned from read-only raw view"
		}
		m.loading = true
		return m, m.loadSnapshot()
	case tea.KeyMsg:
		if m.filtering {
			return m.updateFilter(message)
		}
		switch message.String() {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "up", "k":
			m.moveSelection(-1)
		case "down", "j":
			m.moveSelection(1)
		case "enter", "d":
			if m.selected() != nil {
				m.detail = !m.detail
			}
		case "esc", "backspace":
			if m.detail {
				m.detail = false
			} else if m.filter != "" {
				m.filter = ""
				m.keepValidSelection()
			}
		case "f", "/":
			m.filtering = true
		case "r":
			selected := m.selected()
			if selected == nil {
				m.paneStatus = "raw view unavailable: no instance selected"
				break
			}
			m.paneStatus = "opening read-only raw view"
			return m, tea.Exec(&observerExec{ctx: m.ctx, observer: m.observer, instance: selected.Instance}, func(err error) tea.Msg {
				return paneClosedMessage{err: err}
			})
		}
	}
	return m, nil
}

func (m dashboardModel) updateFilter(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch key.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "enter":
		m.filtering = false
		m.keepValidSelection()
	case "esc":
		m.filtering = false
		m.filter = ""
		m.keepValidSelection()
	case "backspace", "ctrl+h":
		if m.filter != "" {
			runes := []rune(m.filter)
			m.filter = string(runes[:len(runes)-1])
			m.keepValidSelection()
		}
	default:
		if key.Type == tea.KeyRunes {
			m.filter += string(key.Runes)
			m.keepValidSelection()
		}
	}
	return m, nil
}

func (m dashboardModel) View() string {
	if m.detail {
		return m.detailView()
	}
	return m.tableView()
}

func (m dashboardModel) loadSnapshot() tea.Cmd {
	return func() tea.Msg {
		snapshot, err := m.observer.Snapshot(m.ctx, time.Now())
		return snapshotMessage{snapshot: snapshot, err: err}
	}
}

func scheduleRefresh() tea.Cmd {
	return tea.Tick(refreshInterval, func(now time.Time) tea.Msg { return refreshMessage(now) })
}

func (m *dashboardModel) keepValidSelection() {
	instances := m.filteredInstances()
	if len(instances) == 0 {
		m.selectedID = ""
		m.detail = false
		return
	}
	for _, instance := range instances {
		if instance.Instance.ID == m.selectedID {
			return
		}
	}
	m.selectedID = instances[0].Instance.ID
}

func (m *dashboardModel) moveSelection(delta int) {
	instances := m.filteredInstances()
	if len(instances) == 0 {
		return
	}
	index := 0
	for candidate, instance := range instances {
		if instance.Instance.ID == m.selectedID {
			index = candidate
			break
		}
	}
	index = (index + delta + len(instances)) % len(instances)
	m.selectedID = instances[index].Instance.ID
}

func (m dashboardModel) selected() *InstanceView {
	for _, instance := range m.filteredInstances() {
		if instance.Instance.ID == m.selectedID {
			copy := instance
			return &copy
		}
	}
	return nil
}

func (m dashboardModel) filteredInstances() []InstanceView {
	needle := strings.ToLower(strings.TrimSpace(m.filter))
	if needle == "" {
		return m.snapshot.Instances
	}
	var filtered []InstanceView
	for _, instance := range m.snapshot.Instances {
		haystack := strings.ToLower(strings.Join([]string{
			instance.Instance.Name,
			instance.Instance.ID,
			instance.Instance.CWD,
			instance.State,
			instance.Model,
			instance.Current,
		}, " "))
		if strings.Contains(haystack, needle) {
			filtered = append(filtered, instance)
		}
	}
	return filtered
}

type tableColumn struct {
	label string
	width int
	value func(InstanceView) string
}

func (m dashboardModel) tableView() string {
	width := m.width
	if width < 30 {
		width = 30
	}
	var builder strings.Builder
	builder.WriteString("codexmux monitor  [read-only]\n")
	if m.err != nil {
		builder.WriteString("refresh error: " + SanitizeSummary(m.err.Error()) + "\n")
	}
	if m.filtering || m.filter != "" {
		cursor := ""
		if m.filtering {
			cursor = "_"
		}
		builder.WriteString("filter: " + truncateDisplay(m.filter, width-10) + cursor + "\n")
	}
	columns := responsiveColumns(width)
	builder.WriteString("  " + renderColumns(columns, InstanceView{}, true) + "\n")
	instances := m.filteredInstances()
	if len(instances) == 0 {
		builder.WriteString("  No managed instances match.\n")
	}
	maxRows := m.height - 6
	if maxRows < 1 {
		maxRows = 1
	}
	for index, instance := range instances {
		if index >= maxRows {
			builder.WriteString(fmt.Sprintf("  … %d more\n", len(instances)-index))
			break
		}
		marker := "  "
		if instance.Instance.ID == m.selectedID {
			marker = "> "
		}
		builder.WriteString(marker + renderColumns(columns, instance, false) + "\n")
	}
	if m.paneStatus != "" {
		builder.WriteString(truncateDisplay(m.paneStatus, width) + "\n")
	}
	builder.WriteString("j/k move  enter detail  f filter  r raw read-only pane  q quit")
	return builder.String()
}

func responsiveColumns(width int) []tableColumn {
	columns := []tableColumn{
		{label: "NAME", width: 12, value: func(v InstanceView) string { return SanitizeSummary(v.Instance.Name) }},
		{label: "STATE", width: 9, value: func(v InstanceView) string { return v.State }},
	}
	if width >= 115 {
		columns = append(columns, tableColumn{label: "CWD", width: 20, value: func(v InstanceView) string { return SanitizeSummary(v.Instance.CWD) }})
	}
	columns = append(columns, tableColumn{label: "UP", width: 8, value: func(v InstanceView) string { return formatDuration(v.Uptime) }})
	if width >= 88 {
		columns = append(columns, tableColumn{label: "MODEL", width: 16, value: func(v InstanceView) string { return v.Model }})
	}
	if width >= 68 {
		columns = append(columns,
			tableColumn{label: "TOKENS", width: 9, value: func(v InstanceView) string { return formatRunTokens(v.Tokens) }},
			tableColumn{label: "AGENTS", width: 7, value: func(v InstanceView) string { return fmt.Sprintf("%d/%d", v.Agents.Active, v.Agents.Total) }},
		)
	}
	used := 2
	for _, column := range columns {
		used += column.width + 3
	}
	nowWidth := width - used
	if nowWidth < 10 {
		nowWidth = 10
	}
	columns = append(columns, tableColumn{label: "NOW", width: nowWidth, value: func(v InstanceView) string { return v.Current }})
	return columns
}

func renderColumns(columns []tableColumn, view InstanceView, header bool) string {
	values := make([]string, 0, len(columns))
	for _, column := range columns {
		value := column.label
		if !header {
			value = column.value(view)
		}
		values = append(values, padDisplay(value, column.width))
	}
	return strings.Join(values, " | ")
}

func (m dashboardModel) detailView() string {
	instance := m.selected()
	if instance == nil {
		m.detail = false
		return m.tableView()
	}
	width := m.width
	if width < 40 {
		width = 40
	}
	var builder strings.Builder
	builder.WriteString("codexmux monitor  [detail, read-only]\n\n")
	writeDetailLine(&builder, "Name", SanitizeSummary(instance.Instance.Name)+"  "+SanitizeSummary(instance.Instance.ID), width)
	writeDetailLine(&builder, "State", instance.State+"  uptime "+formatDuration(instance.Uptime), width)
	writeDetailLine(&builder, "CWD", SanitizeSummary(instance.Instance.CWD), width)
	writeDetailLine(&builder, "Model", instance.Model+"  effort "+instance.Effort, width)
	if instance.Tokens.RunAvailable {
		writeDetailLine(&builder, "Tokens", fmt.Sprintf("since launch %s  root %s  descendants %s", formatTokens(instance.Tokens.Run), formatTokens(instance.Tokens.RootRun), formatTokens(instance.Tokens.DescendantRun)), width)
	} else {
		writeDetailLine(&builder, "Tokens", "since launch "+Unavailable, width)
	}
	if instance.Tokens.LifetimeAvailable {
		writeDetailLine(&builder, "Lifetime", formatTokens(instance.Tokens.Lifetime)+" root-chat tokens", width)
	}
	writeDetailLine(&builder, "Agents", fmt.Sprintf("%d active / %d total", instance.Agents.Active, instance.Agents.Total), width)
	models := make([]string, 0, len(instance.Agents.ByModel))
	for model := range instance.Agents.ByModel {
		models = append(models, model)
	}
	sort.Strings(models)
	for _, model := range models {
		count := instance.Agents.ByModel[model]
		writeDetailLine(&builder, "  "+model, fmt.Sprintf("%d active / %d total", count.Active, count.Total), width)
	}
	writeDetailLine(&builder, "Current", instance.Current, width)
	for index, recent := range instance.Recent {
		writeDetailLine(&builder, fmt.Sprintf("Recent %d", index+1), recent, width)
	}
	if instance.ResultExcerpt != "" {
		writeDetailLine(&builder, "Last result", instance.ResultExcerpt, width)
	}
	writeDetailLine(&builder, "Messages", fmt.Sprintf("%d pending  %d failed", instance.QueuedMessages, instance.FailedMessages), width)
	for _, warning := range instance.Warnings {
		writeDetailLine(&builder, "Warning", warning, width)
	}
	if m.paneStatus != "" {
		builder.WriteString("\n" + truncateDisplay(m.paneStatus, width) + "\n")
	}
	builder.WriteString("\nesc/enter back  r raw read-only pane  q quit")
	return clipLines(builder.String(), m.height)
}

func writeDetailLine(builder *strings.Builder, label, value string, width int) {
	prefix := label + ": "
	wrapped := wrapDisplay(value, width-utf8.RuneCountInString(prefix))
	if len(wrapped) == 0 {
		wrapped = []string{Unavailable}
	}
	builder.WriteString(prefix + wrapped[0] + "\n")
	indent := strings.Repeat(" ", utf8.RuneCountInString(prefix))
	for _, line := range wrapped[1:] {
		builder.WriteString(indent + line + "\n")
	}
}

func wrapDisplay(value string, width int) []string {
	if width < 8 {
		width = 8
	}
	words := strings.Fields(value)
	if len(words) == 0 {
		return nil
	}
	var lines []string
	current := ""
	for _, word := range words {
		if utf8.RuneCountInString(word) > width {
			word = truncateDisplay(word, width)
		}
		candidate := word
		if current != "" {
			candidate = current + " " + word
		}
		if utf8.RuneCountInString(candidate) > width && current != "" {
			lines = append(lines, current)
			current = word
		} else {
			current = candidate
		}
	}
	if current != "" {
		lines = append(lines, current)
	}
	return lines
}

func clipLines(value string, height int) string {
	if height <= 0 {
		return value
	}
	lines := strings.Split(value, "\n")
	if len(lines) <= height {
		return value
	}
	lines = lines[:height]
	if height > 0 {
		lines[height-1] = "…"
	}
	return strings.Join(lines, "\n")
}

func truncateDisplay(value string, width int) string {
	return truncateRunes(value, width)
}

func padDisplay(value string, width int) string {
	value = truncateDisplay(value, width)
	padding := width - utf8.RuneCountInString(value)
	if padding < 0 {
		padding = 0
	}
	return value + strings.Repeat(" ", padding)
}

func formatDuration(duration time.Duration) string {
	if duration < 0 {
		duration = 0
	}
	duration = duration.Round(time.Second)
	days := int(duration / (24 * time.Hour))
	if days > 0 {
		return fmt.Sprintf("%dd%dh", days, int(duration%(24*time.Hour)/time.Hour))
	}
	if duration >= time.Hour {
		return fmt.Sprintf("%dh%02dm", int(duration/time.Hour), int(duration%time.Hour/time.Minute))
	}
	if duration >= time.Minute {
		return fmt.Sprintf("%dm%02ds", int(duration/time.Minute), int(duration%time.Minute/time.Second))
	}
	return fmt.Sprintf("%ds", int(duration/time.Second))
}

func formatRunTokens(tokens TokenView) string {
	if !tokens.RunAvailable {
		return Unavailable
	}
	return formatTokens(tokens.Run)
}

func formatTokens(tokens int64) string {
	if tokens < 1_000 {
		return strconv.FormatInt(tokens, 10)
	}
	if tokens < 1_000_000 {
		return fmt.Sprintf("%.1fk", float64(tokens)/1_000)
	}
	return fmt.Sprintf("%.2fM", float64(tokens)/1_000_000)
}

type observerExec struct {
	ctx      context.Context
	observer Observer
	instance state.Instance
}

func (command *observerExec) Run() error {
	return command.observer.OpenReadOnlyPane(command.ctx, command.instance)
}

// Bubble Tea suspends and restores the terminal around Run. The concrete pane
// opener owns its terminal streams, so these setters intentionally grant no
// additional capabilities to the monitor.
func (*observerExec) SetStdin(io.Reader)  {}
func (*observerExec) SetStdout(io.Writer) {}
func (*observerExec) SetStderr(io.Writer) {}
