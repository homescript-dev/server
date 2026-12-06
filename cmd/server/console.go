package main

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"homescript-server/internal/ai"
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

var tabNames = []string{"Devices", "Timers", "Events", "Logs", "Control"}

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
	rooms   []api.Room
	modes   api.Modes
	err     error
}

type actionMsg struct {
	text string
	err  error
}

// overlay is a full-screen text view over the tabs: a trace, an AI
// proposal or an AI explanation.
type overlay struct {
	kind     string // "trace", "proposal"
	title    string
	traceID  uint64
	proposal *ai.Proposal
	explain  string
}

type traceMsg struct {
	trace events.Trace
	err   error
}

type proposalMsg struct {
	p   ai.Proposal
	err error
}

type explainMsg struct {
	id   uint64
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
	rooms     []api.Room
	modes     api.Modes
	detailID  string
	eventSeq  uint64
	logSeq    uint64

	err     error
	message string
	msgTime time.Time

	ov        *overlay
	prompt    textinput.Model // AI request
	busy      string          // long-running AI request in progress
	busySince time.Time
	lastTrace events.Trace
}

func newConsole(c *api.Client) *console {
	st := table.DefaultStyles()
	st.Header = st.Header.Foreground(lipgloss.Color("244")).BorderStyle(lipgloss.NormalBorder()).BorderBottom(true)
	st.Selected = st.Selected.Foreground(lipgloss.Color("0")).Background(lipgloss.Color("12"))

	fi := textinput.New()
	fi.Prompt = "filter: "
	fi.Placeholder = "type to filter, enter to keep, esc to clear"

	pi := textinput.New()
	pi.Prompt = "AI> "
	pi.Placeholder = "describe an automation, e.g. turn the hall light off 5 minutes after motion stops"
	pi.CharLimit = 2000

	return &console{
		client: c,
		table:  table.New(table.WithFocused(true), table.WithStyles(st)),
		filter: fi,
		prompt: pi,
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
		if d.rooms, d.err = c.Rooms(); d.err != nil {
			return d
		}
		if d.modes, d.err = c.Modes(); d.err != nil {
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
			m.rooms, m.modes = msg.rooms, msg.modes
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
	case traceMsg:
		if msg.err != nil {
			m.flash("Trace", msg.err)
			return m, nil
		}
		id := uint64(0)
		if len(msg.trace.Chain) > 0 {
			id = msg.trace.Chain[0].Event.Seq
		}
		m.ov = &overlay{kind: "trace", title: "Why", traceID: id}
		m.view.SetContent(renderTrace(msg.trace, ""))
		m.view.GotoTop()
		m.lastTrace = msg.trace
		return m, nil
	case explainMsg:
		m.busy = ""
		if msg.err != nil {
			m.flash("AI", msg.err)
			return m, nil
		}
		if m.ov != nil && m.ov.kind == "trace" && m.ov.traceID == msg.id {
			m.ov.explain = msg.text
			m.view.SetContent(renderTrace(m.lastTrace, msg.text))
		}
		return m, nil
	case proposalMsg:
		m.busy = ""
		if msg.err != nil {
			m.flash("AI", msg.err)
			return m, nil
		}
		p := msg.p
		m.ov = &overlay{kind: "proposal", title: "AI proposal", proposal: &p}
		m.view.SetContent(renderProposal(p, m.width))
		m.view.GotoTop()
		return m, nil
	case tea.KeyPressMsg:
		return m.key(msg)
	}
	return m, nil
}

func (m *console) flash(what string, err error) {
	m.message, m.msgTime = what+": "+err.Error(), time.Now()
}

func appendCapped[T any](dst, src []T, max int) []T {
	dst = append(dst, src...)
	if len(dst) > max {
		dst = append([]T(nil), dst[len(dst)-max:]...)
	}
	return dst
}

func (m *console) key(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if k.String() == "ctrl+c" {
		return m, tea.Quit
	}
	if m.prompt.Focused() {
		switch k.String() {
		case "esc":
			m.prompt.Blur()
			return m, nil
		case "enter":
			text := strings.TrimSpace(m.prompt.Value())
			m.prompt.Blur()
			if text == "" {
				return m, nil
			}
			m.prompt.SetValue("")
			m.busy, m.busySince = "AI is writing the automation", time.Now()
			c := m.client
			return m, func() tea.Msg {
				p, err := c.Generate(text)
				return proposalMsg{p: p, err: err}
			}
		}
		var cmd tea.Cmd
		m.prompt, cmd = m.prompt.Update(k)
		return m, cmd
	}
	if m.ov != nil {
		return m.overlayKey(k)
	}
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
	case "a":
		if m.status.AI == "" {
			m.flash("AI", fmt.Errorf("not configured on the server (--ai-provider)"))
			return m, nil
		}
		if m.busy != "" {
			return m, nil
		}
		return m, m.prompt.Focus()
	case "w":
		if key := m.selectedKey(); m.tab == tabDevices && key != "" {
			c := m.client
			return m, func() tea.Msg {
				tr, err := c.Why(key)
				return traceMsg{trace: tr, err: err}
			}
		}
		return m, nil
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
			kind, name, _ := strings.Cut(key, ":")
			switch kind {
			case "mode":
				return m, m.action("Mode "+name, func() error { return m.client.SetMode(name) })
			case "scene":
				return m, m.action("Scene "+name+" applied", func() error { return m.client.ApplyScene(name) })
			}
			return m, nil
		case tabEvents:
			var id uint64
			fmt.Sscan(key, &id)
			c := m.client
			return m, func() tea.Msg {
				tr, err := c.Trace(id)
				return traceMsg{trace: tr, err: err}
			}
		}
		return m, nil
	case "t":
		if key := m.selectedKey(); m.tab == tabDevices && key != "" {
			return m, m.action("Toggled "+key, func() error {
				return m.client.SetDevice(key, map[string]interface{}{"state": "TOGGLE"})
			})
		}
		return m, nil
	case "o", "f":
		if key := m.selectedKey(); m.tab == tabScenes && strings.HasPrefix(key, "room:") {
			name := strings.TrimPrefix(key, "room:")
			state := map[string]string{"o": "ON", "f": "OFF"}[k.String()]
			return m, m.action("Room "+name+" "+state, func() error {
				return m.client.RoomSet(name, map[string]interface{}{"state": state})
			})
		}
		return m, nil
	case "u":
		if key := m.selectedKey(); m.tab == tabDevices && key != "" {
			return m, m.action("Automations resumed for "+key, func() error { return m.client.Release(key) })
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

func (m *console) overlayKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	ov := m.ov
	switch k.String() {
	case "esc", "q", "n":
		m.ov = nil
		m.refreshDetail() // give the viewport back to the device view
		return m, nil
	case "x":
		if ov.kind == "trace" && ov.traceID != 0 && m.busy == "" {
			if m.status.AI == "" {
				m.flash("AI", fmt.Errorf("not configured on the server (--ai-provider)"))
				return m, nil
			}
			m.busy, m.busySince = "AI is reading the trace", time.Now()
			id, c := ov.traceID, m.client
			return m, func() tea.Msg {
				text, err := c.Explain(id)
				return explainMsg{id: id, text: text, err: err}
			}
		}
	case "y":
		if ov.kind == "proposal" && !ov.proposal.Applied {
			id := ov.proposal.ID
			m.ov = nil
			return m, func() tea.Msg {
				written, err := m.client.ApplyProposal(id)
				return actionMsg{text: "Written: " + strings.Join(written, ", "), err: err}
			}
		}
	}
	var cmd tea.Cmd
	m.view, cmd = m.view.Update(k)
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
	m.prompt.SetWidth(max(m.width-6, 10))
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
				st := summary(d.State)
				if d.ManualUntil != nil {
					st = "✋ until " + d.ManualUntil.Format("15:04") + "  " + st
				}
				rows = append(rows, table.Row{d.ID, d.Type, st})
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
		cols = m.columns([]string{"KIND", "NAME", "DEVICES", "DETAILS"}, []int{6, 24, 7})
		for _, name := range m.modes.Modes {
			if m.match("mode", name) {
				details := ""
				if name == m.modes.Current {
					details = "● active"
				}
				rows = append(rows, table.Row{"mode", name, "", details})
				keys = append(keys, "mode:"+name)
			}
		}
		for _, s := range m.scenes {
			if m.match("scene", s.Name, s.Description) {
				rows = append(rows, table.Row{"scene", s.Name, fmt.Sprint(len(s.Devices)), s.Description})
				keys = append(keys, "scene:"+s.Name)
			}
		}
		for _, r := range m.rooms {
			if m.match("room", r.Name) {
				rows = append(rows, table.Row{"room", r.Name, fmt.Sprint(len(r.Devices)), strings.Join(r.Devices, ", ")})
				keys = append(keys, "room:"+r.Name)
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

// refreshDetail redraws the device detail view. The viewport is shared with
// overlays, so it does nothing while an overlay or no detail view is shown.
func (m *console) refreshDetail() {
	if m.ov != nil || !m.detail {
		return
	}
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
	if sel := m.findDevice(d.ID); sel != nil && sel.ManualUntil != nil {
		b.WriteString(styleWarn.Render("✋ changed by hand: automations leave it alone until "+sel.ManualUntil.Format("15:04")+" (u to resume)") + "\n\n")
	}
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
	if m.prompt.Focused() {
		return "enter send · esc cancel"
	}
	if m.ov != nil {
		switch m.ov.kind {
		case "trace":
			return "x explain with AI · ↑/↓ scroll · esc back"
		case "proposal":
			return "y write files · n/esc discard · ↑/↓ scroll"
		}
	}
	common := "←/→ tabs · ↑/↓ move · / filter · a AI automation · r reload · q quit"
	switch m.tab {
	case tabDevices:
		if m.detail {
			return "esc back · ↑/↓ scroll · " + common
		}
		return "enter details · w why · t toggle · u resume automations · " + common
	case tabEvents:
		return "enter why · " + common
	case tabTimers:
		return "d cancel timer · " + common
	case tabScenes:
		return "enter switch mode / apply scene · o/f room on/off · " + common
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
			m.status.Uptime, m.status.Devices, m.status.Timers, m.status.Scenes)) + modeBadge(m.status.Mode) + "\n")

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

	if m.ov != nil || m.detail {
		b.WriteString(m.view.View())
	} else {
		b.WriteString(m.table.View())
	}
	b.WriteString("\n")

	switch {
	case m.prompt.Focused():
		b.WriteString(m.prompt.View())
	case m.busy != "":
		b.WriteString(styleWarn.Render(fmt.Sprintf("%s %s… %ds", spinner(), m.busy, int(time.Since(m.busySince).Seconds()))))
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

func spinner() string {
	frames := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	return frames[int(time.Now().UnixMilli()/250)%len(frames)]
}

func describeEvent(e events.JournalEntry) string {
	target := e.Device
	if e.Attribute != "" {
		target += "." + e.Attribute
	}
	if target == "" {
		target = e.Topic
	}
	if target == "" {
		target = e.Type
	}
	s := fmt.Sprintf("#%d %s  %s  %s", e.Seq, e.Time.Format("15:04:05"), e.Source, target)
	if e.Value != nil {
		if e.Previous != nil && e.Changed {
			s += "  " + fmtVal(e.Previous) + " → " + fmtVal(e.Value)
		} else {
			s += "  = " + fmtVal(e.Value)
		}
	}
	return s
}

func describeCommand(c events.Command) string {
	keys := make([]string, 0, len(c.Attrs))
	for k := range c.Attrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + fmtVal(c.Attrs[k])
	}
	s := fmt.Sprintf("set %s {%s} by %s", c.Device, strings.Join(parts, ", "), c.Script)
	if c.Timer != "" {
		s += " (timer " + c.Timer + ")"
	}
	s += " at " + c.Time.Format("15:04:05")
	if c.Skipped != "" {
		s += "  [SKIPPED: " + c.Skipped + "]"
	}
	return s
}

func renderTrace(tr events.Trace, explanation string) string {
	if len(tr.Chain) == 0 {
		return "no data"
	}
	var b strings.Builder
	ev := tr.Chain[0].Event
	b.WriteString(styleTitle.Render(describeEvent(ev)) + "\n")
	if len(ev.ScriptNames) > 0 {
		b.WriteString(styleDim.Render("  scripts run: "+strings.Join(ev.ScriptNames, ", ")) + "\n")
	}

	b.WriteString("\n" + styleDim.Render("Why") + "\n")
	indent := "  "
	for i, step := range tr.Chain {
		if i > 0 {
			b.WriteString(indent + "← " + describeEvent(step.Event) + "\n")
			indent += "  "
		}
		switch {
		case step.Command != nil:
			b.WriteString(indent + "← " + describeCommand(*step.Command) + "\n")
			indent += "  "
			if step.Command.EventID == 0 {
				b.WriteString(indent + styleDim.Render("(sent manually)") + "\n")
			}
		case i == len(tr.Chain)-1 && step.Event.Manual:
			b.WriteString(indent + styleWarn.Render("← changed by hand: automations pause for this device") + "\n")
		case i == len(tr.Chain)-1 && step.Event.Source == "device":
			b.WriteString(indent + styleDim.Render("← the device reported it itself (physical switch, sensor, another app)") + "\n")
		case i == len(tr.Chain)-1:
			b.WriteString(indent + styleDim.Render("← "+step.Event.Source+" event") + "\n")
		}
	}

	if len(tr.Commands) > 0 || len(tr.Effects) > 0 {
		b.WriteString("\n" + styleDim.Render("What it caused") + "\n")
		for _, c := range tr.Commands {
			b.WriteString("  → " + describeCommand(c) + "\n")
			for _, e := range tr.Effects {
				if e.CauseCommand == c.Seq {
					b.WriteString("      ⇒ " + describeEvent(e) + "\n")
				}
			}
		}
	}

	if explanation != "" {
		b.WriteString("\n" + styleOK.Render("AI") + "\n" + explanation + "\n")
	}
	return b.String()
}

func renderProposal(p ai.Proposal, width int) string {
	var b strings.Builder
	b.WriteString(styleTitle.Render("Request: ") + p.Prompt + "\n\n")
	b.WriteString(p.Summary + "\n")
	if p.Notes != "" {
		b.WriteString("\n" + styleWarn.Render("Notes: ") + p.Notes + "\n")
	}
	b.WriteString(styleDim.Render(fmt.Sprintf("\n%s, %d attempt(s)\n", p.Model, p.Attempts)))
	rule := strings.Repeat("─", max(min(width, 100)-2, 10))
	for _, f := range p.Files {
		label := "new"
		if f.Exists {
			label = "REPLACES existing file (backup kept)"
		}
		b.WriteString("\n" + styleTitle.Render(f.Path) + "  " + styleWarn.Render(label) + "\n" + styleDim.Render(rule) + "\n")
		b.WriteString(f.Content)
		if !strings.HasSuffix(f.Content, "\n") {
			b.WriteString("\n")
		}
	}
	return b.String()
}

func modeBadge(mode string) string {
	if mode == "" {
		return ""
	}
	return "  " + styleTabOn.Render("mode "+mode)
}

func (m *console) findDevice(id string) *api.Device {
	for i := range m.devices {
		if m.devices[i].ID == id {
			return &m.devices[i]
		}
	}
	return nil
}
