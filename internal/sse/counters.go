package sse

import "sync/atomic"

// Dropped counts clients disconnected for being too slow to read. It lives
// here rather than in the metrics package so sse stays dependency-free.
var Dropped atomic.Int64
