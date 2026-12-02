package tui

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"
	"github.com/leowzz/agent-sidecar/internal/ipc"
	"github.com/leowzz/agent-sidecar/internal/lsclient"
	"github.com/leowzz/agent-sidecar/internal/model"
	"github.com/leowzz/agent-sidecar/internal/store"
)

type Options struct {
	Demo     bool
	AutoJump bool
	Store    *store.Store
}

const (
	bucketPinned  model.Bucket = "pinned"
	bucketActive  model.Bucket = "active"
	bucketSettled model.Bucket = "settled"
)

type rowItem struct {
	isHeader bool
	bucket   model.Bucket
	title    string
	count    int
	session  *model.Session
}

type hitKind int

const (
	hitNone hitKind = iota
	hitHeader
	hitCard
)

type hitTarget struct {
	kind         hitKind
	bucket       model.Bucket
	rowIdx       int
	sessionID    string
	settleStartX int
	settleEndX   int // inclusive; 0 means no settle button on this screen line
}

type actionBtn struct {
	id     string
	label  string
	xStart int
	xEnd   int
}

type tickMsg time.Time

type snapshotMsg struct {
	snap *model.Snapshot
	err  error
}

type settledMsg struct {
	convID string
	title  string
	err    error
}

type toastMsg string

type appModel struct {
	opts        Options
	ipcClient   *ipc.Client
	directLS    *lsclient.Client
	width       int
	height      int
	snap        *model.Snapshot
	rows        []rowItem
	collapsed   map[model.Bucket]bool
	selectedID  string
	selectedIdx int
	hoverRowIdx int
	showSettled bool
	lineScroll  int // scroll offset in visual lines
	totalLines  int
	filterMode  bool
	filterText  string
	toast       string
	toastUntil  time.Time
	buttons     []actionBtn
	screenHits  map[int]hitTarget
}

const listStartY = 2 // line 0 = top header, line 1 = divider/filter

var (
	styleHeaderBar = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("231")).Background(lipgloss.Color("24"))
	styleDivider   = lipgloss.NewStyle().Foreground(lipgloss.Color("238"))
	styleCardSep   = lipgloss.NewStyle().Foreground(lipgloss.Color("236"))
	styleSubtle    = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	styleRepo      = lipgloss.NewStyle().Foreground(lipgloss.Color("248"))
	styleTitle     = lipgloss.NewStyle().Foreground(lipgloss.Color("255"))
	styleSelected  = lipgloss.NewStyle().Background(lipgloss.Color("236"))
	styleAttention = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("203"))
	styleWorking   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("220"))
	styleIdle      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("114"))
	styleSettleBtn = lipgloss.NewStyle().Foreground(lipgloss.Color("252")).Background(lipgloss.Color("238"))
	styleButton    = lipgloss.NewStyle().Foreground(lipgloss.Color("252")).Background(lipgloss.Color("236")).Padding(0, 1)
	styleToast     = lipgloss.NewStyle().Foreground(lipgloss.Color("229")).Background(lipgloss.Color("58"))
	styleInfoLine  = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
)

var badgeColors = []struct {
	fg lipgloss.Color
	bg lipgloss.Color
}{
	{lipgloss.Color("39"), lipgloss.Color("23")},  // cyan/blue (like RD)
	{lipgloss.Color("114"), lipgloss.Color("22")}, // green
	{lipgloss.Color("215"), lipgloss.Color("58")}, // amber
	{lipgloss.Color("177"), lipgloss.Color("53")}, // violet
	{lipgloss.Color("210"), lipgloss.Color("52")}, // coral
}

func Run(opts Options) error {
	if opts.Store == nil {
		opts.Store = store.New("")
	}
	m := newAppModel(opts)
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion())
	_, err := p.Run()
	return err
}

func newAppModel(opts Options) *appModel {
	if opts.Store == nil {
		opts.Store = store.New("")
	}
	return &appModel{
		opts:       opts,
		ipcClient:  ipc.NewClient(opts.Store.SocketPath()),
		directLS:   lsclient.FromEnv(),
		width:       40,
		height:      30,
		hoverRowIdx: -1,
		collapsed:   map[model.Bucket]bool{},
		screenHits:  map[int]hitTarget{},
	}
}

