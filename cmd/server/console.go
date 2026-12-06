package main

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"homescript-server/internal/api"
	"homescript-server/internal/events"
	"homescript-server/internal/history"
	"homescript-server/internal/logger"
	"homescript-server/internal/scenes"
	"homescript-server/internal/scheduler"

	"charm.land/bubbles/v2/table"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/spf13/cobra"
)

func consoleCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "console",
		Short: "Interactive console for a running server (uses the control API, see --api)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			client := api.NewClient(apiListen, apiToken)
			if _, err := client.Status(); err != nil {
				return fmt.Errorf("cannot reach server API at %s: %w", apiListen, err)
			}
			_, err := tea.NewProgram(newConsole(client)).Run()
			return err
		},
	}
}

const (
	tabDevices = iota
	tabTimers
	tabEvents
	tabLogs
	tabScenes
)

var tabNames = []string{"Devices", "Timers", "Events", "Logs", "Scenes"}

var (
	styleTitle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("12"))
	styleTab   = lipgloss.NewStyle().Padding(0, 1).Foreground(lipgloss.Color("245"))
	styleTabOn = lipgloss.NewStyle().Padding(0, 1).Bold(true).Foreground(lipgloss.Color("0")).Background(lipgloss.Color("12"))
	styleDim   = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	styleOK    = lipgloss.NewStyle().Foreground(lipgloss.Color("10"))
	styleErr   = lipgloss.NewStyle().Foreground(lipgloss.Color("9"))
	styleWarn  = lipgloss.NewStyle().Foreground(lipgloss.Color("11"))
)

type tickMsg time.Time

type dataMsg struct {
	status  api.Status
	devices []api.Device
	timers  []scheduler.TimerInfo
	scenes  []scenes.Scene
	events  []events.JournalEntry
	logs    []logger.Entry
	detail  *api.DeviceDetail
	err     error
}

type actionMsg struct {
	text string
	err  error
}

type console struct {
	client *api.Client
	width  int
	height int

	tab    int
	table  table.Model
	filter textinput.Model
	detail bool // device detail view
	view   viewport.Model

	// keys of the rows shown in the table, parallel to table rows
	rowKeys []string

	status    api.Status
	devices   []api.Device
	timers    []scheduler.TimerInfo
	scenes    []scenes.Scene
	events    []events.JournalEntry
	logs      []logger.Entry
	devDetail *api.DeviceDetail
	detailID  string
	eventSeq  uint64
	logSeq    uint64

	err     error
	message string
	msgTime time.Time
}

func newConsole(c *api.Client) *console {
	st := table.DefaultStyles()
	st.Header = st.Header.Foreground(lipgloss.Color("244")).BorderStyle(lipgloss.NormalBorder()).BorderBottom(true)
	st.Selected = st.Selected.Foreground(lipgloss.Color("0")).Background(lipgloss.Color("12"))

	fi := textinput.New()
	fi.Prompt = "filter: "
	fi.Placeholder = "type to filter, enter to keep, esc to clear"

	return &console{
		client: c,
		table:  table.New(table.WithFocused(true), table.WithStyles(st)),
		filter: fi,
		view:   viewport.New(),
	}
}

func (m *console) Init() tea.Cmd {
	return tea.Batch(m.fetch(), tick())
}

func tick() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

// fetch loads everything in the background; journal and logs are incremental.
func (m *console) fetch() tea.Cmd {
	c := m.client
	eventSeq, logSeq := m.eventSeq, m.logSeq
	detailID := ""
	if m.detail {
		detailID = m.detailID
	}
	return func() tea.Msg {
		var d dataMsg
		if d.status, d.err = c.Status(); d.err != nil {
			return d
		}
		if d.devices, d.err = c.Devices(); d.err != nil {
			return d
		}
		if d.timers, d.err = c.Timers(); d.err != nil {
			return d
		}
		if d.scenes, d.err = c.Scenes(); d.err != nil {
			return d
		}
		if d.events, d.err = c.Events(eventSeq); d.err != nil {
			return d
		}
		if d.logs, d.err = c.Logs(logSeq); d.err != nil {
			return d
		}
		if detailID != "" {
			if det, err := c.Device(detailID); err == nil {
				d.detail = &det
			}
		}
		return d
	}
}

func (m *console) action(text string, fn func() error) tea.Cmd {
	return func() tea.Msg { return actionMsg{text: text, err: fn()} }
}

