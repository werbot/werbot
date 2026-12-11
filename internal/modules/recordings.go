package modules

import (
	"github.com/werbot/werbot/sdk/recordings"
)

// AddRecordingLock adds h to the recording lock hooks: its OnFinish runs only
// while the module is enforced, its holds are asked always.
func (m *module) AddRecordingLock(h recordings.LockHook) {
	m.mustInit("AddRecordingLock")
	if h == nil {
		panic("sdk: nil recording lock hook")
	}
	m.host.cfg.Locks.Add(h, func() bool { return m.grant().Enforce })
}

// Recordings is the recording store of the server.
func (m *module) Recordings() recordings.Store {
	if m.host.cfg.Recordings == nil {
		panic("sdk: recordings store not served")
	}
	return m.host.cfg.Recordings
}