func (m *appModel) Init() tea.Cmd {
	return tea.Batch(m.fetchSnapshotCmd(false), tickEvery())
}

func tickEvery() tea.Cmd {
	return tea.Tick(2*time.Second, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

func (m *appModel) fetchSnapshotCmd(force bool) tea.Cmd {
	return func() tea.Msg {
		if m.opts.Demo {
			return snapshotMsg{snap: demoSnapshot()}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		// L1: Sidecar Unix Socket
		if snap, err := m.ipcClient.Snapshot(ctx, force); err == nil && snap != nil {
			store.EnrichRepoNames(snap.Sessions)
			m.opts.Store.ApplySettled(snap.Sessions)
			return snapshotMsg{snap: snap}
		}
		// L2: Direct LS env
		if m.directLS != nil && m.directLS.Configured() {
			remote, err := m.directLS.ListConversations(ctx, 50, false)
			if err == nil {
				hooks, _ := m.opts.Store.LoadAllHookStates()
				now := time.Now()
				sessions := model.Reconcile(remote, hooks, now, model.DefaultApprovalHeuristicThreshold)
				for i := range sessions {
					if sessions[i].TranscriptPath == "" {
						sessions[i].TranscriptPath = store.DefaultTranscriptPath(sessions[i].ID)
					}
				}
				store.EnrichRepoNames(sessions)
				m.opts.Store.ApplySettled(sessions)
				return snapshotMsg{snap: &model.Snapshot{
					GeneratedAt: now,
					DataSource:  "direct-ls",
					Writable:    true,
					Sessions:    sessions,
				}}
			}
		}
		// L3: Offline fallback
		snap, err := m.opts.Store.ScanLocalBrainSessions(40)
		if snap != nil {
			store.EnrichRepoNames(snap.Sessions)
			m.opts.Store.ApplySettled(snap.Sessions)
		}
		return snapshotMsg{snap: snap, err: err}
	}
}

func (m *appModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.clampScroll()
		return m, nil

	case tickMsg:
		return m, tea.Batch(m.fetchSnapshotCmd(false), tickEvery())

	case snapshotMsg:
		if msg.snap != nil {
			m.snap = msg.snap
			m.rebuildRows()
			m.clampScroll()
		} else if msg.err != nil {
			m.setToast("加载失败: " + msg.err.Error())
		}
		return m, nil

	case settledMsg:
		if msg.err != nil {
			m.setToast("操作失败: " + msg.err.Error())
			return m, nil
		}
		if m.snap != nil {
			for i := range m.snap.Sessions {
				if m.snap.Sessions[i].ID == msg.convID {
					m.snap.Sessions[i].Settled = !m.showSettled
					break
				}
			}
			m.rebuildRows()
			m.clampScroll()
		}
		if m.showSettled {
			m.setToast("已恢复: " + truncateWidth(msg.title, 18))
		} else {
			m.setToast("已收尾: " + truncateWidth(msg.title, 18))
		}
		return m, nil

	case toastMsg:
		m.setToast(string(msg))
		return m, nil

	case tea.KeyMsg:
		return m.handleKey(msg)

	case tea.MouseMsg:
		return m.handleMouse(msg)
	}
	return m, nil
}

func (m *appModel) listHeight() int {
	h := m.height - 4
	if h < 1 {
		return 1
	}
	return h
}

func (m *appModel) clampScroll() {
	maxScroll := max(0, m.totalLines-m.listHeight())
	if m.lineScroll > maxScroll {
		m.lineScroll = maxScroll
	}
	if m.lineScroll < 0 {
		m.lineScroll = 0
	}
}

func (m *appModel) ensureSelectedVisible() {
	start, height := m.rowLineSpan(m.selectedIdx)
	if start < m.lineScroll {
		m.lineScroll = start
	} else if start+height > m.lineScroll+m.listHeight() {
		m.lineScroll = start + height - m.listHeight()
	}
	m.clampScroll()
}

func (m *appModel) rowLineSpan(targetIdx int) (start int, height int) {
	line := 0
	for i, r := range m.rows {
		h := 3
		if r.isHeader {
			h = 1
		}
		if i == targetIdx {
			return line, h
		}
		line += h
	}
	return 0, 1
}

func (m *appModel) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.filterMode {
		switch msg.Type {
		case tea.KeyEsc, tea.KeyEnter:
			m.filterMode = false
		case tea.KeyBackspace:
			r := []rune(m.filterText)
			if len(r) > 0 {
				m.filterText = string(r[:len(r)-1])
				m.rebuildRows()
				m.clampScroll()
			}
		default:
			if msg.Type == tea.KeyRunes {
				m.filterText += string(msg.Runes)
				m.rebuildRows()
				m.clampScroll()
			}
		}
		return m, nil
	}

	switch msg.String() {
	case "q", "ctrl+c":
		return m, tea.Quit
	case "r":
		m.setToast("刷新中...")
		return m, m.fetchSnapshotCmd(true)
	case "/":
		m.filterMode = true
		return m, nil
	case "esc":
		if m.filterText != "" {
			m.filterText = ""
			m.rebuildRows()
			m.clampScroll()
		}
		return m, nil
	case "j", "down":
		m.moveSelection(1)
		return m, nil
	case "k", "up":
		m.moveSelection(-1)
		return m, nil
	case "enter", " ":
		if m.selectedIdx >= 0 && m.selectedIdx < len(m.rows) && m.rows[m.selectedIdx].isHeader {
			b := m.rows[m.selectedIdx].bucket
			m.collapsed[b] = !m.collapsed[b]
			m.rebuildRows()
			m.clampScroll()
			return m, nil
		}
		return m, m.openInAppCmd(m.currentSession())
	case "o":
		return m, m.openInAppCmd(m.currentSession())
	case "p":
		return m, m.togglePinCmd()
	case "a", "d":
		return m, m.settleSessionCmd(m.currentSession(), !m.showSettled)
	case "s":
		m.showSettled = !m.showSettled
		m.rebuildRows()
		m.clampScroll()
		return m, nil
	}
	return m, nil
}

func (m *appModel) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if msg.Action == tea.MouseActionMotion {
		if hit, ok := m.screenHits[msg.Y]; ok && hit.kind == hitCard {
			m.hoverRowIdx = hit.rowIdx
		} else {
			m.hoverRowIdx = -1
		}
		return m, nil
	}

	switch msg.Button {
	case tea.MouseButtonWheelUp:
		m.lineScroll = max(0, m.lineScroll-3)
		return m, nil

	case tea.MouseButtonWheelDown:
		m.lineScroll = min(max(0, m.totalLines-m.listHeight()), m.lineScroll+3)
		return m, nil

	case tea.MouseButtonLeft:
		if msg.Action != tea.MouseActionPress {
			return m, nil
		}
		// Bottom action bar
		if msg.Y == m.height-1 {
			for _, btn := range m.buttons {
				if msg.X >= btn.xStart && msg.X <= btn.xEnd {
					return m.triggerButton(btn.id)
				}
			}
			return m, nil
		}

		// List area exact hit-test
		hit, ok := m.screenHits[msg.Y]
		if !ok || hit.kind == hitNone {
			return m, nil
		}
		if hit.kind == hitHeader {
			m.collapsed[hit.bucket] = !m.collapsed[hit.bucket]
			m.rebuildRows()
			m.clampScroll()
			return m, nil
		}
		if hit.kind == hitCard && hit.rowIdx >= 0 && hit.rowIdx < len(m.rows) {
			sess := m.rows[hit.rowIdx].session
			if sess == nil {
				return m, nil
			}
			m.selectedIdx = hit.rowIdx
			m.selectedID = sess.ID

			// Clicked the [收尾]/[恢复] button on line 1 of this hovered card?
			if hit.settleEndX > 0 && msg.X >= hit.settleStartX && msg.X <= hit.settleEndX {
				return m, m.settleSessionCmd(sess, !m.showSettled)
			}

			// Keep completed/unread status until user explicitly settles or resumes the session.
			return m, m.openInAppCmd(sess)
		}
	}
	return m, nil
}