func (m *console) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.layout()
		m.refreshTable()
		return m, nil
	case tickMsg:
		return m, tea.Batch(m.fetch(), tick())
	case dataMsg:
		m.err = msg.err
		if msg.err == nil {
			m.status, m.devices, m.timers, m.scenes = msg.status, msg.devices, msg.timers, msg.scenes
			if msg.detail != nil {
				m.devDetail = msg.detail
			}
			// Journal and log sequence numbers restart when the server restarts.
			if n := len(msg.events); n > 0 && msg.events[0].Seq <= m.eventSeq {
				m.events = nil
			}
			if n := len(msg.logs); n > 0 && msg.logs[0].Seq <= m.logSeq {
				m.logs = nil
			}
			m.events = appendCapped(m.events, msg.events, 500)
			m.logs = appendCapped(m.logs, msg.logs, 1000)
			if n := len(msg.events); n > 0 {
				m.eventSeq = msg.events[n-1].Seq
			}
			if n := len(msg.logs); n > 0 {
				m.logSeq = msg.logs[n-1].Seq
			}
			m.refreshTable()
			m.refreshDetail()
		}
		return m, nil
	case actionMsg:
		m.message, m.msgTime = msg.text, time.Now()
		if msg.err != nil {
			m.message = msg.text + ": " + msg.err.Error()
		}
		return m, m.fetch()
	case tea.KeyPressMsg:
		return m.key(msg)
	}
	return m, nil
}

func appendCapped[T any](dst, src []T, max int) []T {
	dst = append(dst, src...)
	if len(dst) > max {
		dst = append([]T(nil), dst[len(dst)-max:]...)
	}
	return dst
}

func (m *console) key(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.filter.Focused() {
		switch k.String() {
		case "enter":
			m.filter.Blur()
			return m, nil
		case "esc":
			m.filter.Blur()
			m.filter.SetValue("")
			m.refreshTable()
			return m, nil
		}
		var cmd tea.Cmd
		m.filter, cmd = m.filter.Update(k)
		m.table.SetCursor(0)
		m.refreshTable()
		return m, cmd
	}

	switch k.String() {
	case "q", "ctrl+c":
		return m, tea.Quit
	case "esc":
		if m.detail {
			m.detail = false
		} else {
			m.filter.SetValue("")
			m.refreshTable()
		}
		return m, nil
	case "tab", "right", "l":
		m.switchTab((m.tab + 1) % len(tabNames))
		return m, nil
	case "shift+tab", "left", "h":
		m.switchTab((m.tab + len(tabNames) - 1) % len(tabNames))
		return m, nil
	case "1", "2", "3", "4", "5":
		m.switchTab(int(k.String()[0] - '1'))
		return m, nil
	case "/":
		m.detail = false
		return m, m.filter.Focus()
	case "r":
		return m, m.action("Configuration reloaded", m.client.Reload)
	case "enter":
		key := m.selectedKey()
		if key == "" {
			return m, nil
		}
		switch m.tab {
		case tabDevices:
			m.detail = !m.detail
			if m.detail {
				m.detailID, m.devDetail = key, nil
				m.refreshDetail()
				m.view.GotoTop()
			}
			return m, m.fetch()
		case tabScenes:
			return m, m.action("Scene "+key+" applied", func() error { return m.client.ApplyScene(key) })
		}
		return m, nil
	case "t":
		if key := m.selectedKey(); m.tab == tabDevices && key != "" {
			return m, m.action("Toggled "+key, func() error {
				return m.client.SetDevice(key, map[string]interface{}{"state": "TOGGLE"})
			})
		}
		return m, nil
	case "d", "delete":
		if key := m.selectedKey(); m.tab == tabTimers && key != "" {
			return m, m.action("Timer "+key+" cancelled", func() error { return m.client.CancelTimer(key) })
		}
		return m, nil
	}

	var cmd tea.Cmd
	if m.detail {
		m.view, cmd = m.view.Update(k)
	} else {
		m.table, cmd = m.table.Update(k)
	}
	return m, cmd
}

func (m *console) switchTab(t int) {
	m.tab, m.detail = t, false
	m.filter.Blur()
	m.filter.SetValue("")
	m.rowKeys = nil
	m.table.SetRows(nil)
	m.table.SetCursor(0)
	m.refreshTable()
}

func (m *console) selectedKey() string {
	if c := m.table.Cursor(); c >= 0 && c < len(m.rowKeys) {
		return m.rowKeys[c]
	}
	return ""
}

// layout sizes the table and viewport: status line, tabs, footer (2 lines).
func (m *console) layout() {
	h := max(m.height-4, 3)
	m.table.SetWidth(m.width)
	m.table.SetHeight(h)
	m.view.SetWidth(m.width)
	m.view.SetHeight(h)
	m.filter.SetWidth(max(m.width-10, 10))
}

