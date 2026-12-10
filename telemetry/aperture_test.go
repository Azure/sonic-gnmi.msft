package main

import (
	"testing"

	gnmi "github.com/sonic-net/sonic-gnmi/gnmi_server"
)

func TestApplyApertureMode(t *testing.T) {
	if err := applyApertureMode(&gnmi.Config{Port: -1}); err == nil {
		t.Error("applyApertureMode() with no TCP port: want error")
	}

	cfg := &gnmi.Config{
		Port:                50052,
		UnixSocket:          "/var/run/gnmi/gnmi.sock",
		EnableTranslibWrite: true,
		EnableNativeWrite:   true,
	}
	if err := applyApertureMode(cfg); err != nil {
		t.Fatalf("applyApertureMode() error = %v", err)
	}
	if !cfg.ApertureMode || cfg.ApertureAllowlist.Len() == 0 {
		t.Errorf("aperture mode not enabled: mode %v, allowlist entries %d", cfg.ApertureMode, cfg.ApertureAllowlist.Len())
	}
	if cfg.EnableTranslibWrite || cfg.EnableNativeWrite {
		t.Error("writes still enabled")
	}
	if cfg.UnixSocket != "" {
		t.Errorf("UnixSocket = %q, want empty", cfg.UnixSocket)
	}
}
