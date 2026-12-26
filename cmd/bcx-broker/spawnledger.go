package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// The spawn ledger is the broker's generic bound on "a job that no runner we
// start ever takes". Whatever the cause (a runner group that does not admit the
// run, a label GitHub matches differently than we do, a runner that dies on
// boot), the reconciler sees the same thing after the reaper has deleted the
// idle runner: a queued job with no runner. Without a memory of what it already
// did, it spawns the next one, forever (2026-12-25/26: about 65 servers).
//
// The ledger remembers, per job id, how many runners were launched for it. The
// count is persisted because a restart (a deploy, a crash under Restart=on-failure)
// runs a reconcile pass at once, so an in-memory count would reset exactly when
// the loop needs it.
const (
	// maxSpawnsPerJob is how many runners one job may cause. A job legitimately
	// needs more than one only when an idle runner of its tier took a different
	// job (GitHub assigns by label, not by the job a runner was named for), which
	// the idle count already makes rare; three leaves room for that and bounds
	// the cost of any cause nobody anticipated.
	maxSpawnsPerJob = 3
	// spawnBackoffBase is the wait after the first launch before a second one
	// may start; it doubles with every further launch.
	spawnBackoffBase = 2 * time.Minute
	// ledgerRetention drops records of jobs whose last launch is older than
	// this. GitHub cancels a job that stays queued for 24 h, so an older record
	// cannot belong to a queued job. Pruning is by age only: a job missing from
	// one reconcile listing proves nothing, because that listing skips unreadable
	// repos and reads only the first page of runs.
	ledgerRetention = 48 * time.Hour
	// warnEvery rate-limits the refusal lines: one per job and reason, repeated
	// at most this often, instead of one every reconcile pass for 24 h.
	warnEvery = 15 * time.Minute

	ledgerVersion = 1
)

// spawnState is the closed set of ledger answers.
type spawnState int

const (
	spawnAllowed   spawnState = iota // a runner may be launched for the job
	spawnBackoff                     // launched recently; wait until retryAt
	spawnExhausted                   // maxSpawnsPerJob runners launched, none took the job
)

func (s spawnState) String() string {
	switch s {
	case spawnAllowed:
		return "allowed"
	case spawnBackoff:
		return "backoff"
	case spawnExhausted:
		return "exhausted"
	default:
		return "invalid"
	}
}

// spawnRecord is what the ledger keeps of one job.
type spawnRecord struct {
	Spawns int       `json:"spawns"`
	Last   time.Time `json:"last"`
	Tier   string    `json:"tier"`
}

// ledgerFile is the persisted form.
type ledgerFile struct {
	Version int                 `json:"version"`
	Jobs    map[int]spawnRecord `json:"jobs"`
}

// spawnLedger is safe for concurrent use. The zero value is a working
// memory-only ledger (path "" persists nothing); run() opens it on a file.
type spawnLedger struct {
	mu     sync.Mutex
	path   string
	now    func() time.Time // nil = time.Now; a seam for tests
	jobs   map[int]spawnRecord
	warned map[string]time.Time
}

func (l *spawnLedger) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

// open binds the ledger to path, loading what is there. A missing file is an
// empty ledger; an unreadable, corrupt or foreign-version file is an error, and
// so is a directory the broker cannot write to: both stop the unit, because a
// broker that cannot remember what it spawned has no bound on it.
func (l *spawnLedger) open(path string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("spawn ledger directory: %w", err)
	}
	jobs := map[int]spawnRecord{}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		var f ledgerFile
		if err := json.Unmarshal(raw, &f); err != nil {
			return fmt.Errorf("spawn ledger %s is not the expected JSON: %w", path, err)
		}
		if f.Version != ledgerVersion {
			return fmt.Errorf("spawn ledger %s has version %d, want %d", path, f.Version, ledgerVersion)
		}
		for id, r := range f.Jobs {
			if id < 1 || r.Spawns < 1 || r.Last.IsZero() {
				return fmt.Errorf("spawn ledger %s has an invalid record for job %d", path, id)
			}
			jobs[id] = r
		}
	case errors.Is(err, os.ErrNotExist):
	default:
		return fmt.Errorf("spawn ledger %s: %w", path, err)
	}
	l.path, l.jobs = path, jobs
	l.pruneLocked()
	if err := l.persistLocked(); err != nil {
		l.path = ""
		return fmt.Errorf("spawn ledger %s is not writable: %w", path, err)
	}
	return nil
}

