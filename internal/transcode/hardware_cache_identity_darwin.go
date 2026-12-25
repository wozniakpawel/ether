package transcode

import (
	"bytes"
	"fmt"
	"slices"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

func hardwareHostIdentity() ([]string, error) {
	model, err := unix.Sysctl("hw.model")
	if err != nil {
		return nil, err
	}
	build, err := unix.Sysctl("kern.osversion")
	if err != nil {
		return nil, err
	}
	handle, err := purego.Dlopen("/System/Library/Frameworks/IOKit.framework/IOKit", purego.RTLD_LAZY|purego.RTLD_LOCAL)
	if err != nil {
		return nil, err
	}
	defer purego.Dlclose(handle)
	var matching func(string) uintptr
	var services func(uint32, uintptr, *uint32) int32
	var next func(uint32) uint32
	var path func(uint32, string, *byte) int32
	var release func(uint32) int32
	purego.RegisterLibFunc(&matching, handle, "IOServiceMatching")
	purego.RegisterLibFunc(&services, handle, "IOServiceGetMatchingServices")
	purego.RegisterLibFunc(&next, handle, "IOIteratorNext")
	purego.RegisterLibFunc(&path, handle, "IORegistryEntryGetPath")
	purego.RegisterLibFunc(&release, handle, "IOObjectRelease")
	var iter uint32
	if code := services(0, matching("IOAccelerator"), &iter); code != 0 {
		return nil, fmt.Errorf("enumerating graphics accelerators: %d", code)
	}
	defer release(iter)
	var devices []string
	for dev := next(iter); dev != 0; dev = next(iter) {
		var raw [512]byte
		code := path(dev, "IOService", &raw[0])
		release(dev)
		if code != 0 {
			devices = append(devices, fmt.Sprintf("unnamed accelerator: %d", code))
			continue
		}
		entry, _, _ := bytes.Cut(raw[:], []byte{0})
		devices = append(devices, string(entry))
	}
	slices.Sort(devices)
	return append([]string{model, build}, devices...), nil
}
