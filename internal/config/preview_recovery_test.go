package config

import "testing"

func TestRoomPreviewRecoveryRequiresMessageMarkers(t *testing.T) {
	cfg := baseValidCfg()
	cfg.Stargate.RoomPreviewRecovery = true
	if validate(cfg) == nil {
		t.Fatal("preview recovery enabled without durable markers")
	}
	cfg.Stargate.MessageRecovery = true
	if err := validate(cfg); err != nil {
		t.Fatal(err)
	}
}
