package catalog

import "context"

// diskReadContext returns the context for hot disk cache reads. It is never
// cancellable: with a Done channel, database/sql and the SQLite driver start
// a watcher goroutine per query, which dominated editor CPU when every
// keystroke looked up many tables. The connection's _busy_timeout still
// bounds lock waits, and writes keep their diskCacheOpTimeout.
func diskReadContext() context.Context {
	return context.Background()
}
