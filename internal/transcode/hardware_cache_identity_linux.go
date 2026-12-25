package transcode

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

var procNVIDIA = "/proc/driver/nvidia"

// nvidiaCardIdentity keeps the facts that name a card and its place. Without
// persistence mode the driver releases an idle card and reports its video BIOS
// (and, before first use, its UUID) as question marks, so the whole file reads
// differently before and after a probe wakes the card.
func nvidiaCardIdentity(information string) string {
	var facts []string
	for line := range strings.Lines(information) {
		name, value, _ := strings.Cut(line, ":")
		switch name = strings.TrimSpace(name); name {
		case "Model", "Bus Type", "Bus Location", "Device Minor", "GPU Excluded":
			facts = append(facts, name+"="+strings.TrimSpace(value))
		}
	}
	return strings.Join(facts, ";")
}

func hardwareHostIdentity() ([]string, error) {
	var uname unix.Utsname
	if err := unix.Uname(&uname); err != nil {
		return nil, err
	}
	facts := []string{unix.ByteSliceToString(uname.Release[:]), unix.ByteSliceToString(uname.Version[:])}
	for _, pattern := range []string{"/dev/dri/renderD*", "/dev/nvidia[0-9]*", "/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/dxg"} {
		nodes, err := filepath.Glob(pattern)
		if err != nil {
			return nil, err
		}
		for _, path := range nodes {
			st, err := os.Stat(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				facts = append(facts, err.Error())
				continue
			}
			dev, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
			if err == nil {
				_ = dev.Close()
			}
			var errno syscall.Errno
			_ = errors.As(err, &errno)
			stat := st.Sys().(*syscall.Stat_t)
			facts = append(facts, fmt.Sprintf("%s:%d:%d:%d:%d", path, stat.Rdev, stat.Uid, st.Mode(), errno))
			if strings.HasPrefix(path, "/dev/dri/") {
				driver, _ := os.Readlink(filepath.Join(sysfsDRM, filepath.Base(path), "device", "driver"))
				facts = append(facts, driver,
					drmDeviceAttribute(path, "vendor"), drmDeviceAttribute(path, "device"),
					drmDeviceAttribute(path, "subsystem_vendor"), drmDeviceAttribute(path, "subsystem_device"),
					drmDeviceAttribute(path, "revision"), drmDeviceAttribute(path, amdVCNMajorAttribute))
			}
		}
	}
	for _, pattern := range []string{
		"/etc/os-release",
		filepath.Join(procNVIDIA, "version"),
		"/sys/module/amdgpu/srcversion", "/sys/module/i915/srcversion", "/sys/module/xe/srcversion",
		"/sys/module/nouveau/srcversion", "/sys/module/nvidia/srcversion",
	} {
		paths, _ := filepath.Glob(pattern)
		for _, path := range paths {
			if data, err := os.ReadFile(path); err == nil {
				facts = append(facts, path+":"+strings.TrimSpace(string(data)))
			}
		}
	}
	cards, _ := filepath.Glob(filepath.Join(procNVIDIA, "gpus", "*", "information"))
	for _, path := range cards {
		if data, err := os.ReadFile(path); err == nil {
			facts = append(facts, path+":"+nvidiaCardIdentity(string(data)))
		}
	}
	return facts, nil
}
