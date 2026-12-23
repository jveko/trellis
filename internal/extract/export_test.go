package extract

// SetSingleflightJoinHookForTest installs a callback invoked by each caller
// after it has registered with the singleflight group, and returns a restore
// function. External tests use it to wait deterministically for coalescing
// waiters instead of inspecting goroutine stacks.
func SetSingleflightJoinHookForTest(a *Aggregator, fn func()) func() {
	previous := a.afterSingleflightJoin
	a.afterSingleflightJoin = fn
	return func() {
		a.afterSingleflightJoin = previous
	}
}