func (m *appModel) triggerButton(id string) (tea.Model, tea.Cmd) {
	switch id {
	case "refresh":
		m.setToast("刷新中...")
		return m, m.fetchSnapshotCmd(true)
	case "pin":
		return m, m.togglePinCmd()
	case "settle":
		m.showSettled = !m.showSettled
		m.rebuildRows()
		m.clampScroll()
		return m, nil
	case "filter":
		m.filterMode = !m.filterMode
		return m, nil
	case "quit":
		return m, tea.Quit
	}
	return m, nil
}

func (m *appModel) moveSelection(delta int) {
	if len(m.rows) == 0 {
		return
	}
	next := m.selectedIdx + delta
	if next < 0 {
		next = 0
	}
	if next >= len(m.rows) {
		next = len(m.rows) - 1
	}
	m.selectedIdx = next
	if !m.rows[next].isHeader && m.rows[next].session != nil {
		m.selectedID = m.rows[next].session.ID
	}
	m.ensureSelectedVisible()
}

func (m *appModel) currentSession() *model.Session {
	if m.selectedIdx >= 0 && m.selectedIdx < len(m.rows) && !m.rows[m.selectedIdx].isHeader {
		return m.rows[m.selectedIdx].session
	}
	for i := range m.rows {
		if !m.rows[i].isHeader && m.rows[i].session != nil {
			m.selectedIdx = i
			m.selectedID = m.rows[i].session.ID
			return m.rows[i].session
		}
	}
	return nil
}

