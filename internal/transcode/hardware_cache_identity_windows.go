package transcode

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// displayDriverIdentity names an adapter with what its driver entry says. A
// virtual display can lack the version or the whole entry. That is a fact about
// it like any other and does not keep the other adapters from being recognized.
func displayDriverIdentity(id, driver string) string {
	facts := []string{id, driver}
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Class\`+driver, registry.QUERY_VALUE)
	if err != nil {
		return strings.Join(append(facts, "no-entry"), ":")
	}
	defer key.Close()
	for _, name := range []string{"DriverVersion", "DriverDate", "InfPath"} {
		value, _, err := key.GetStringValue(name)
		if err != nil {
			value = "no-" + name
		}
		facts = append(facts, value)
	}
	return strings.Join(facts, ":")
}

// Enumerate present display adapters through SetupAPI. WMI and FFmpeg are
// deliberately avoided here so validating a saved result launches no tools.
func hardwareHostIdentity() ([]string, error) {
	display, err := windows.GUIDFromString("{4d36e968-e325-11ce-bfc1-08002be10318}")
	if err != nil {
		return nil, err
	}
	devices, err := windows.SetupDiGetClassDevsEx(&display, "", 0, windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		return nil, err
	}
	defer devices.Close()
	var ids []string
	for i := 0; ; i++ {
		dev, err := windows.SetupDiEnumDeviceInfo(devices, i)
		if errors.Is(err, windows.ERROR_NO_MORE_ITEMS) {
			break
		}
		if err != nil {
			return nil, err
		}
		id, err := windows.SetupDiGetDeviceInstanceId(devices, dev)
		if err != nil {
			return nil, err
		}
		value, err := windows.SetupDiGetDeviceRegistryProperty(devices, dev, windows.SPDRP_DRIVER)
		driver, _ := value.(string)
		if err != nil || driver == "" {
			ids = append(ids, id+":no-driver")
			continue
		}
		ids = append(ids, displayDriverIdentity(id, driver))
	}
	slices.Sort(ids)
	os := windows.RtlGetVersion()
	return append([]string{fmt.Sprintf("windows:%d.%d.%d", os.MajorVersion, os.MinorVersion, os.BuildNumber)}, ids...), nil
}
