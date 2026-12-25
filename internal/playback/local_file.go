package playback

import (
	"os"

	"github.com/braedonsaunders/ether/internal/core"
)

// WithLocalFile calls use with the open local file behind a current loopback
// input URL. It reports false for remote, multi-file and ended sources.
func (m *Manager) WithLocalFile(input string, use func(*os.File)) bool {
	g := m.generationFor(input)
	if g == nil || !g.acquire() {
		return false
	}
	defer g.release()
	local, ok := g.src.(core.LocalFileSource)
	if !ok {
		return false
	}
	use(local.LocalFile())
	return true
}
