package tui

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
)

// dashboardModel surfaces squirrel's live state in one screen:
//
//   - the local agent's health (one-line probe of /v1/health)
//   - standing per-destination alarms
//   - runs currently in-flight (kind, volume, destination, elapsed)
//   - the per-(volume × target) coverage + durability grid (the "am I
//     safe?" panel, from the shared status query layer)
//   - the most recent terminal runs
//
// Data is pulled on each tickMsg via a single SQL pass plus one HTTP probe;
// both run as Bubble Tea commands so the UI never blocks on I/O.
type dashboardModel struct {
	store  *store.Store
	cfg    *config.Config
	client *agentClient

	width, height int

	data        dashboardData
	loaded      bool
	loadErr     error
	agentStatus agentStatus

	// tallies is the last offload count of each volume. The coverage grid,
	// rebuilt every tick, derives DURABLE and "offloadable now" from it. It is
	// empty until the first count lands and after a failed one, and never nil:
	// nil makes status count on the spot.
	tallies         map[string]status.OffloadReadiness
	countedAt       time.Time
	counting        bool
	countErr        error
	ticksSinceCount int
	// counts numbers the counts that landed, so that a fetch started before
	// the latest one is discarded.
	counts int
}

// countRefreshTicks is how many one-second ticks pass from the end of one
// offload count to the start of the next.
const countRefreshTicks = 15

// tallyLifetime is how long a count is shown. It outlasts the pause to the next
// count and that count on a large folder, and it ends a count left over from
// before the screen was away or the machine asleep.
const tallyLifetime = time.Minute

// countTimeout bounds one offload count, which runs the gate over every present
// file of every volume.
const countTimeout = 5 * time.Minute

// dashboardData is the snapshot rendered by the dashboard. Built fresh on
// each tick — there is no incremental update path, since the queries are
// trivial and the resulting struct is small.
type dashboardData struct {
	now        time.Time
	volumes    []store.Volume
	activeRuns []store.Run
	recentRuns []store.Run
	// coverage is the per-(volume × target) sync-coverage and durability
	// grid from the shared status query layer — the same facts and
	// severities `squirrel status` prints. Empty when no config is loaded
	// (the grid needs sync_to / offload_requires / cadences to render).
	coverage status.Report
	// alarms are the standing per-destination alarms (#157, F30). A verify
	// mismatch latches one until cleared; the dashboard shows them so the
	// trust surface answers "am I safe?" with a red panel, not silence.
	alarms []store.DestinationAlarm
	// contested are the standing contested-path freezes (#158, F27). A
	// peer-sync conflict latches one until an operator resolves it; the
	// dashboard shows them as a badge on *this* machine — the losing edge,
	// not only the hub — so a silently diverging file surfaces.
	contested []store.ContestedPath
}

type dashboardDataMsg struct {
	data   dashboardData
	err    error
	counts int
}

// dashboardCountMsg is the outcome of one offload count.
type dashboardCountMsg struct {
	tallies map[string]status.OffloadReadiness
	err     error
}

type agentStatus struct {
	configured bool
	reachable  bool
	lastErr    string
}

type agentStatusMsg agentStatus

func newDashboardModel(s *store.Store, cfg *config.Config) *dashboardModel {
	return &dashboardModel{store: s, cfg: cfg, tallies: map[string]status.OffloadReadiness{}}
}

// attachClient is called by the root model after construction so the
// dashboard can probe the agent. Done separately from newDashboardModel so
// the constructor stays narrow.
func (m *dashboardModel) attachClient(c *agentClient) { m.client = c }

// Init fetches the grid and then counts, so that the first screen waits for no
// count and a tally is refreshed the moment the user opens the dashboard.
func (m *dashboardModel) Init() tea.Cmd {
	return tea.Batch(tea.Sequence(m.fetchData(), m.countOffload()), m.probeAgent())
}

func (m *dashboardModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil
	case tickMsg:
		var count tea.Cmd
		if m.ticksSinceCount++; m.ticksSinceCount >= countRefreshTicks {
			count = m.countOffload()
		}
		return m, tea.Batch(m.fetchData(), count, m.probeAgent())
	case dashboardDataMsg:
		if msg.counts != m.counts {
			return m, nil
		}
		m.loaded = true
		m.loadErr = msg.err
		if msg.err == nil {
			m.data = msg.data
		}
		return m, nil
	case dashboardCountMsg:
		m.applyCount(msg)
		return m, nil
	case agentStatusMsg:
		m.agentStatus = agentStatus(msg)
		return m, nil
	}
	return m, nil
}

