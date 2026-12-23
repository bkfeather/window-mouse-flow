//go:build windows

// Package helper implements the WindowMouseFlow permission helper.
//
// Background: a normal user process cannot inject input into elevated windows
// (UIPI) nor into the UAC secure desktop ("Winlogon" desktop). To control
// those, WindowMouseFlow installs a Windows service (LocalSystem) that spawns
// two SYSTEM workers in the active console session: one on the Default desktop
// and one directly on the Winlogon secure desktop. The GUI app forwards input
// frames over a named pipe; the default worker injects them locally or relays
// them to the secure-desktop worker depending on the active input desktop.
package helper

import "encoding/binary"

const (
	// ServiceName is the Windows service name (sc create WindowMouseFlowHelper ...).
	ServiceName = "WindowMouseFlowHelper"
	// LegacyServiceName is the service name used before 1.2.1; cleaned up on
	// install and uninstall.
	LegacyServiceName = "GoDeskFlowHelper"
	// PipeName is the named pipe between the GUI app and the SYSTEM worker.
	PipeName = `\\.\pipe\windowmouseflow-helper`

	// Input frame kinds (semantics match internal/kvm input messages).
	KindMouseAbs    byte = 1 // [nx uint16][ny uint16]
	KindMouseButton byte = 2 // [button uint8][down uint8]
	KindMouseWheel  byte = 3 // [dx int32][dy int32]
	KindKey         byte = 4 // [vk uint16][scan uint16][flags uint8]
)

// payloadLen returns the payload length (bytes after the kind byte) for a
// frame kind, or -1 for unknown kinds.
func payloadLen(kind byte) int {
	switch kind {
	case KindMouseAbs:
		return 4
	case KindMouseButton:
		return 2
	case KindMouseWheel:
		return 8
	case KindKey:
		return 5
	}
	return -1
}

func frameMouseAbs(nx, ny uint16) []byte {
	b := make([]byte, 5)
	b[0] = KindMouseAbs
	binary.LittleEndian.PutUint16(b[1:], nx)
	binary.LittleEndian.PutUint16(b[3:], ny)
	return b
}

func frameMouseButton(button uint8, down bool) []byte {
	d := byte(0)
	if down {
		d = 1
	}
	return []byte{KindMouseButton, button, d}
}

func frameMouseWheel(dx, dy int32) []byte {
	b := make([]byte, 9)
	b[0] = KindMouseWheel
	binary.LittleEndian.PutUint32(b[1:], uint32(dx))
	binary.LittleEndian.PutUint32(b[5:], uint32(dy))
	return b
}

func frameKey(vk, scan uint16, ext, up bool) []byte {
	b := make([]byte, 6)
	b[0] = KindKey
	binary.LittleEndian.PutUint16(b[1:], vk)
	binary.LittleEndian.PutUint16(b[3:], scan)
	var f byte
	if ext {
		f |= 1
	}
	if up {
		f |= 2
	}
	b[5] = f
	return b
}
