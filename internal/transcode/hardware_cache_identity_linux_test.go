package transcode

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The text a Quadro P2000 reports without persistence mode, with its UUID
// replaced.
const nvidiaIdleInformation = `Model: 		 Quadro P2000
IRQ:   		 47
GPU UUID: 	 GPU-00000000-1111-2222-3333-444444444444
Video BIOS: 	 ??.??.??.??.??
Bus Type: 	 PCIe
DMA Size: 	 47 bits
DMA Mask: 	 0x7fffffffffff
Bus Location: 	 0000:00:10.0
Device Minor: 	 0
GPU Excluded:	 No
`

func TestHardwareHostIdentityIgnoresNVIDIAPowerState(t *testing.T) {
	saved := procNVIDIA
	procNVIDIA = t.TempDir()
	t.Cleanup(func() { procNVIDIA = saved })
	card := filepath.Join(procNVIDIA, "gpus", "0000:00:10.0")
	if err := os.MkdirAll(card, 0o755); err != nil {
		t.Fatal(err)
	}
	identity := func(information string) []string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(card, "information"), []byte(information), 0o644); err != nil {
			t.Fatal(err)
		}
		facts, err := hardwareHostIdentity()
		if err != nil {
			t.Fatal(err)
		}
		return facts
	}

	idle := identity(nvidiaIdleInformation)
	inUse := strings.Replace(nvidiaIdleInformation, "??.??.??.??.??", "86.06.3f.00.0d", 1)
	if got := identity(inUse); !slices.Equal(got, idle) {
		t.Errorf("waking the card changed its identity:\nidle   %q\nin use %q", idle, got)
	}
	unused := strings.Replace(nvidiaIdleInformation, "00000000-1111-2222-3333-444444444444", "????????-????-????-????-????????????", 1)
	if got := identity(unused); !slices.Equal(got, idle) {
		t.Errorf("a card that was not used yet has another identity:\nused   %q\nunused %q", idle, got)
	}
	other := strings.Replace(nvidiaIdleInformation, "Quadro P2000", "Quadro P4000", 1)
	if got := identity(other); slices.Equal(got, idle) {
		t.Error("another card model kept the same identity")
	}
}
