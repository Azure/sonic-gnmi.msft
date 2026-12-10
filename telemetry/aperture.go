package main

import (
	"errors"

	log "github.com/golang/glog"
	gnmi "github.com/sonic-net/sonic-gnmi/gnmi_server"
)

// applyApertureMode configures cfg as the read-only Aperture gNMI relay:
// TCP only, no writes, and the compiled-in third-party path allowlist.
func applyApertureMode(cfg *gnmi.Config) error {
	if cfg.Port <= 0 {
		return errors.New("aperture mode requires --port > 0")
	}
	allowlist, err := gnmi.ApertureThirdPartyAllowlist()
	if err != nil {
		return err
	}
	cfg.ApertureMode = true
	cfg.ApertureAllowlist = allowlist
	cfg.EnableTranslibWrite = false
	cfg.EnableNativeWrite = false
	// Relay-only over TCP. The default unix socket path is shared with the
	// main gnmi container, whose socket NewServer would otherwise replace.
	cfg.UnixSocket = ""
	log.Infof("Aperture mode enabled: %d allowlist entries", allowlist.Len())
	return nil
}