func (m *appModel) rebuildRows() {
	m.rows = nil
	m.totalLines = 0
	if m.snap == nil {
		return
	}
	q := strings.ToLower(strings.TrimSpace(m.filterText))
	var pinned, active, working, settled []*model.Session
	for i := range m.snap.Sessions {
		s := &m.snap.Sessions[i]
		if q != "" {
			hay := strings.ToLower(s.RepoName + " " + s.Title + " " + s.StatusLabel + " " + s.ID)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		if s.Pinned {
			pinned = append(pinned, s)
		} else if s.Settled {
			settled = append(settled, s)
		} else if s.Bucket == model.BucketWorking {
			working = append(working, s)
		} else {
			active = append(active, s)
		}
	}

	foundIdx := -1
	addGroup := func(b model.Bucket, title string, items []*model.Session) {
		if len(items) == 0 && b != bucketActive {
			return
		}
		m.rows = append(m.rows, rowItem{
			isHeader: true,
			bucket:   b,
			title:    title,
			count:    len(items),
		})
		m.totalLines += 1
		if m.collapsed[b] {
			return
		}
		for _, s := range items {
			if s.ID == m.selectedID {
				foundIdx = len(m.rows)
			}
			m.rows = append(m.rows, rowItem{session: s})
			m.totalLines += 3
		}
	}

	if m.showSettled {
		addGroup(bucketSettled, "已收尾", settled)
	} else {
		// T3 Code vertical order: Pinned -> Active (needs_attention + unread done + idle) -> Working
		addGroup(bucketPinned, "★ 已固定", pinned)
		addGroup(bucketActive, "活跃 / 已完成未读", active)
		addGroup(model.BucketWorking, "运行中", working)
	}

	if foundIdx >= 0 {
		m.selectedIdx = foundIdx
	} else {
		m.selectedIdx = 0
		for i, r := range m.rows {
			if !r.isHeader && r.session != nil {
				m.selectedIdx = i
				m.selectedID = r.session.ID
				break
			}
		}
	}
}

func (m *appModel) markReadCmd(convID string) tea.Cmd {
	if m.opts.Demo {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := m.ipcClient.MarkRead(ctx, convID); err != nil {
			_ = m.opts.Store.MarkRead(convID)
		}
		return nil
	}
}

func (m *appModel) openInAppCmd(sess *model.Session) tea.Cmd {
	if sess == nil {
		return nil
	}
	title := strings.TrimSpace(sess.Title)
	autoJump := m.opts.AutoJump
	return func() tea.Msg {
		if runtime.GOOS != "darwin" {
			return toastMsg("已选中: " + title)
		}
		pb := exec.Command("pbcopy")
		pb.Stdin = strings.NewReader(title)
		_ = pb.Run()

		if !autoJump {
			_ = exec.Command("open", "-a", "Antigravity").Start()
			return toastMsg("已切到 Antigravity，按 Cmd+K → Cmd+V")
		}

		// Hardware key codes avoid Chinese IME interference:
		// Activate Antigravity -> Cmd+K (40) -> Cmd+A (0) -> Cmd+V (9) -> Return (36).
		script := `
tell application "Antigravity" to activate
delay 0.18
tell application "System Events"
	tell process "Antigravity"
		key code 40 using {command down}
		delay 0.22
		key code 0 using {command down}
		key code 9 using {command down}
		delay 0.28
		key code 36
	end tell
end tell
`
		out, err := exec.Command("osascript", "-e", script).CombinedOutput()
		if err != nil {
			_ = exec.Command("open", "-a", "Antigravity").Start()
			msg := strings.ToLower(string(out))
			if strings.Contains(msg, "not allowed") || strings.Contains(msg, "1002") || strings.Contains(msg, "assistive") {
				return toastMsg("已切App并复制标题(需给终端开辅助功能权限)")
			}
			return toastMsg("已切App并复制标题，请 Cmd+K 粘贴")
		}
		return toastMsg("已打开: " + truncateWidth(title, 20))
	}
}

func (m *appModel) togglePinCmd() tea.Cmd {
	sess := m.currentSession()
	if sess == nil {
		return nil
	}
	if m.opts.Demo {
		sess.Pinned = !sess.Pinned
		model.SortSessions(m.snap.Sessions)
		m.rebuildRows()
		return func() tea.Msg { return toastMsg("Demo: 已切换置顶") }
	}
	if m.snap == nil || !m.snap.Writable {
		return func() tea.Msg { return toastMsg("只读模式：需启用 Sidecar 才支持置顶") }
	}
	nextVal := !sess.Pinned
	id := sess.ID
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := m.updateAnnotations(ctx, id, map[string]any{"pinned": nextVal}); err != nil {
			return toastMsg("置顶失败: " + err.Error())
		}
		return toastMsg("已更新置顶")
	}
}