func (m *dashboardModel) View() string {
	if !m.loaded && m.loadErr == nil {
		return styleMuted.Render("loading…")
	}
	if m.loadErr != nil {
		return styleErr.Render(fmt.Sprintf("dashboard error: %v", m.loadErr))
	}
	sections := []string{
		m.renderAgentBlock(),
	}
	if drift := m.renderConfigDrift(); drift != "" {
		sections = append(sections, drift)
	}
	if keyFile := m.renderKeys(); keyFile != "" {
		sections = append(sections, keyFile)
	}
	if alarms := m.renderAlarms(); alarms != "" {
		sections = append(sections, alarms)
	}
	if contested := m.renderContested(); contested != "" {
		sections = append(sections, contested)
	}
	sections = append(sections,
		m.renderActiveRuns(),
		m.renderCoverage(),
		m.renderRecentRuns(),
	)
	return strings.Join(sections, "\n\n")
}

// renderConfigDrift shows the standing config-drift latch (#191, F9)
// directly under the agent block: it is a property of the agent process
// rather than of any volume or destination, and "the agent you see running
// is running yesterday's config" belongs next to "is the agent up?". It
// sits above the red panels despite being amber for the same reason — an
// alarm about a destination is read in the light of which config the agent
// is holding. Returns "" when the running config matches disk, so the
// section is absent on a healthy install.
func (m *dashboardModel) renderConfigDrift() string {
	d := m.data.coverage.ConfigDrift
	if d == nil {
		return ""
	}
	return styleWarn.Render("Config drift") + "\n" + status.ConfigDriftLabel(*d)
}

// renderKeys shows what the key file and its recovery kit need: the warnings,
// and the reminder to check the kit. Returns "" when they need nothing.
func (m *dashboardModel) renderKeys() string {
	k := m.data.coverage.Keys
	header := styleHeader.Render("Key file")
	var lines []string
	for _, warning := range k.Warnings {
		header = styleWarn.Render("Key file")
		lines = append(lines, warning)
	}
	if k.Reminder != "" {
		lines = append(lines, k.Reminder)
	}
	if len(lines) == 0 {
		return ""
	}
	return header + "\n" + strings.Join(lines, "\n")
}

// renderAlarms shows the standing per-destination alarms (#157, F30) high
// on the dashboard, right below agent health, because a latched verify
// mismatch is exactly the "am I safe?" answer the trust surface must not
// bury. Returns "" when nothing is in alarm so the section is absent on a
// healthy install rather than showing an empty green box.
func (m *dashboardModel) renderAlarms() string {
	if len(m.data.alarms) == 0 {
		return ""
	}
	header := styleErr.Render(fmt.Sprintf("Alarms (%d)", len(m.data.alarms)))
	rows := [][]string{{"DESTINATION", "KIND", "SINCE", "RUN", "DETAIL"}}
	for _, a := range m.data.alarms {
		rows = append(rows, []string{
			a.Destination,
			a.Kind,
			whenAgo(sql.NullInt64{Int64: a.RaisedAtNs, Valid: true}, m.data.now),
			fmt.Sprintf("#%d", a.RaisedRunID),
			a.Detail,
		})
	}
	colours := []lipgloss.Color{colourFailure, "", "", "", ""}
	return header + "\n" + renderTable(rows, colours)
}

// renderContested shows standing contested-path freezes (#158, F27) as a
// badge just below the alarms, because a divergent edit frozen on this
// machine is part of the "am I safe?" answer the trust surface must not
// bury. Returns "" when nothing is frozen so the section is absent on a
// healthy install. The count in the header is the badge the losing edge
// needs — the hub is no longer the only place the conflict is visible.
func (m *dashboardModel) renderContested() string {
	if len(m.data.contested) == 0 {
		return ""
	}
	header := styleErr.Render(fmt.Sprintf("Contested paths (%d)", len(m.data.contested)))
	rows := [][]string{{"VOLUME", "PATH", "PRESERVED AT", "SINCE"}}
	for _, c := range m.data.contested {
		rows = append(rows, []string{
			m.volumeName(sql.NullInt64{Int64: c.VolumeID, Valid: true}),
			c.Path,
			contestedPreservedCell(c.PreservedAtPath),
			whenAgo(sql.NullInt64{Int64: c.RaisedAtNs, Valid: true}, m.data.now),
		})
	}
	colours := []lipgloss.Color{colourFailure, "", "", ""}
	hint := styleMuted.Render("resolve with `squirrel conflicts resolve <volume> <path>`")
	return header + "\n" + renderTable(rows, colours) + "\n" + hint
}

