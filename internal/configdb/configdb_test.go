package configdb

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type sampleCfg struct {
	Name    string `json:"name"`
	Port    int    `json:"port"`
	Enabled bool   `json:"enabled"`
}

func TestSaveLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lconf", "conf.mdb")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	// Missing record reports (false, nil) and leaves the target untouched.
	got := sampleCfg{Name: "default", Port: 24800}
	found, err := db.GetJSON("windowmouseflow", "app-config", &got)
	if err != nil || found || got.Name != "default" || got.Port != 24800 {
		t.Fatalf("missing record: found=%v err=%v got=%+v", found, err, got)
	}

	want := sampleCfg{Name: "我的电脑", Port: 25000, Enabled: true}
	if err := db.SaveJSON("windowmouseflow", "app-config", want); err != nil {
		t.Fatalf("save: %v", err)
	}
	var loaded sampleCfg
	found, err = db.GetJSON("windowmouseflow", "app-config", &loaded)
	if err != nil || !found || loaded != want {
		t.Fatalf("load: found=%v err=%v got=%+v want=%+v", found, err, loaded, want)
	}

	// Overwrite in place.
	want.Port = 26000
	if err := db.SaveJSON("windowmouseflow", "app-config", want); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	loaded = sampleCfg{}
	if _, err := db.GetJSON("windowmouseflow", "app-config", &loaded); err != nil || loaded.Port != 26000 {
		t.Fatalf("after overwrite: err=%v got=%+v", err, loaded)
	}

	// Other group is isolated.
	var other sampleCfg
	found, err = db.GetJSON("other-group", "app-config", &other)
	if err != nil || found {
		t.Fatalf("other group should be empty: found=%v err=%v", found, err)
	}

	// Close unblocks nothing but subsequent calls fail cleanly.
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	if _, err := db.GetJSON("windowmouseflow", "app-config", &loaded); !errors.Is(err, ErrClosed) {
		t.Fatalf("expected ErrClosed after close, got %v", err)
	}
	if err := db.SaveJSON("windowmouseflow", "app-config", want); !errors.Is(err, ErrClosed) {
		t.Fatalf("expected ErrClosed on save after close, got %v", err)
	}
}

func TestPersistAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lconf", "conf.mdb")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	want := sampleCfg{Name: "persisted", Port: 24800}
	if err := db.SaveJSON("windowmouseflow", "app-config", want); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	var loaded sampleCfg
	found, err := db2.GetJSON("windowmouseflow", "app-config", &loaded)
	if err != nil || !found || loaded != want {
		t.Fatalf("after reopen: found=%v err=%v got=%+v", found, err, loaded)
	}

	// Delete removes the record; a further read reports missing.
	if err := db2.Delete("windowmouseflow", "app-config"); err != nil {
		t.Fatal(err)
	}
	if found, err := db2.GetJSON("windowmouseflow", "app-config", &loaded); err != nil || found {
		t.Fatalf("after delete: found=%v err=%v", found, err)
	}
}

func TestConcurrentAccess(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "conf.mdb"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				cfg := sampleCfg{Name: "pc", Port: 24800 + i}
				if err := db.SaveJSON("windowmouseflow", "app-config", cfg); err != nil {
					t.Errorf("save: %v", err)
					return
				}
				var got sampleCfg
				if _, err := db.GetJSON("windowmouseflow", "app-config", &got); err != nil {
					t.Errorf("get: %v", err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestDefaultPathEnvOverride(t *testing.T) {
	custom := filepath.Join(t.TempDir(), "custom", "conf.mdb")
	t.Setenv(PathEnv, custom)
	p, err := DefaultPath()
	if err != nil || p != custom {
		t.Fatalf("DefaultPath() with %s = %q, %v; want %q", PathEnv, p, err, custom)
	}
}

func TestDefaultPath(t *testing.T) {
	t.Setenv(PathEnv, "")
	p, err := DefaultPath()
	if err != nil {
		t.Skipf("no user config dir: %v", err)
	}
	p = filepath.ToSlash(p)
	if !strings.HasSuffix(strings.ToLower(p), strings.ToLower("/WindowMouseFlow/lconf/conf.mdb")) {
		t.Fatalf("unexpected default path: %s", p)
	}
}

func TestDefaultLegacyPath(t *testing.T) {
	p, err := DefaultLegacyPath()
	if err != nil {
		t.Skipf("no user config dir: %v", err)
	}
	p = filepath.ToSlash(p)
	if !strings.HasSuffix(strings.ToLower(p), strings.ToLower("/GoDeskFlow/lconf/conf.mdb")) {
		t.Fatalf("unexpected legacy path: %s", p)
	}
}

func TestOpenReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conf.mdb")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	want := sampleCfg{Name: "legacy", Port: 24800}
	if err := db.SaveJSON(LegacyGroup, "app-config", want); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	var got sampleCfg
	found, err := ro.GetJSON(LegacyGroup, "app-config", &got)
	if err != nil || !found || got != want {
		t.Fatalf("readonly read: found=%v err=%v got=%+v", found, err, got)
	}
	if err := ro.SaveJSON(LegacyGroup, "app-config", want); err == nil {
		t.Fatal("SaveJSON on a read-only database should fail")
	}
	_ = ro.Close()
}
