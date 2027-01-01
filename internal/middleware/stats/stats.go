// Copyright 2020 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package stats

import (
	"context"
	"encoding/json"
	"hash"
	"hash/fnv"
	"net/http"
	"slices"
	"sync"
	"time"
)

// statsKey is the type of the context key for stats.
type statsKey struct{}

// Stats returns a Middleware that, instead of serving the page,
// serves statistics about the page.
func Stats() func(http.Handler) http.Handler {
	return func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sw := newStatsResponseWriter()
			ctx := context.WithValue(r.Context(), statsKey{}, sw.other)
			h.ServeHTTP(sw, r.WithContext(ctx))
			sw.WriteStats(ctx, w)
		})
	}
}

// set sets a stat named key in the current context. If key already has a
// value, the old and new value are both stored in a slice.
// It is safe to call set from several goroutines with the same context.
//
//ox:frozen value
//ox:assume context.Context.Value
func set(ctx context.Context, key string, value any) {
	if r, ok := ctx.Value(statsKey{}).(*recorder); ok {
		r.add(key, value)
	}
}

// A recorder collects the stats that are set during a request.
// Its methods can be called concurrently, because a handler may
// use its context in several goroutines.
type recorder struct {
	mu sync.Mutex
	//ox:guard mu
	values map[string][]any // all the values set for each key
}

//ox:frozen @ret
func newRecorder() *recorder {
	return &recorder{values: map[string][]any{}}
}

// add adds value to the values for key.
//
//ox:contended r
//ox:frozen value
func (r *recorder) add(key string, value any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.values[key] = append(r.values[key], value)
}

// snapshot returns a copy of the stats recorded so far. A key that was set once
// maps to its value; a key that was set more than once maps to a slice of its
// values, of type []any.
//
//ox:contended r
//ox:frozen @ret
func (r *recorder) snapshot() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := make(map[string]any, len(r.values))
	for key, vals := range r.values {
		if len(vals) == 1 {
			m[key] = vals[0]
		} else {
			m[key] = slices.Clone(vals)
		}
	}
	return m
}

// Elapsed records as a stat the elapsed time for a
// function execution. Invoke like so:
//
//	defer Elapsed(ctx, "FunctionName")()
//
// The resulting stat will be called "FunctionName ms" and will
// be the wall-clock execution time of the function in milliseconds.
func Elapsed(ctx context.Context, name string) func() {
	start := time.Now()
	return func() {
		set(ctx, name+" ms", time.Since(start).Milliseconds())
	}
}

// statsResponseWriter is an http.ResponseWriter that tracks statistics about
// the page being written.
type statsResponseWriter struct {
	header http.Header // required for a ResponseWriter; ignored
	start  time.Time   // start time of request
	hasher hash.Hash64
	stats  PageStats // Other is set by WriteStats
	//ox:global frozen
	other *recorder // collects the values for stats.Other
}

type PageStats struct {
	MillisToFirstByte int64
	MillisToLastByte  int64
	Hash              uint64 // hash of page contents
	Size              int    // total size of data written
	StatusCode        int    // HTTP status
	//ox:frozen @value
	Other map[string]any
}

func newStatsResponseWriter() *statsResponseWriter {
	return &statsResponseWriter{
		header: http.Header{},
		start:  time.Now(),
		hasher: fnv.New64a(),
		other:  newRecorder(),
	}
}

// Header implements http.ResponseWriter.Header.
func (s *statsResponseWriter) Header() http.Header { return s.header }

// WriteHeader implements http.ResponseWriter.WriteHeader.
//
//ox:local s
func (s *statsResponseWriter) WriteHeader(statusCode int) {
	s.stats.StatusCode = statusCode
}

// Write implements http.ResponseWriter.Write by
// tracking statistics about the data being written.
//
//ox:local s
//ox:local readonly data
//ox:assume io.Writer.Write
func (s *statsResponseWriter) Write(data []byte) (int, error) {
	if s.stats.Size == 0 {
		s.stats.MillisToFirstByte = time.Since(s.start).Milliseconds()
	}
	if s.stats.StatusCode == 0 {
		s.WriteHeader(http.StatusOK)
	}
	s.stats.Size += len(data)
	s.hasher.Write(data)
	return len(data), nil
}

// WriteStats writes the statistics to w.
//
//ox:local s && local w
//ox:assume hash.Hash64.Sum64
//ox:assume error.Error
//ox:assume http.ResponseWriter.Write
func (s *statsResponseWriter) WriteStats(ctx context.Context, w http.ResponseWriter) {
	s.stats.MillisToLastByte = time.Since(s.start).Milliseconds()
	s.stats.Hash = s.hasher.Sum64()
	s.stats.Other = s.other.snapshot()
	data, err := json.Marshal(s.stats)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	} else {
		_, _ = w.Write(data)
	}
}
