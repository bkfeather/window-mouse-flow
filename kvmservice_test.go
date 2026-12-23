package main

import (
	"path/filepath"
	"testing"

	"changeme/internal/configdb"
	"changeme/internal/kvm"
)

func TestNormalizeConfig(t *testing.T) {
	cfg := normalizeConfig(AppConfig{})
	if cfg.Name == "" || cfg.Port != kvm.DefaultPort || cfg.Side != kvm.SideRight || cfg.LastMode != "" {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
	if cfg.AutoConnect {
		t.Fatal("normalizeConfig should not invent AutoConnect; defaults come from defaultConfig()")
	}

	cfg = normalizeConfig(AppConfig{
		Name: "  pc-1  ", Port: 0, Side: "top", ServerAddr: "  10.0.0.2:24800 ",
		AutoStart: true, AutoConnect: true, LastMode: "weird",
	})
	if cfg.Name != "pc-1" || cfg.Port != kvm.DefaultPort || cfg.Side != kvm.SideRight || cfg.ServerAddr != "10.0.0.2:24800" || cfg.LastMode != "" {
		t.Fatalf("unexpected normalized config: %+v", cfg)
	}
	if !cfg.AutoStart || !cfg.AutoConnect {
		t.Fatalf("bool flags lost: %+v", cfg)
	}

	cfg = normalizeConfig(AppConfig{Name: "n", Port: 25000, Side: kvm.SideLeft, LastMode: kvm.RoleServer})
	if cfg.Port != 25000 || cfg.Side != kvm.SideLeft || cfg.LastMode != kvm.RoleServer {
		t.Fatalf("valid values changed: %+v", cfg)
	}
}

func TestValidateConfig(t *testing.T) {
	cfg := AppConfig{Name: "  ", Port: 26000, Side: kvm.SideLeft}
	if err := validateConfig(&cfg); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if cfg.Name != kvm.DefaultName() {
		t.Fatalf("empty name should default to hostname, got %q", cfg.Name)
	}

	if err := validateConfig(&AppConfig{Port: 0, Side: kvm.SideRight}); err == nil {
		t.Fatal("port 0 should be rejected")
	}
	if err := validateConfig(&AppConfig{Port: 70000, Side: kvm.SideRight}); err == nil {
		t.Fatal("port 70000 should be rejected")
	}
	if err := validateConfig(&AppConfig{Port: 24800, Side: "top"}); err == nil {
		t.Fatal("invalid side should be rejected")
	}
}

func newTestFlowService(t *testing.T) (*FlowService, *configdb.DB) {
	t.Helper()
	db, err := configdb.Open(filepath.Join(t.TempDir(), "lconf", "conf.mdb"))
	if err != nil {
		t.Fatalf("open config db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s := NewFlowService()
	s.db = db
	s.dbPath = db.Path()
	return s, db
}

func TestConfigPersistence(t *testing.T) {
	s, db := newTestFlowService(t)

	// Simulate a successful client connection: backend remembers the mode and
	// the connection parameters in the local database.
	s.rememberConfig(func(c *AppConfig) {
		c.Name = "书房电脑"
		c.LastMode = kvm.RoleClient
		c.ServerAddr = "192.168.1.10:24800"
		c.Port = 25100
		c.Side = kvm.SideLeft
		c.AutoConnect = true
	})

	// A fresh service opening the same database must see the saved values
	// (defaults first, then the JSON record overrides the fields it contains).
	fresh := NewFlowService()
	fresh.db = db
	cfg := defaultConfig()
	found, err := db.GetJSON(configGroup, configKey, &cfg)
	if err != nil || !found {
		t.Fatalf("load saved config: found=%v err=%v", found, err)
	}
	cfg = normalizeConfig(cfg)
	if cfg.Name != "书房电脑" || cfg.LastMode != kvm.RoleClient || cfg.ServerAddr != "192.168.1.10:24800" ||
		cfg.Port != 25100 || cfg.Side != kvm.SideLeft || !cfg.AutoConnect {
		t.Fatalf("loaded config mismatch: %+v", cfg)
	}
	_ = fresh
}

func TestSaveConfigValidationAndPersist(t *testing.T) {
	s, db := newTestFlowService(t)
	s.cfg = defaultConfig()
	s.cfg.LastMode = kvm.RoleServer

	// Invalid port is rejected and leaves the current config untouched.
	bad := s.cfg
	bad.Port = 0
	if _, err := s.SaveConfig(bad); err == nil {
		t.Fatal("expected error for invalid port")
	}
	if got := s.GetConfig(); got.Port != kvm.DefaultPort {
		t.Fatalf("config changed after rejected save: %+v", got)
	}

	// Valid save persists; backend-managed LastMode cannot be changed by the UI.
	next := AppConfig{
		Name: "测试机", Port: 25200, Side: kvm.SideLeft, ServerAddr: "10.0.0.5",
		AutoStart: false, AutoConnect: false, LastMode: kvm.RoleClient,
	}
	saved, err := s.SaveConfig(next)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if saved.LastMode != kvm.RoleServer {
		t.Fatalf("LastMode should be preserved by backend, got %q", saved.LastMode)
	}
	if saved.Name != "测试机" || saved.Port != 25200 || saved.Side != kvm.SideLeft || saved.ServerAddr != "10.0.0.5" {
		t.Fatalf("unexpected saved config: %+v", saved)
	}
	if got := s.GetConfig(); got != saved {
		t.Fatalf("in-memory config not updated: %+v", got)
	}
	var stored AppConfig
	found, err := db.GetJSON(configGroup, configKey, &stored)
	if err != nil || !found {
		t.Fatalf("read stored config: found=%v err=%v", found, err)
	}
	if stored != saved {
		t.Fatalf("stored config = %+v, want %+v", stored, saved)
	}

	// Toggling AutoStart requires the Wails autostart manager; without a
	// running application it fails cleanly and does not persist.
	withAuto := s.GetConfig()
	withAuto.AutoStart = true
	if _, err := s.SaveConfig(withAuto); err == nil {
		t.Fatal("expected autostart error without a running Wails app")
	}
	if got := s.GetConfig(); got.AutoStart {
		t.Fatalf("config should be unchanged after failed autostart toggle: %+v", got)
	}
}

func TestTransferSnapshot(t *testing.T) {
	s := NewFlowService()
	if got := s.GetTransfers(); len(got) != 0 {
		t.Fatalf("fresh service should have no transfers, got %+v", got)
	}

	s.recordTransfer(kvm.TransferEvent{Direction: "recv", State: "pending", Count: 2, BytesTotal: 100})
	s.recordTransfer(kvm.TransferEvent{Direction: "recv", State: "progress", Index: 1, Count: 2, BytesDone: 40, BytesTotal: 100, Current: "a.txt"})
	s.recordTransfer(kvm.TransferEvent{Direction: "send", State: "done", Count: 1, BytesDone: 10, BytesTotal: 10, Current: "b.txt"})

	got := s.GetTransfers()
	if len(got) != 2 || got[0].Direction != "recv" || got[0].State != "progress" || got[0].BytesDone != 40 ||
		got[1].Direction != "send" || got[1].State != "done" {
		t.Fatalf("unexpected transfer snapshot: %+v", got)
	}

	// A cancelled transfer is removed from the snapshot.
	s.recordTransfer(kvm.TransferEvent{Direction: "recv", State: "cancelled"})
	got = s.GetTransfers()
	if len(got) != 1 || got[0].Direction != "send" {
		t.Fatalf("cancelled direction should be removed: %+v", got)
	}
}
