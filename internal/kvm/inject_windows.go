//go:build windows

package kvm

// InputInjector injects mouse/keyboard events on the controlled machine.
// The default implementation calls SendInput in-process. FlowService supplies
// a custom implementation that forwards events to the SYSTEM permission helper
// service when it is available (required for UAC secure desktop and elevated
// windows); this interface keeps the kvm package independent of that wiring.
type InputInjector interface {
	MouseAbs(nx, ny uint16)
	MouseButton(button uint8, down bool)
	MouseWheel(dx, dy int32)
	Key(vk, scan uint16, ext, up bool)
}

// LocalInjector returns the default in-process SendInput injector.
func LocalInjector() InputInjector { return localInjector{} }

type localInjector struct{}

func (localInjector) MouseAbs(nx, ny uint16)              { injectMouseAbsFn(nx, ny) }
func (localInjector) MouseButton(button uint8, down bool) { injectMouseButtonFn(button, down) }
func (localInjector) MouseWheel(dx, dy int32)             { injectMouseWheelFn(dx, dy) }
func (localInjector) Key(vk, scan uint16, ext, up bool)   { injectKeyFn(vk, scan, ext, up) }
