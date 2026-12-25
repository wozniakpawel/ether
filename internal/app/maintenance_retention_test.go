package app

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestRetentionMayUseTheOpenWindow(t *testing.T) {
	cfg := config.Updates{MaintenanceStart: "03:00", MaintenanceEnd: "06:00"}
	for at, want := range map[string]time.Duration{"03:00": time.Hour, "05:30": 30 * time.Minute, "05:59": 15 * time.Minute, "12:00": 15 * time.Minute} {
		now, err := time.ParseInLocation("2006-01-02 15:04", "2026-12-24 "+at, time.Local)
		if err != nil {
			t.Fatal(err)
		}
		if got := retentionLimit(now, cfg); got != want {
			t.Errorf("at %s: %v, want %v", at, got, want)
		}
	}
}
