package transcode

import (
	"strings"
	"testing"
)

// An adapter without a driver entry, such as some virtual displays, is named
// all the same.
func TestDisplayAdapterWithoutDriverEntry(t *testing.T) {
	got := displayDriverIdentity(`ROOT\\DISPLAY\\0000`, `{4d36e968-e325-11ce-bfc1-08002be10318}\\ether-test-none`)
	if !strings.HasPrefix(got, `ROOT\\DISPLAY\\0000:`) || !strings.HasSuffix(got, ":no-entry") {
		t.Fatalf("identity %q", got)
	}
	if ids, err := hardwareHostIdentity(); err != nil || len(ids) == 0 {
		t.Fatalf("this computer: %q, %v", ids, err)
	}
}