// contestedPreservedCell renders the preserved-loser location, or a dash
// when the freeze record carries none (an initiator that learned of the
// freeze without a preserved path).
func contestedPreservedCell(p string) string {
	if p == "" {
		return "—"
	}
	return p
}

func (m *dashboardModel) renderAgentBlock() string {
	header := styleHeader.Render("Agent")
	var body string
	switch {
	case !m.agentStatus.configured:
		body = styleMuted.Render("no [agent] in config — Browse and history still work")
	case m.agentStatus.reachable:
		dot := lipgloss.NewStyle().Foreground(colourSuccess).Render("●")
		body = fmt.Sprintf("%s up   %s", dot, styleMuted.Render(m.client.baseURL))
	default:
		dot := lipgloss.NewStyle().Foreground(colourFailure).Render("●")
		errText := m.agentStatus.lastErr
		if errText == "" {
			errText = "unreachable"
		}
		body = fmt.Sprintf("%s down %s   %s", dot, styleMuted.Render(m.client.baseURL), styleErr.Render(errText))
	}
	return header + "\n" + body
}

func (m *dashboardModel) renderActiveRuns() string {
	header := styleHeader.Render(fmt.Sprintf("Active runs (%d)", len(m.data.activeRuns)))
	if len(m.data.activeRuns) == 0 {
		return header + "\n" + styleMuted.Render("nothing running")
	}
	rows := make([][]string, 0, len(m.data.activeRuns))
	rows = append(rows, []string{"ID", "KIND", "VOLUME", "DESTINATION", "ELAPSED"})
	for _, r := range m.data.activeRuns {
		rows = append(rows, []string{
			fmt.Sprintf("#%d", r.ID),
			r.Kind,
			m.volumeName(r.VolumeID),
			nullStr(r.Destination),
			elapsedSince(r.StartedAtNs, m.data.now),
		})
	}
	return header + "\n" + renderTable(rows, []lipgloss.Color{"", "", "", "", colourRunning})
}

// renderCoverage is the "am I safe?" panel: per volume, the per-target
// sync-coverage and durability grid from the shared status layer, replacing
// the old single LAST SYNC cell that hid a week-behind target behind a
// fresh ✓ (friction-log F16/F17/F23). Each volume gets a header line
// (name, path, index freshness, offloadable total) coloured by its worst
// level, then a target sub-table with the STATE and DURABLE cells coloured
// per target.
func (m *dashboardModel) renderCoverage() string {
	vols := m.data.coverage.Volumes
	header := styleHeader.Render(fmt.Sprintf("Coverage (%d)", len(vols)))
	if len(vols) == 0 {
		hint := "no volumes configured"
		if m.cfg == nil {
			hint = "no config loaded — coverage needs sync_to / offload_requires to render"
		}
		return header + "\n" + styleMuted.Render(hint)
	}
	blocks := []string{header}
	if m.countErr != nil {
		blocks = append(blocks, styleErr.Render(fmt.Sprintf("counting what offload would free failed: %v", m.countErr)))
	}
	for _, v := range vols {
		blocks = append(blocks, m.renderVolumeCoverage(v))
	}
	return strings.Join(blocks, "\n\n")
}

// renderVolumeCoverage renders one volume's coverage block: its target grid
// and, under it, its fleet block.
func (m *dashboardModel) renderVolumeCoverage(v status.VolumeStatus) string {
	dot := lipgloss.NewStyle().Foreground(levelColour(v.Level())).Render("●")
	title := fmt.Sprintf("%s %s  %s", dot, v.Name, styleMuted.Render(v.Path))
	meta := styleMuted.Render(fmt.Sprintf("index %s · %s",
		status.IndexLabel(v), status.OffloadLabel(v.Offload)))
	blocks := []string{title, meta, renderVolumeTargets(v.Targets)}
	for _, f := range v.VerifyFailures {
		blocks = append(blocks, styleWarn.Render(status.VerifyFailureLabel(f)))
	}
	// A volume with no targets can still live elsewhere — the hub's copy of
	// a volume an edge machine pushes to it names no target at all — so the
	// fleet block is appended either way.
	if fleet := renderVolumeFleet(v.Fleet); fleet != "" {
		blocks = append(blocks, fleet)
	}
	return strings.Join(blocks, "\n")
}

