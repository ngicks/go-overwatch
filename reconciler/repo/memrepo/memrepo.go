// Package memrepo is an in-memory [reconciler.Repository], used for tests and
// for development without a database. It is concurrency-safe but intended for
// the single-goroutine use the reconcile loop makes of it.
package memrepo

import (
	"context"
	"maps"
	"strings"
	"sync"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	"github.com/ngicks/go-overwatch/reconciler"
)

// compile-time assertion that Repo satisfies the consumer interface.
var _ reconciler.Repository = (*Repo)(nil)

// Repo is an in-memory store keyed by path.
type Repo struct {
	mu        sync.Mutex
	watermark uint64
	entries   map[string]*overwatchv1.Observation
}

// New returns an empty Repo.
func New() *Repo {
	return &Repo{entries: make(map[string]*overwatchv1.Observation)}
}

// Watermark returns the highest applied event seq.
func (r *Repo) Watermark(_ context.Context) (uint64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.watermark, nil
}

// Len reports the number of stored paths (test/introspection helper).
func (r *Repo) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entries)
}

// Has reports whether path is present (test/introspection helper).
func (r *Repo) Has(path string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.entries[path]
	return ok
}

// ApplyEvent records a single live event, advancing the watermark.
func (r *Repo) ApplyEvent(_ context.Context, ev *overwatchv1.FileEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if ev.GetSeq() <= r.watermark {
		return nil // already applied; idempotent
	}

	switch ev.GetKind() {
	case overwatchv1.EventKind_EVENT_KIND_CREATE,
		overwatchv1.EventKind_EVENT_KIND_MODIFY,
		overwatchv1.EventKind_EVENT_KIND_ATTRIB,
		overwatchv1.EventKind_EVENT_KIND_CLOSE_WRITE:
		r.entries[ev.GetPath()] = &overwatchv1.Observation{Path: ev.GetPath(), Stat: ev.GetStat()}
	case overwatchv1.EventKind_EVENT_KIND_DELETE:
		r.removeTree(ev.GetPath(), ev.GetIsDir())
	case overwatchv1.EventKind_EVENT_KIND_MOVE:
		r.removeTree(ev.GetOldPath(), ev.GetIsDir())
		r.entries[ev.GetPath()] = &overwatchv1.Observation{Path: ev.GetPath(), Stat: ev.GetStat()}
	}

	r.watermark = ev.GetSeq()
	return nil
}

// removeTree deletes path and, when isDir, every entry beneath it.
func (r *Repo) removeTree(path string, isDir bool) {
	delete(r.entries, path)
	if !isDir {
		return
	}
	prefix := path + "/"
	for p := range r.entries {
		if strings.HasPrefix(p, prefix) {
			delete(r.entries, p)
		}
	}
}

// BeginScan opens a mark-and-sweep epoch for root.
func (r *Repo) BeginScan(_ context.Context, root string) (reconciler.ScanSink, error) {
	return &ScanSink{repo: r, root: root, seen: make(map[string]*overwatchv1.Observation)}, nil
}

// ScanSink collects observations and reconciles them on Commit.
type ScanSink struct {
	repo *Repo
	root string
	seen map[string]*overwatchv1.Observation
	done bool
}

// Observe records that path exists now.
func (s *ScanSink) Observe(_ context.Context, obs *overwatchv1.Observation) error {
	s.seen[obs.GetPath()] = obs
	return nil
}

// Commit replaces the store's view of the scanned subtree with the observed set
// (sweeping vanished entries) and advances the watermark.
func (s *ScanSink) Commit(_ context.Context, watermark uint64) error {
	s.repo.mu.Lock()
	defer s.repo.mu.Unlock()

	prefix := s.root + "/"
	for p := range s.repo.entries {
		if p == s.root || strings.HasPrefix(p, prefix) {
			if _, ok := s.seen[p]; !ok {
				delete(s.repo.entries, p)
			}
		}
	}
	maps.Copy(s.repo.entries, s.seen)
	s.repo.watermark = max(s.repo.watermark, watermark)
	s.done = true
	return nil
}

// Close aborts the epoch if Commit was not called.
func (s *ScanSink) Close() error {
	s.done = true
	return nil
}