func (m *console) match(parts ...string) bool {
	f := strings.ToLower(strings.TrimSpace(m.filter.Value()))
	if f == "" {
		return true
	}
	for _, p := range parts {
		if strings.Contains(strings.ToLower(p), f) {
			return true
		}
	}
	return false
}

// columns gives fixed widths to all but the last column, which takes the
// rest of the screen. Each cell has 2 columns of padding.
func (m *console) columns(titles []string, widths []int) []table.Column {
	cols := make([]table.Column, len(titles))
	used := 0
	for i := range widths {
		cols[i] = table.Column{Title: titles[i], Width: widths[i]}
		used += widths[i] + 2
	}
	last := len(titles) - 1
	cols[last] = table.Column{Title: titles[last], Width: max(m.width-used-2, 10)}
	return cols
}

func (m *console) refreshTable() {
	if m.width == 0 {
		return
	}
	var cols []table.Column
	var rows []table.Row
	var keys []string

	switch m.tab {
	case tabDevices:
		cols = m.columns([]string{"ID", "TYPE", "STATE"}, []int{28, 10})
		for _, d := range m.devices {
			if m.match(d.ID, d.Name, d.Type) {
				rows = append(rows, table.Row{d.ID, d.Type, summary(d.State)})
				keys = append(keys, d.ID)
			}
		}
	case tabTimers:
		cols = m.columns([]string{"ID", "KIND", "NEXT", "IN", "DETAILS"}, []int{30, 6, 19, 10})
		for _, t := range m.timers {
			if !m.match(t.ID, t.Kind, t.Script, t.Device) {
				continue
			}
			rows = append(rows, table.Row{t.ID, t.Kind, t.Next.Format("2006-01-02 15:04:05"), until(t.Next), timerDetails(t)})
			keys = append(keys, t.ID)
		}
	case tabEvents:
		cols = m.columns([]string{"TIME", "SOURCE", "TYPE", "TARGET", "SCRIPTS", "VALUE"}, []int{8, 8, 12, 36, 7})
		for i := len(m.events) - 1; i >= 0; i-- { // newest first
			e := m.events[i]
			target := e.Device
			if e.Attribute != "" {
				target += "." + e.Attribute
			}
			if target == "" {
				target = e.Topic
			}
			value := ""
			if e.Value != nil {
				value = fmtVal(e.Value)
				if e.Previous != nil && e.Changed {
					value = fmtVal(e.Previous) + " → " + value
				}
			}
			if !m.match(e.Source, e.Type, target, value) {
				continue
			}
			rows = append(rows, table.Row{e.Time.Format("15:04:05"), e.Source, e.Type, target, fmt.Sprint(e.Scripts), value})
			keys = append(keys, fmt.Sprint(e.Seq))
		}
	case tabLogs:
		cols = m.columns([]string{"TIME", "LEVEL", "MESSAGE"}, []int{8, 8})
		for i := len(m.logs) - 1; i >= 0; i-- { // newest first
			e := m.logs[i]
			if !m.match(e.Level, e.Message) {
				continue
			}
			rows = append(rows, table.Row{e.Time.Format("15:04:05"), e.Level, e.Message})
			keys = append(keys, fmt.Sprint(e.Seq))
		}
	case tabScenes:
		cols = m.columns([]string{"NAME", "DEVICES", "DESCRIPTION"}, []int{24, 7})
		for _, s := range m.scenes {
			if m.match(s.Name, s.Description) {
				rows = append(rows, table.Row{s.Name, fmt.Sprint(len(s.Devices)), s.Description})
				keys = append(keys, s.Name)
			}
		}
	}

	// Keep the selection on the same item when rows move (new events, etc.).
	selected := m.selectedKey()
	m.table.SetRows(nil)
	m.table.SetColumns(cols)
	m.table.SetRows(rows)
	m.rowKeys = keys
	for i, k := range keys {
		if k == selected {
			m.table.SetCursor(i)
			return
		}
	}
	if m.table.Cursor() >= len(rows) {
		m.table.SetCursor(max(len(rows)-1, 0))
	}
}

func timerDetails(t scheduler.TimerInfo) string {
	var parts []string
	if t.Interval > 0 {
		parts = append(parts, "every "+t.Interval.String())
	}
	if t.Persistent {
		parts = append(parts, "persistent → "+t.Script)
	}
	if t.Device != "" {
		parts = append(parts, "waiting for "+t.Device)
	}
	if t.Running {
		parts = append(parts, "(running)")
	}
	return strings.Join(parts, " ")
}