// renderVolumeTargets renders the volume's per-target coverage and
// durability rows, or the muted note that it declares none.
func renderVolumeTargets(targets []status.TargetStatus) string {
	if len(targets) == 0 {
		return styleMuted.Render("  no targets configured")
	}
	rows := [][]string{{"TARGET", "ROLE", "LAST SYNC", "STATE", "DURABLE", "METHOD", "EVIDENCE"}}
	for _, t := range targets {
		rows = append(rows, []string{
			t.Name, status.RoleLabel(t), status.LastSyncLabel(t), status.StateLabel(t),
			status.DurableLabel(t), status.MethodLabel(t), status.EvidenceLabel(t),
		})
	}
	lines := []string{renderTableColoured(rows, nil, coverageCellColour(targets))}
	for _, t := range targets {
		if line := status.NeverPushedLabel(t); line != "" {
			lines = append(lines, "  "+line)
		}
	}
	return strings.Join(lines, "\n")
}

// renderVolumeFleet renders the volume's fleet block — where else this
// volume lives and how current each copy is (#187) — directly under its
// target grid, so the two questions the same machine can answer about the
// same volume read as one block. Returns "" when the volume lives nowhere
// else, keeping a single-machine install's dashboard short.
func renderVolumeFleet(places []status.FleetPlace) string {
	if len(places) == 0 {
		return ""
	}
	rows := [][]string{{"FLEET", "KIND", "STATE", "MISSING", "LAST CHANGE", "LAST VERIFIED", "AS OF"}}
	for _, p := range places {
		rows = append(rows, []string{
			p.Name, string(p.Kind), status.FleetStateLabel(p), status.FleetMissingLabel(p),
			status.FleetChangeLabel(p), status.FleetVerifiedLabel(p), status.FleetAsOfLabel(p),
		})
	}
	return renderTableColoured(rows, nil, fleetCellColour(places))
}

// fleetCellColour paints the STATE column by each place's level, so "how
// current is this copy" reads at a glance the way the coverage grid's STATE
// and DURABLE columns do.
func fleetCellColour(places []status.FleetPlace) func(rowIdx, colIdx int) lipgloss.Color {
	const stateCol = 2
	return func(rowIdx, colIdx int) lipgloss.Color {
		if rowIdx == 0 || rowIdx > len(places) || colIdx != stateCol {
			return ""
		}
		return levelColour(places[rowIdx-1].Level)
	}
}

// coverageCellColour paints the STATE column by each target's coverage
// level and the DURABLE column by its durability level, so the two "am I
// safe?" dimensions read at a glance without decoding the words.
func coverageCellColour(targets []status.TargetStatus) func(rowIdx, colIdx int) lipgloss.Color {
	const stateCol, durableCol = 3, 4
	return func(rowIdx, colIdx int) lipgloss.Color {
		if rowIdx == 0 || rowIdx > len(targets) {
			return ""
		}
		t := targets[rowIdx-1]
		switch colIdx {
		case stateCol:
			return levelColour(t.SyncLevel)
		case durableCol:
			if t.Durability != nil {
				return levelColour(t.Durability.Level)
			}
		}
		return ""
	}
}

// levelColour maps a status level onto the dashboard palette. Neutral gets
// no colour (the default foreground) so informational cells don't shout.
func levelColour(l status.Level) lipgloss.Color {
	switch l {
	case status.LevelOK:
		return colourSuccess
	case status.LevelWarn:
		return colourWarning
	case status.LevelCritical:
		return colourFailure
	default:
		return ""
	}
}

func (m *dashboardModel) renderRecentRuns() string {
	header := styleHeader.Render(fmt.Sprintf("Recent runs (%d)", len(m.data.recentRuns)))
	if len(m.data.recentRuns) == 0 {
		return header + "\n" + styleMuted.Render("no runs yet")
	}
	rows := [][]string{{"ID", "KIND", "VOLUME", "STATUS", "WHEN", "DURATION", "FILES"}}
	colours := []lipgloss.Color{"", "", "", "", "", "", ""}
	for _, r := range m.data.recentRuns {
		rows = append(rows, []string{
			fmt.Sprintf("#%d", r.ID),
			r.Kind,
			m.volumeName(r.VolumeID),
			r.Status,
			whenAgo(r.EndedAtNs, m.data.now),
			runDuration(r),
			fmt.Sprintf("%d", r.FileCount),
		})
	}
	t := renderTableColoured(rows, colours, func(rowIdx, colIdx int) lipgloss.Color {
		if rowIdx == 0 || colIdx != 3 {
			return ""
		}
		return statusColour(rows[rowIdx][3])
	})
	return header + "\n" + t
}