func (m *appModel) settleSessionCmd(sess *model.Session, settle bool) tea.Cmd {
	if sess == nil {
		return nil
	}
	if sess.Pinned && settle {
		return func() tea.Msg { return toastMsg("已固定会话不可直接收尾，请先按 p 取消置顶") }
	}
	id := sess.ID
	title := sess.Title
	if m.opts.Demo {
		return func() tea.Msg { return settledMsg{convID: id, title: title} }
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := m.ipcClient.SetSettled(ctx, id, settle); err != nil {
			// Fallback to direct local settled.json write so it always works locally without touching LS archive.
			err = m.opts.Store.SetSettled(id, settle)
			return settledMsg{convID: id, title: title, err: err}
		}
		return settledMsg{convID: id, title: title}
	}
}

func (m *appModel) updateAnnotations(ctx context.Context, convID string, ann map[string]any) error {
	if err := m.ipcClient.Update(ctx, convID, ann); err == nil {
		return nil
	}
	if m.directLS != nil && m.directLS.Configured() {
		return m.directLS.UpdateAnnotations(ctx, convID, ann)
	}
	return fmt.Errorf("未连接到 Sidecar")
}

func (m *appModel) setToast(msg string) {
	m.toast = msg
	m.toastUntil = time.Now().Add(4 * time.Second)
}

func (m *appModel) View() string {
	w := max(22, m.width)
	h := max(6, m.height)

	lines := make([]string, 0, h)
	lines = append(lines, m.renderTopBar(w))
	lines = append(lines, m.renderDividerOrFilter(w))

	lh := m.listHeight()
	listLines := m.renderListLines(w, lh)
	lines = append(lines, listLines...)

	lines = append(lines, m.renderInfoLine(w))
	lines = append(lines, m.renderBottomBar(w))

	return strings.Join(lines, "\n")
}

