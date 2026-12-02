package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

func TestNarrowCJKTwoLineCardLayoutNeverWrapsOrOverflows(t *testing.T) {
	m := newAppModel(Options{Demo: true, AutoJump: false})
	m.width = 36
	m.height = 20
	m.snap = demoSnapshot()
	m.rebuildRows()

	out := m.View()
	lines := strings.Split(out, "\n")
	if len(lines) != m.height {
		t.Fatalf("rendered lines = %d, want exact height %d\n%s", len(lines), m.height, out)
	}
	for i, line := range lines {
		w := lipgloss.Width(line)
		if w > m.width {
			t.Errorf("line %d display width = %d > terminal width %d: %q", i, w, m.width, line)
		}
	}
}

func TestHoverRevealsSettleButtonAndClickSettlesWithoutOpening(t *testing.T) {
	m := newAppModel(Options{Demo: true, AutoJump: false})
	m.width = 40
	m.height = 24
	m.snap = demoSnapshot()
	m.rebuildRows()
	_ = m.View() // initial render without hover

	// Verify pinned card appears first under bucketPinned and never shows settle even on hover.
	if len(m.rows) == 0 || !m.rows[0].isHeader || m.rows[0].bucket != bucketPinned {
		t.Fatalf("expected top header to be pinned group, got %+v", m.rows[0])
	}

	var pinnedY, pinnedRow int
	var unpinnedY, unpinnedRow int
	var targetID string
	for y, hit := range m.screenHits {
		if hit.kind != hitCard {
			continue
		}
		if hit.settleEndX != 0 {
			t.Fatalf("expected settle button hidden before hover, got settleEndX=%d", hit.settleEndX)
		}
		sess := m.rows[hit.rowIdx].session
		if sess.Pinned && pinnedRow == 0 {
			pinnedY, pinnedRow = y, hit.rowIdx
		}
		if !sess.Pinned && targetID == "" {
			unpinnedY, unpinnedRow = y, hit.rowIdx
			targetID = hit.sessionID
		}
	}
	if pinnedRow == 0 || targetID == "" {
		t.Fatal("expected both a pinned and an unpinned card in demo snapshot")
	}

	// Hover pinned card -> must still NOT reveal [收尾]
	_, _ = m.handleMouse(tea.MouseMsg{X: 10, Y: pinnedY, Action: tea.MouseActionMotion})
	_ = m.View()
	for _, hit := range m.screenHits {
		if hit.kind == hitCard && hit.rowIdx == pinnedRow && hit.settleEndX != 0 {
			t.Fatalf("pinned card must not show [收尾] on hover")
		}
	}

	// Hover unpinned card -> reveals [收尾] hitbox on line 1
	_, _ = m.handleMouse(tea.MouseMsg{X: 10, Y: unpinnedY, Action: tea.MouseActionMotion})
	if m.hoverRowIdx != unpinnedRow {
		t.Fatalf("hoverRowIdx = %d, want %d", m.hoverRowIdx, unpinnedRow)
	}
	_ = m.View()

	var clickY, clickX int
	for y, hit := range m.screenHits {
		if hit.kind == hitCard && hit.rowIdx == unpinnedRow && hit.settleEndX > 0 {
			clickY = y
			clickX = hit.settleStartX
			break
		}
	}
	if clickX == 0 {
		t.Fatal("expected [收尾] button hitbox after hovering unpinned card")
	}

	_, cmd := m.handleMouse(tea.MouseMsg{
		X:      clickX,
		Y:      clickY,
		Button: tea.MouseButtonLeft,
		Action: tea.MouseActionPress,
	})
	if cmd == nil {
		t.Fatal("expected settle command on clicking [收尾]")
	}
	msg := cmd()
	settled, ok := msg.(settledMsg)
	if !ok {
		t.Fatalf("expected settledMsg, got %T (%v)", msg, msg)
	}
	if settled.convID != targetID {
		t.Fatalf("settled convID = %q, want %q", settled.convID, targetID)
	}
}
