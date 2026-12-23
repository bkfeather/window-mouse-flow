//go:build windows

package helper

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var logMu sync.Mutex

// logf appends a diagnostic line to %ProgramData%\WindowMouseFlow\helper.log.
// The service and the worker run without a console, so this file is the only
// way to diagnose helper problems.
func logf(format string, args ...any) {
	dir := filepath.Join(os.Getenv("ProgramData"), "WindowMouseFlow")
	if os.Getenv("ProgramData") == "" {
		dir = filepath.Join(os.TempDir(), "WindowMouseFlow")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	logMu.Lock()
	defer logMu.Unlock()
	f, err := os.OpenFile(filepath.Join(dir, "helper.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().Format("2006-01-02 15:04:05.000"), fmt.Sprintf(format, args...))
}

// Logf writes a line to the helper log file. Exported for the CLI modes.
func Logf(format string, args ...any) { logf(format, args...) }