func (m *appModel) renderTopBar(w int) string {
	src := "…"
	counts := [3]int{}
	if m.snap != nil {
		src = m.snap.DataSource
		for _, s := range m.snap.Sessions {
			switch s.Bucket {
			case model.BucketNeedsAttention:
				counts[0]++
			case model.BucketWorking:
				counts[1]++
			default:
				counts[2]++
			}
		}
	}
	text := fmt.Sprintf(" ●%d ◐%d ✓%d  [%s]", counts[0], counts[1], counts[2], src)
	if w >= 42 {
		text = fmt.Sprintf(" AGY Sessions  ●%d ◐%d ✓%d  [%s]", counts[0], counts[1], counts[2], src)
	}
	return styleHeaderBar.Render(fitExactWidth(text, w))
}

func (m *appModel) renderDividerOrFilter(w int) string {
	if m.filterMode || m.filterText != "" {
		cursor := ""
		if m.filterMode {
			cursor = "▌"
		}
		return styleWorking.Render(fitExactWidth(" / "+m.filterText+cursor, w))
	}
	return styleDivider.Render(strings.Repeat("─", w))
}

type visualLine struct {
	text string
	hit  hitTarget
}

func (m *appModel) renderListLines(w, lh int) []string {
	m.screenHits = map[int]hitTarget{}
	if len(m.rows) == 0 {
		out := make([]string, lh)
		out[0] = styleSubtle.Render(fitExactWidth(" 暂无会话 (按 r 刷新)", w))
		return out
	}

	all := make([]visualLine, 0, m.totalLines)
	for i, r := range m.rows {
		if r.isHeader {
			arrow := "▾"
			if m.collapsed[r.bucket] {
				arrow = "▸"
			}
			raw := fitExactWidth(fmt.Sprintf(" %s %s (%d)", arrow, r.title, r.count), w)
			var styled string
			switch r.bucket {
			case bucketPinned:
				styled = styleWorking.Render(raw)
			case model.BucketNeedsAttention:
				styled = styleAttention.Render(raw)
			case model.BucketWorking:
				styled = styleWorking.Render(raw)
			default:
				styled = styleIdle.Render(raw)
			}
			all = append(all, visualLine{
				text: styled,
				hit:  hitTarget{kind: hitHeader, bucket: r.bucket, rowIdx: i},
			})
			continue
		}

		s := r.session
		showAction := i == m.hoverRowIdx
		line1, settleStart, settleEnd := renderCardMetaLine(s, w, i == m.selectedIdx, showAction, m.showSettled)
		line2 := renderCardTitleLine(s, w, i == m.selectedIdx)
		sep := styleCardSep.Render(" " + strings.Repeat("─", max(1, w-2)) + " ")

		all = append(all,
			visualLine{
				text: line1,
				hit: hitTarget{
					kind:         hitCard,
					rowIdx:       i,
					sessionID:    s.ID,
					settleStartX: settleStart,
					settleEndX:   settleEnd,
				},
			},
			visualLine{
				text: line2,
				hit: hitTarget{
					kind:      hitCard,
					rowIdx:    i,
					sessionID: s.ID,
				},
			},
			visualLine{
				text: sep,
				hit:  hitTarget{kind: hitNone},
			},
		)
	}

	m.totalLines = len(all)
	m.clampScroll()

	out := make([]string, 0, lh)
	end := min(len(all), m.lineScroll+lh)
	for idx := m.lineScroll; idx < end; idx++ {
		screenY := listStartY + len(out)
		m.screenHits[screenY] = all[idx].hit
		out = append(out, all[idx].text)
	}
	for len(out) < lh {
		out = append(out, "")
	}
	return out
}

