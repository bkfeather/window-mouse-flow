//go:build windows

package kvm

import (
	"math"
	"testing"
	"time"
)

func newTestInputState(t *testing.T, side string) (*inputState, *serverSession, *[][2]int32) {
	t.Helper()
	warps := &[][2]int32{}
	origSet := setCursorPosFn
	setCursorPosFn = func(x, y int32) { *warps = append(*warps, [2]int32{x, y}) }
	t.Cleanup(func() { setCursorPosFn = origSet })
	srv := &Server{}
	sess := &serverSession{srv: srv, outCh: make(chan outEvent, 128), done: make(chan struct{})}
	st := &inputState{
		sess:     sess,
		screen:   screenRect{left: 0, top: 0, right: 1920, bottom: 1080, width: 1920, height: 1080},
		side:     side,
		peerW:    1920,
		peerH:    1080,
		anchorX:  960,
		anchorY:  540,
		lastX:    100,
		lastY:    100,
		prevX:    100,
		prevY:    100,
		downKeys: map[uint32]KeyEvent{},
	}
	return st, sess, warps
}

func drainEvents(sess *serverSession) []outEvent {
	var out []outEvent
	for {
		select {
		case ev := <-sess.outCh:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func absEvent(t *testing.T, ev outEvent) (uint16, uint16) {
	t.Helper()
	if ev.typ != MsgMouseAbs {
		t.Fatalf("expected MsgMouseAbs, got %d", ev.typ)
	}
	nx, ny, err := decodeMouseAbs(ev.payload)
	if err != nil {
		t.Fatal(err)
	}
	return nx, ny
}

func TestInputStateRightEdgeFlow(t *testing.T) {
	st, sess, warps := newTestInputState(t, SideRight)

	// A local move passes through untouched.
	if st.onMouse(MouseEvent{Kind: MouseMove, X: 600, Y: 540}) {
		t.Fatal("local move must not be blocked")
	}
	if sess.remote.Load() {
		t.Fatal("must still be local")
	}

	// Reaching the right edge while moving right enters the remote screen.
	if !st.onMouse(MouseEvent{Kind: MouseMove, X: 1919, Y: 540}) {
		t.Fatal("edge-crossing move must be blocked")
	}
	if !sess.remote.Load() {
		t.Fatal("expected remote mode after crossing the right edge")
	}
	if len(*warps) == 0 || (*warps)[0] != [2]int32{960, 540} {
		t.Fatalf("cursor should be warped to the anchor on enter, warps=%v", *warps)
	}
	evs := drainEvents(sess)
	if len(evs) != 1 {
		t.Fatalf("expected 1 entry abs event, got %d", len(evs))
	}
	nx, ny := absEvent(t, evs[0])
	wantNX := uint16(math.Round(switchEdgeMargin * 65535.0 / 1919))
	wantNY := uint16(math.Round(540 * 65535.0 / 1079))
	if nx != wantNX || ny != wantNY {
		t.Fatalf("entry abs = (%d,%d), want (%d,%d)", nx, ny, wantNX, wantNY)
	}

	// Remote move: deltas are computed relative to the anchor and accumulated
	// into the virtual cursor; the local cursor is re-warped every time.
	before := len(*warps)
	if !st.onMouse(MouseEvent{Kind: MouseMove, X: 970, Y: 545}) { // +10, +5 from anchor
		t.Fatal("remote move must be blocked")
	}
	if len(*warps) != before+1 || (*warps)[before] != [2]int32{960, 540} {
		t.Fatalf("cursor should be re-warped while remote, warps=%v", *warps)
	}
	evs = drainEvents(sess)
	if len(evs) != 1 {
		t.Fatalf("expected 1 abs event for remote move, got %d", len(evs))
	}
	nx, ny = absEvent(t, evs[0])
	if want := uint16(math.Round((switchEdgeMargin + 10) * 65535.0 / 1919)); nx != want {
		t.Fatalf("remote nx = %d, want %d", nx, want)
	}
	if want := uint16(math.Round(545 * 65535.0 / 1079)); ny != want {
		t.Fatalf("remote ny = %d, want %d", ny, want)
	}

	// A zero-delta event (e.g. the spurious move from our own warp) is ignored.
	if st.onMouse(MouseEvent{Kind: MouseMove, X: 960, Y: 540}) != true {
		t.Fatal("remote event must be blocked")
	}
	if evs = drainEvents(sess); len(evs) != 0 {
		t.Fatalf("zero-delta remote move should not emit, got %d", len(evs))
	}

	// Buttons, wheel and keys are forwarded and blocked while remote.
	st.onMouse(MouseEvent{Kind: MouseDown, Button: 1, X: 960, Y: 540})
	st.onMouse(MouseEvent{Kind: MouseUp, Button: 1, X: 960, Y: 540})
	st.onMouse(MouseEvent{Kind: MouseWheel, Delta: 120, X: 960, Y: 540})
	st.onMouse(MouseEvent{Kind: MouseWheel, Delta: -40, Horizontal: true, X: 960, Y: 540})
	evs = drainEvents(sess)
	if len(evs) != 4 || evs[0].typ != MsgMouseButton || evs[1].typ != MsgMouseButton || evs[2].typ != MsgMouseWheel || evs[3].typ != MsgMouseWheel {
		t.Fatalf("unexpected forwarded events: %+v", evs)
	}
	if dx, dy, _ := decodeMouseWheel(evs[2].payload); dx != 0 || dy != 120 {
		t.Fatalf("vertical wheel = (%d,%d)", dx, dy)
	}
	if dx, dy, _ := decodeMouseWheel(evs[3].payload); dx != -40 || dy != 0 {
		t.Fatalf("horizontal wheel = (%d,%d)", dx, dy)
	}

	// Keys go through; Ctrl+Alt+F12 releases held keys and returns locally.
	if !st.onKey(KeyEvent{VK: 0x41, Scan: 0x1E}) {
		t.Fatal("remote key down must be blocked")
	}
	st.onKey(KeyEvent{VK: vkLControl, Scan: 0x1D})
	st.onKey(KeyEvent{VK: vkLMenu, Scan: 0x38})
	drainEvents(sess)
	if !st.onKey(KeyEvent{VK: vkF12, Scan: 0x58}) {
		t.Fatal("hotkey must be blocked")
	}
	if sess.remote.Load() {
		t.Fatal("hotkey should return to local mode")
	}
	evs = drainEvents(sess)
	// Expect key-ups for A, Ctrl and Alt, and the cursor placed at the right edge.
	if len(evs) != 3 {
		t.Fatalf("expected 3 key-up events on return, got %d", len(evs))
	}
	for _, ev := range evs {
		if ev.typ != MsgKey {
			t.Fatalf("unexpected event type %d on return", ev.typ)
		}
		if _, _, _, up, err := decodeKey(ev.payload); err != nil || !up {
			t.Fatalf("expected key-up, got up=%v err=%v", up, err)
		}
	}
	last := (*warps)[len(*warps)-1]
	wantReturnX := int32(1920 - 1 - switchEdgeMargin)
	if last[0] != wantReturnX || last[1] != 545 {
		t.Fatalf("cursor on return = %v, want [%d 545]", last, wantReturnX)
	}
	if st.prevX != wantReturnX || st.prevY != 545 || st.lastX != wantReturnX || st.lastY != 545 {
		t.Fatalf("tracked position not reset on return: prev=(%d,%d) last=(%d,%d)", st.prevX, st.prevY, st.lastX, st.lastY)
	}

	// Back in local mode, moves pass through again.
	if st.onMouse(MouseEvent{Kind: MouseMove, X: 1800, Y: 545}) {
		t.Fatal("local move after return must not be blocked")
	}
}

func TestInputStateLeftEdgeFlow(t *testing.T) {
	st, sess, warps := newTestInputState(t, SideLeft)

	// Start at x=100 and move left to the edge.
	st.onMouse(MouseEvent{Kind: MouseMove, X: 1, Y: 0})
	if sess.remote.Load() {
		t.Fatal("must not enter remote before reaching the left edge")
	}
	if !st.onMouse(MouseEvent{Kind: MouseMove, X: 0, Y: 0}) {
		t.Fatal("left edge crossing must be blocked")
	}
	if !sess.remote.Load() {
		t.Fatal("expected remote mode after crossing the left edge")
	}
	evs := drainEvents(sess)
	if len(evs) != 1 {
		t.Fatalf("expected 1 entry abs event, got %d", len(evs))
	}
	nx, ny := absEvent(t, evs[0])
	wantEntryNX := uint16(math.Round((1920 - 1 - switchEdgeMargin) * 65535.0 / 1919))
	if nx != wantEntryNX || ny != 0 {
		t.Fatalf("left-side entry abs = (%d,%d), want (%d,0)", nx, ny, wantEntryNX)
	}

	// Entry lands 2px inside the remote screen, so a 1px rightward jitter
	// must NOT immediately return to the local machine.
	if !st.onMouse(MouseEvent{Kind: MouseMove, X: 960 + 1, Y: 540}) {
		t.Fatal("remote move must be blocked")
	}
	if !sess.remote.Load() {
		t.Fatal("1px jitter after entry must not leave the remote screen")
	}
	_ = drainEvents(sess)

	// Moving past the 2px margin to the right edge crosses back to the local machine.
	if !st.onMouse(MouseEvent{Kind: MouseMove, X: 960 + 40, Y: 540}) {
		t.Fatal("remote move must be blocked")
	}
	if sess.remote.Load() {
		t.Fatal("expected return to local when leaving the client's right edge")
	}
	last := (*warps)[len(*warps)-1]
	if last[0] != switchEdgeMargin {
		t.Fatalf("cursor on return = %v, want x=%d (margin inside local left edge)", last, switchEdgeMargin)
	}
	// key-up frames for held keys: none were held, so no frames.
	if evs = drainEvents(sess); len(evs) != 0 {
		t.Fatalf("expected no frames on immediate return, got %d", len(evs))
	}
}

func TestInputStateKeysIgnoredLocally(t *testing.T) {
	st, sess, _ := newTestInputState(t, SideRight)
	if st.onKey(KeyEvent{VK: 0x41, Scan: 0x1E}) {
		t.Fatal("local key must not be blocked")
	}
	if st.onKey(KeyEvent{VK: vkF12, Scan: 0x58}) {
		t.Fatal("F12 without modifiers must not be blocked locally")
	}
	time.Sleep(10 * time.Millisecond)
	if evs := drainEvents(sess); len(evs) != 0 {
		t.Fatalf("local keys must not be forwarded, got %d", len(evs))
	}
}

// TestInputStateEdgeVerticalSlideTriggers verifies that once the cursor is
// clamped at the shared edge (x cannot go further outward), sliding vertically
// along the edge (dx == 0) still enters the remote screen instead of staying
// stuck at the edge forever.
func TestInputStateEdgeVerticalSlideTriggers(t *testing.T) {
	// left side: cursor already at left edge, move vertically
	st, sess, _ := newTestInputState(t, SideLeft)
	st.prevX, st.prevY, st.lastX, st.lastY = 0, 100, 0, 100
	if !st.onMouse(MouseEvent{Kind: MouseMove, X: 0, Y: 120}) {
		t.Fatal("vertical move at left edge must be blocked")
	}
	if !sess.remote.Load() {
		t.Fatal("vertical slide at left edge must trigger enterRemote")
	}

	// right side: cursor already at right edge, move vertically
	st, sess, _ = newTestInputState(t, SideRight)
	st.prevX, st.prevY, st.lastX, st.lastY = 1919, 100, 1919, 100
	if !st.onMouse(MouseEvent{Kind: MouseMove, X: 1919, Y: 120}) {
		t.Fatal("vertical move at right edge must be blocked")
	}
	if !sess.remote.Load() {
		t.Fatal("vertical slide at right edge must trigger enterRemote")
	}
}
