package hoststat

import (
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"
	"testing/synctest"
	"time"
)

// A server with 2 GB serves a second conversion when the memory is there, and
// refuses it when it is not.
func TestSoftwareEncoderMemory(t *testing.T) {
	const mib = 1 << 20
	budget, measure := effectiveEncoderMemory, freeEncoderMemory
	defer func() { effectiveEncoderMemory, freeEncoderMemory = budget, measure }()
	t.Setenv("GOMEMLIMIT", "")
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(1024 * mib))
	effectiveEncoderMemory = func() encoderMemoryBudget { return encoderMemoryBudget{2048 * mib, 1024 * mib} }
	free, known := int64(0), true
	freeEncoderMemory = func() (int64, bool) { return free, known }
	synctest.Test(t, func(t *testing.T) {
		reserve := func(want bool) func() {
			t.Helper()
			release, admitted := ReserveSoftwareEncoderMemory(false)
			if admitted != want {
				t.Fatalf("with %d MiB free: admitted %v", free/mib, admitted)
			}
			return release
		}
		target := func(want int64) {
			t.Helper()
			if got := debug.SetMemoryLimit(-1); got != want*mib {
				t.Fatalf("collector's target %d MiB, want %d", got/mib, want)
			}
		}
		first := reserve(true) // however little is free
		target(574)
		free = 600 * mib
		reserve(false) // the first still grows and will need most of it
		time.Sleep(encoderGrowth)
		second := reserve(true)
		target(512)
		first()
		first()
		target(574)
		free = 400 * mib
		time.Sleep(encoderGrowth)
		reserve(false)
		free, known = 0, false
		reserve(false)
		second()
		target(1024)
		reserve(true)()

		// Ether measures the server. The film that somebody starts meanwhile
		// is converted, however little is free. A second one needs memory as
		// ever, and so does a measurement beside a film.
		measured, admitted := ReserveSoftwareEncoderMemory(true)
		if !admitted {
			t.Fatal("nothing runs, and the server cannot be measured")
		}
		film := reserve(true)
		reserve(false)
		measured()
		reserve(false)
		if _, admitted := ReserveSoftwareEncoderMemory(true); admitted {
			t.Fatal("the server is measured in the memory of a film")
		}
		film()
		target(1024)
	})
}

func TestFreeGroupMemory(t *testing.T) {
	write := func(files map[string]string) string {
		dir := t.TempDir()
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	v2 := cacheMemoryGroup{limit: "memory.max", current: "memory.current"}
	v1 := cacheMemoryGroup{limit: "memory.limit_in_bytes", current: "memory.usage_in_bytes"}
	in := func(g cacheMemoryGroup, files map[string]string) cacheMemoryGroup { g.dir = write(files); return g }
	capped := in(v2, map[string]string{"memory.max": "2000\n", "memory.current": "1700\n", "memory.stat": "anon 900\ninactive_file 600\n"})
	for name, tc := range map[string]struct {
		groups []cacheMemoryGroup
		want   int64
		known  bool
	}{
		"no container":        {nil, 5000, true},
		"files count as free": {[]cacheMemoryGroup{capped, in(v2, map[string]string{"memory.max": "max\n"})}, 900, true},
		"older kernel":        {[]cacheMemoryGroup{in(v1, map[string]string{"memory.limit_in_bytes": "2000", "memory.usage_in_bytes": "1700", "memory.stat": "inactive_file 1\ntotal_inactive_file 100\n"})}, 400, true},
		"cannot be read":      {[]cacheMemoryGroup{in(v2, map[string]string{"memory.max": "2000"})}, 0, false},
		"no limit, old":       {[]cacheMemoryGroup{in(v1, map[string]string{"memory.limit_in_bytes": "9223372036854771712", "memory.usage_in_bytes": "1700"})}, 5000, true},
	} {
		if got, known := freeGroupMemory(tc.groups, 5000); got != tc.want || known != tc.known {
			t.Errorf("%s: %d, %v", name, got, known)
		}
	}
	if free, ok := freeEncoderMemory(); ok && (free <= 0 || free == math.MaxInt64) {
		t.Errorf("this machine has %d bytes free", free)
	}
}