func (l *spawnLedger) pruneLocked() {
	cut := l.clock().Add(-ledgerRetention)
	for id, r := range l.jobs {
		if r.Last.Before(cut) {
			delete(l.jobs, id)
		}
	}
}

// persistLocked writes the ledger atomically: a crash leaves the old file or the
// new one, never a torn one.
func (l *spawnLedger) persistLocked() error {
	if l.path == "" {
		return nil
	}
	raw, err := json.Marshal(ledgerFile{Version: ledgerVersion, Jobs: l.jobs})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(l.path), ".spawns-*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // a no-op once renamed
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), l.path)
}

// stateLocked is the verdict for jobID now: how many runners it already caused,
// and when the next one may start.
func (l *spawnLedger) stateLocked(jobID int) (st spawnState, spawns int, retryAt time.Time) {
	r, ok := l.jobs[jobID]
	if !ok {
		return spawnAllowed, 0, time.Time{}
	}
	if r.Spawns >= maxSpawnsPerJob {
		return spawnExhausted, r.Spawns, time.Time{}
	}
	retryAt = r.Last.Add(spawnBackoffBase << (r.Spawns - 1))
	if l.clock().Before(retryAt) {
		return spawnBackoff, r.Spawns, retryAt
	}
	return spawnAllowed, r.Spawns, time.Time{}
}

// check says whether another runner may be launched for jobID.
func (l *spawnLedger) check(jobID int) (spawnState, int, time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.stateLocked(jobID)
}

// errSpawnRefused means the ledger no longer allows a launch for the job.
var errSpawnRefused = errors.New("spawn ledger refuses another runner for this job")

// begin records a launch for jobID before it happens and returns the function
// that takes the record back. The write comes first so a crash between the
// launch and the write cannot leave a runner the ledger never heard of; the
// caller calls undo when nothing was launched (a refused reservation, a failed
// mint or launch), because only a runner that exists counts against the job. A
// write that fails refuses the launch: an unbounded spawn is worse than a late one.
func (l *spawnLedger) begin(jobID int, tier string) (undo func(), err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if st, _, _ := l.stateLocked(jobID); st != spawnAllowed {
		return nil, errSpawnRefused
	}
	if l.jobs == nil {
		l.jobs = map[int]spawnRecord{}
	}
	prev, had := l.jobs[jobID]
	l.jobs[jobID] = spawnRecord{Spawns: prev.Spawns + 1, Last: l.clock(), Tier: tier}
	restore := func() {
		if had {
			l.jobs[jobID] = prev
		} else {
			delete(l.jobs, jobID)
		}
	}
	if err := l.persistLocked(); err != nil {
		restore()
		return nil, fmt.Errorf("cannot record the launch for job %d: %w", jobID, err)
	}
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		restore()
		if err := l.persistLocked(); err != nil {
			logf("ERROR", "spawn ledger: cannot take back the record of job %d: %v", jobID, err)
		}
	}, nil
}

// shouldWarn reports whether the refusal named key (job and reason) is due a log
// line: the first time, then at most once per warnEvery.
func (l *spawnLedger) shouldWarn(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock()
	if t, ok := l.warned[key]; ok && now.Sub(t) < warnEvery {
		return false
	}
	if l.warned == nil {
		l.warned = map[string]time.Time{}
	}
	for k, t := range l.warned {
		if now.Sub(t) >= warnEvery {
			delete(l.warned, k)
		}
	}
	l.warned[key] = now
	return true
}