func (m *dashboardModel) volumeName(id sql.NullInt64) string {
	if !id.Valid {
		return "—"
	}
	for _, v := range m.data.volumes {
		if v.ID == id.Int64 {
			return v.Name
		}
	}
	return fmt.Sprintf("vol#%d", id.Int64)
}

// fetchData loads the dashboard snapshot, its coverage grid judged from the
// tallies at hand.
func (m *dashboardModel) fetchData() tea.Cmd {
	tallies, counts := m.currentTallies(), m.counts
	return func() tea.Msg {
		// Use a tight per-fetch deadline so a stuck DB doesn't freeze the UI.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		data, err := loadDashboardData(ctx, m.store, m.cfg, tallies)
		return dashboardDataMsg{data: data, err: err, counts: counts}
	}
}

// currentTallies is the tallies while their count is recent enough to show.
func (m *dashboardModel) currentTallies() map[string]status.OffloadReadiness {
	if time.Now().Round(0).Sub(m.countedAt) >= tallyLifetime {
		return map[string]status.OffloadReadiness{}
	}
	return m.tallies
}

// countOffload returns the command that counts what offload would free and
// refuse in every volume, or nil while a count runs or no config is loaded.
func (m *dashboardModel) countOffload() tea.Cmd {
	if m.counting || m.cfg == nil {
		return nil
	}
	m.counting = true
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), countTimeout)
		defer cancel()
		report, err := status.Build(ctx, m.store, m.cfg)
		if err != nil {
			return dashboardCountMsg{err: err}
		}
		tallies := make(map[string]status.OffloadReadiness, len(report.Volumes))
		for _, v := range report.Volumes {
			tallies[v.Name] = v.Offload
		}
		return dashboardCountMsg{tallies: tallies}
	}
}

// applyCount takes over the tallies of a count. A failed count drops the
// earlier ones, so that DURABLE reads unknown until a count succeeds.
func (m *dashboardModel) applyCount(msg dashboardCountMsg) {
	m.counting, m.ticksSinceCount = false, 0
	m.countedAt = time.Now().Round(0)
	m.counts++
	m.countErr = msg.err
	m.tallies = msg.tallies
	if m.tallies == nil {
		m.tallies = map[string]status.OffloadReadiness{}
	}
}

func (m *dashboardModel) probeAgent() tea.Cmd {
	return func() tea.Msg {
		if m.client == nil || !m.client.configured() {
			return agentStatusMsg{configured: false}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err := m.client.health(ctx)
		st := agentStatusMsg{configured: true, reachable: err == nil}
		if err != nil {
			st.lastErr = err.Error()
		}
		return st
	}
}

// loadDashboardData runs the queries that back the dashboard. The
// recent-runs bucket comes from a bounded ListRuns scan (200 is plenty
// for "what happened today"); the coverage grid comes from the shared
// status query layer, which scans per (volume × target) so a target beyond
// the recent-runs window still surfaces correctly. The coverage build is
// skipped when no config is loaded — it needs sync_to / offload_requires /
// cadences — leaving the grid to render its own "no config" hint. tallies is
// status.Options.KnownTallies.
func loadDashboardData(ctx context.Context, s *store.Store, cfg *config.Config, tallies map[string]status.OffloadReadiness) (dashboardData, error) {
	now := time.Now()
	vols, err := s.ListVolumes(ctx)
	if err != nil {
		return dashboardData{}, fmt.Errorf("list volumes: %w", err)
	}
	runs, err := s.ListRuns(ctx, store.ListRunsOpts{Limit: 200, Descending: true})
	if err != nil {
		return dashboardData{}, fmt.Errorf("list runs: %w", err)
	}
	alarms, err := s.ListDestinationAlarms(ctx)
	if err != nil {
		return dashboardData{}, fmt.Errorf("list alarms: %w", err)
	}
	contested, err := s.ListContestedPaths(ctx)
	if err != nil {
		return dashboardData{}, fmt.Errorf("list contested paths: %w", err)
	}
	var coverage status.Report
	if cfg != nil {
		if coverage, err = status.BuildWithOptions(ctx, s, cfg, status.Options{KnownTallies: tallies}); err != nil {
			return dashboardData{}, fmt.Errorf("build coverage: %w", err)
		}
	}
	var active, recent []store.Run
	for _, r := range runs {
		if r.Status == store.RunStatusRunning {
			active = append(active, r)
			continue
		}
		if len(recent) < 10 {
			recent = append(recent, r)
		}
	}
	return dashboardData{
		now:        now,
		volumes:    vols,
		activeRuns: active,
		recentRuns: recent,
		coverage:   coverage,
		alarms:     alarms,
		contested:  contested,
	}, nil
}