// renderCardMetaLine renders Line 1 of a card:
// Default:  ●  RD  web-app                3天
// Hover:    ●  RD  web-app             [收尾]
func renderCardMetaLine(s *model.Session, w int, selected, hovered, inSettledView bool) (string, int, int) {
	iconChar := "○"
	iconStyle := styleSubtle
	switch s.Bucket {
	case model.BucketNeedsAttention:
		iconChar = "●"
		iconStyle = styleAttention
	case model.BucketWorking:
		iconChar = "◐"
		iconStyle = styleWorking
	default:
		if s.Unread {
			iconChar = "✦"
			iconStyle = styleIdle
		}
	}

	repo := strings.TrimSpace(s.RepoName)
	if repo == "" {
		repo = "antigravity"
	}
	badgeText := repoMonogram(repo)
	badgeStyle := badgeStyleFor(repo)

	rightRaw := formatAgeCN(s.UpdatedAt)
	settleStart, settleEnd := 0, 0
	var rightStyled string
	if hovered && (!s.Pinned || inSettledView) {
		if inSettledView {
			rightRaw = "[恢复]"
		} else {
			rightRaw = "[收尾]"
		}
		if w < 30 {
			rightRaw = "[✓]"
		}
		rw := runewidth.StringWidth(rightRaw)
		settleStart = w - 1 - rw
		settleEnd = w - 2
		rightStyled = styleSettleBtn.Render(rightRaw)
	} else {
		rightStyled = styleSubtle.Render(rightRaw)
	}
	rightW := runewidth.StringWidth(rightRaw)

	// Left fixed: " " (1) + icon (1) + " " (1) + " XX " (4) + " " (1) = 8 cells
	// Right fixed: " " (1) + rightW + " " (1) = 2 + rightW
	pinStr := ""
	if s.Pinned {
		pinStr = "★"
	}
	repoMax := w - (8 + 2 + rightW)
	if repoMax < 4 {
		repoMax = 4
	}
	repoFitted := fitExactWidth(pinStr+repo, repoMax)

	leftPart := " " + iconStyle.Render(iconChar) + " " + badgeStyle.Render(" "+badgeText+" ") + " " + styleRepo.Render(repoFitted)
	rightPart := " " + rightStyled + " "
	line := leftPart + rightPart

	if lipgloss.Width(line) > w {
		plain := fmt.Sprintf(" %s %s %s ", iconChar, truncateWidth(repo, max(4, w-rightW-5)), rightRaw)
		line = fitExactWidth(plain, w)
	}
	if selected {
		line = styleSelected.Render(leftPart) + styleSelected.Render(rightPart)
	}
	return line, settleStart, settleEnd
}

// renderCardTitleLine renders Line 2 of a card: clean bold session title (single line, CJK-safe).
func renderCardTitleLine(s *model.Session, w int, selected bool) string {
	shown := strings.TrimSpace(s.DisplayTitle)
	if shown == "" {
		shown = s.Title
	}
	cleanTitle := strings.Join(strings.Fields(shown), " ")
	prefix := "   "
	if selected {
		prefix = " ▸ "
	}
	inner := fitExactWidth(prefix+cleanTitle, w)
	if selected {
		return styleSelected.Bold(true).Foreground(lipgloss.Color("231")).Render(inner)
	}
	return styleTitle.Render(inner)
}

func repoMonogram(repo string) string {
	parts := strings.FieldsFunc(repo, func(r rune) bool {
		return r == '-' || r == '_' || r == '.' || r == '/' || unicode.IsSpace(r)
	})
	var letters []rune
	if len(parts) >= 2 {
		for _, p := range parts[:2] {
			rs := []rune(p)
			if len(rs) > 0 {
				letters = append(letters, unicode.ToUpper(rs[0]))
			}
		}
	} else {
		for _, r := range repo {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				letters = append(letters, unicode.ToUpper(r))
				if len(letters) == 2 {
					break
				}
			}
		}
	}
	for len(letters) < 2 {
		letters = append(letters, 'A')
	}
	// Ensure ASCII 2-cell monogram
	res := string(letters[:2])
	if runewidth.StringWidth(res) != 2 {
		return "AG"
	}
	return res
}

func badgeStyleFor(repo string) lipgloss.Style {
	sum := 0
	for _, r := range repo {
		sum += int(r)
	}
	c := badgeColors[sum%len(badgeColors)]
	return lipgloss.NewStyle().Bold(true).Foreground(c.fg).Background(c.bg)
}