func (m *console) refreshDetail() {
	d := m.devDetail
	if d == nil || d.ID != m.detailID {
		m.view.SetContent("loading " + m.detailID + "...")
		return
	}
	var b strings.Builder
	b.WriteString(styleTitle.Render(d.ID) + styleDim.Render("  "+d.Name+" ("+d.Type+")") + "\n\n")

	keys := make([]string, 0, len(d.State))
	for k := range d.State {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	b.WriteString(styleDim.Render("State") + "\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "  %-24s %s\n", k, fmtVal(d.State[k]))
	}

	if len(d.Stats) > 0 {
		attrs := make([]string, 0, len(d.Stats))
		for a := range d.Stats {
			attrs = append(attrs, a)
		}
		sort.Strings(attrs)
		b.WriteString("\n" + styleDim.Render(fmt.Sprintf("%-24s %-10s %10s %10s %10s %10s %12s %6s",
			"Last hour", "TREND", "LAST", "MIN", "MAX", "AVG", "RATE/MIN", "N")) + "\n")
		for _, a := range attrs {
			st := d.Stats[a]
			fmt.Fprintf(&b, "  %-22s %s %10.4g %10.4g %10.4g %10.4g %12.4g %6d\n",
				a, trendMark(st.Trend), st.Last, st.Min, st.Max, st.Avg, st.RatePerMin, st.Count)
		}
	}
	m.view.SetContent(b.String())
}

func trendMark(trend string) string {
	switch trend {
	case history.Rising:
		return styleErr.Render("↑ rising  ")
	case history.Falling:
		return lipgloss.NewStyle().Foreground(lipgloss.Color("14")).Render("↓ falling ")
	default:
		return styleDim.Render("→ stable  ")
	}
}

func until(t time.Time) string {
	d := time.Until(t).Truncate(time.Second)
	if d < 0 {
		return "due"
	}
	return d.String()
}

func fmtVal(v interface{}) string {
	switch x := v.(type) {
	case nil:
		return "-"
	case float64:
		return fmt.Sprintf("%g", x)
	case string:
		return x
	default:
		return fmt.Sprintf("%v", x)
	}
}

// summary is a one-line description of a device state: state first.
func summary(state map[string]interface{}) string {
	keys := make([]string, 0, len(state))
	for k := range state {
		if k == "linkquality" || k == "last_seen" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if (keys[i] == "state") != (keys[j] == "state") {
			return keys[i] == "state"
		}
		return keys[i] < keys[j]
	})
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+fmtVal(state[k]))
	}
	return strings.Join(parts, " ")
}

func (m *console) help() string {
	common := "←/→ tabs · ↑/↓ move · / filter · r reload config · q quit"
	switch m.tab {
	case tabDevices:
		if m.detail {
			return "esc back · ↑/↓ scroll · " + common
		}
		return "enter details · t toggle · " + common
	case tabTimers:
		return "d cancel timer · " + common
	case tabScenes:
		return "enter apply scene · " + common
	}
	return common
}

func (m *console) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.WindowTitle = "homescript console"
	return v
}

func (m *console) render() string {
	if m.width == 0 {
		return "loading..."
	}
	var b strings.Builder

	mqtt := styleOK.Render("● MQTT")
	if !m.status.MQTTConnected {
		mqtt = styleErr.Render("○ MQTT")
	}
	b.WriteString(styleTitle.Render("homescript "+m.status.Version) + "  " + mqtt +
		styleDim.Render(fmt.Sprintf("  up %s · devices %d · timers %d · scenes %d",
			m.status.Uptime, m.status.Devices, m.status.Timers, m.status.Scenes)) + "\n")

	tabs := make([]string, len(tabNames))
	for i, n := range tabNames {
		label := fmt.Sprintf("%d %s", i+1, n)
		if i == m.tab {
			tabs[i] = styleTabOn.Render(label)
		} else {
			tabs[i] = styleTab.Render(label)
		}
	}
	b.WriteString(lipgloss.JoinHorizontal(lipgloss.Top, tabs...) + "\n")

	if m.detail {
		b.WriteString(m.view.View())
	} else {
		b.WriteString(m.table.View())
	}
	b.WriteString("\n")

	switch {
	case m.err != nil:
		b.WriteString(styleErr.Render("error: " + m.err.Error()))
	case m.filter.Focused():
		b.WriteString(m.filter.View())
	case m.message != "" && time.Since(m.msgTime) < 5*time.Second:
		b.WriteString(styleWarn.Render(m.message))
	case m.filter.Value() != "":
		b.WriteString(styleDim.Render("filter: " + m.filter.Value() + " (esc clears)"))
	}
	b.WriteString("\n" + styleDim.Render(m.help()))
	return b.String()
}
