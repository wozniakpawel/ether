package safety

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPolicyZoneIsNilUntilAZoneIsSet(t *testing.T) {
	if got := PolicyZone(Policy{}); got != nil {
		t.Errorf("no zone set = %v, want nil", got)
	}
	if got := PolicyLocation(Policy{}); got != time.Local {
		t.Errorf("clock limits without a zone = %v, want the server's", got)
	}
	p := Policy{Timezone: "Europe/Warsaw"}
	if got := PolicyZone(p); got == nil || got.String() != "Europe/Warsaw" {
		t.Errorf("policy zone = %v", got)
	}
	p.Bedtime = &core.Bedtime{Timezone: "Europe/London"}
	if got := PolicyZone(p); got == nil || got.String() != "Europe/London" {
		t.Errorf("bedtime zone = %v", got)
	}
}