func (m *appModel) renderInfoLine(w int) string {
	if m.toast != "" && time.Now().Before(m.toastUntil) {
		return styleToast.Render(fitExactWidth(" "+m.toast, w))
	}
	if s := m.currentSession(); s != nil {
		info := fmt.Sprintf(" %s · %s", s.StatusLabel, s.RepoName)
		return styleInfoLine.Render(fitExactWidth(info, w))
	}
	return styleSubtle.Render(fitExactWidth(" 点卡片打开会话 · 点[收尾]归档", w))
}

func (m *appModel) renderBottomBar(w int) string {
	settleLabel := "已收尾"
	if m.showSettled {
		settleLabel = "返回列表"
	}
	defs := []struct {
		id    string
		label string
	}{
		{"refresh", "刷新"},
		{"pin", "置顶"},
		{"settle", settleLabel},
		{"filter", "过滤"},
		{"quit", "退出"},
	}

	m.buttons = nil
	var parts []string
	cursorX := 0
	for _, d := range defs {
		rendered := styleButton.Render(d.label)
		bw := lipgloss.Width(rendered)
		if cursorX > 0 && cursorX+1+bw > w {
			break
		}
		if cursorX > 0 {
			cursorX++
		}
		m.buttons = append(m.buttons, actionBtn{
			id:     d.id,
			label:  d.label,
			xStart: cursorX,
			xEnd:   cursorX + bw - 1,
		})
		parts = append(parts, rendered)
		cursorX += bw
	}
	return strings.Join(parts, " ")
}

func formatAgeCN(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%d分", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d小时", int(d.Hours()))
	case d < 14*24*time.Hour:
		return fmt.Sprintf("%d天", int(d.Hours()/24))
	default:
		return t.Format("01-02")
	}
}

// truncateWidth truncates s to at most maxCols display cells (CJK-safe).
func truncateWidth(s string, maxCols int) string {
	if maxCols <= 0 {
		return ""
	}
	if runewidth.StringWidth(s) <= maxCols {
		return s
	}
	if maxCols == 1 {
		return "…"
	}
	return runewidth.Truncate(s, maxCols, "…")
}

// fitExactWidth truncates or right-pads s with spaces to exactly cols display cells.
func fitExactWidth(s string, cols int) string {
	t := truncateWidth(s, cols)
	w := runewidth.StringWidth(t)
	if w < cols {
		return t + strings.Repeat(" ", cols-w)
	}
	return t
}

func demoSnapshot() *model.Snapshot {
	now := time.Now()
	return &model.Snapshot{
		GeneratedAt: now,
		DataSource:  "demo",
		Writable:    true,
		Sessions: []model.Session{
			{
				ID:          "demo-att-1",
				RepoName:    "web-app",
				Title:       "请确认是否允许执行生产环境配置迁移脚本",
				Source:      "demo",
				Bucket:      model.BucketNeedsAttention,
				StatusLabel: "等待回答",
				Pinned:      true,
				UpdatedAt:   now.Add(-25 * time.Second),
			},
			{
				ID:          "demo-work-1",
				RepoName:    "agent-sidecar",
				Title:       "按两行卡片样式重构终端 Session 列表与收尾按钮",
				Source:      "demo",
				Bucket:      model.BucketWorking,
				StatusLabel: "执行工具: run_command",
				UpdatedAt:   now.Add(-3 * time.Minute),
			},
			{
				ID:          "demo-idle-1",
				RepoName:    "billing-service",
				Title:       "修复支付回调幂等校验并补充单元测试",
				Source:      "demo",
				Bucket:      model.BucketIdle,
				StatusLabel: "刚完成",
				Unread:      true,
				UpdatedAt:   now.Add(-4 * time.Hour),
			},
			{
				ID:          "demo-idle-2",
				RepoName:    "web-app",
				Title:       "重构定时任务重试逻辑与错误日志",
				Source:      "demo",
				Bucket:      model.BucketIdle,
				StatusLabel: "空闲",
				UpdatedAt:   now.Add(-72 * time.Hour),
			},
		},
	}
}
