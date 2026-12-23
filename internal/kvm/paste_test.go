//go:build windows

package kvm

import "testing"

func TestPasteManagerHandleKey(t *testing.T) {
	origFG, origOwn := foregroundWindowFn, isOwnWindowFn
	t.Cleanup(func() {
		foregroundWindowFn = origFG
		isOwnWindowFn = origOwn
	})
	const fg uintptr = 0x1111
	own := false
	foregroundWindowFn = func() uintptr { return fg }
	isOwnWindowFn = func(hwnd uintptr) bool { return own }

	pm := &pasteManager{pasteCh: make(chan uintptr, 1), doneCh: make(chan struct{})}

	// Nothing pending: Ctrl+V passes through.
	if pm.handleKey(KeyEvent{VK: vkLControl, Scan: 0x1D}) {
		t.Fatal("Ctrl down must pass while idle")
	}
	if pm.handleKey(KeyEvent{VK: vkV, Scan: 0x2F}) {
		t.Fatal("Ctrl+V must pass while idle")
	}
	pm.handleKey(KeyEvent{VK: vkLControl, Scan: 0x1D, Up: true})

	// Pending offer: Ctrl+V is swallowed and the paste is queued with the
	// foreground window handle.
	pm.active.Store(true)
	pm.handleKey(KeyEvent{VK: vkLControl, Scan: 0x1D})
	if !pm.handleKey(KeyEvent{VK: vkV, Scan: 0x2F}) {
		t.Fatal("Ctrl+V should be suppressed while an offer is pending")
	}
	select {
	case h := <-pm.pasteCh:
		if h != fg {
			t.Fatalf("queued hwnd = %#x, want %#x", h, fg)
		}
	default:
		t.Fatal("paste was not queued")
	}
	if pm.handleKey(KeyEvent{VK: vkV, Scan: 0x2F, Up: true}) {
		t.Fatal("V key-up must pass")
	}
	if pm.handleKey(KeyEvent{VK: vkLControl, Scan: 0x1D, Up: true}) {
		t.Fatal("Ctrl key-up must pass")
	}

	// Ctrl+Shift+V and Ctrl+Alt+V are not plain pastes.
	pm.handleKey(KeyEvent{VK: vkLControl, Scan: 0x1D})
	pm.handleKey(KeyEvent{VK: vkLShift, Scan: 0x2A})
	if pm.handleKey(KeyEvent{VK: vkV, Scan: 0x2F}) {
		t.Fatal("Ctrl+Shift+V must pass")
	}
	pm.handleKey(KeyEvent{VK: vkLShift, Scan: 0x2A, Up: true})
	pm.handleKey(KeyEvent{VK: vkLMenu, Scan: 0x38})
	if pm.handleKey(KeyEvent{VK: vkV, Scan: 0x2F}) {
		t.Fatal("Ctrl+Alt+V must pass")
	}
	pm.handleKey(KeyEvent{VK: vkLMenu, Scan: 0x38, Up: true})

	// Ctrl+V inside our own window is left alone.
	own = true
	if pm.handleKey(KeyEvent{VK: vkV, Scan: 0x2F}) {
		t.Fatal("Ctrl+V in our own window must pass")
	}
	own = false

	// While a pull is running the key is swallowed but no second paste queued.
	pm.pullingAt.Store(true)
	if !pm.handleKey(KeyEvent{VK: vkV, Scan: 0x2F}) {
		t.Fatal("Ctrl+V during a pull must be swallowed")
	}
	select {
	case <-pm.pasteCh:
		t.Fatal("must not queue another paste while pulling")
	default:
	}
	pm.pullingAt.Store(false)

	// Client handler: synthetic injects pass, server-forwarded injects and
	// physical keys are treated as user input.
	if pm.handleClientKey(KeyEvent{VK: vkV, Scan: 0x2F, Injected: true, Extra: 0}) {
		t.Fatal("synthetic injected key must pass through")
	}
	if pm.handleClientKey(KeyEvent{VK: vkV, Scan: 0x2F, Injected: true, Extra: extraInfoSynthetic}) {
		t.Fatal("synthetic injected key must pass through")
	}
	if !pm.handleClientKey(KeyEvent{VK: vkV, Scan: 0x2F, Injected: true, Extra: extraInfoForwarded}) {
		t.Fatal("server-forwarded Ctrl+V must be intercepted")
	}
	<-pm.pasteCh
	if !pm.handleClientKey(KeyEvent{VK: vkV, Scan: 0x2F}) {
		t.Fatal("physical Ctrl+V must be intercepted")
	}
	<-pm.pasteCh

	// resetModifiers clears the hook-thread modifier state.
	pm.resetModifiers()
	if pm.handleKey(KeyEvent{VK: vkV, Scan: 0x2F}) {
		t.Fatal("plain V must pass after resetModifiers")
	}

	// Once the offer is cleared everything passes, even forwarded keys.
	pm.resetModifiers()
	pm.active.Store(false)
	pm.handleKey(KeyEvent{VK: vkLControl, Scan: 0x1D})
	if pm.handleClientKey(KeyEvent{VK: vkV, Scan: 0x2F, Injected: true, Extra: extraInfoForwarded}) {
		t.Fatal("no pending offer -> forwarded Ctrl+V must pass")
	}
}
