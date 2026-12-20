//go:build unix

package workflow

// Test-only control over elapsed time and the pre-commit crash boundary.
// External tests still use production entry points for every operation.
func SetRetentionFixture(s *SQLiteStore, wall, mono *FakeClock, hook func(bool)) {
	s.clock = wall
	s.monoForTest = mono.Now
	s.pruneHook = hook
}
