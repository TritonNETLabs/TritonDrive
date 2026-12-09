package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Copies to another volume (ADR-0062): an administrator's, in the
// background, reading the files and writing them again under the other
// volume's keys. A record of each is kept, so the page can say how one
// ended. A restart stops a copy; it isn't started again, and its record
// says so. What was copied stays.

// copyJobs is the setting holding the records, newest first.
const copyJobs = "copy_jobs"

// copyJobsKept is how many records are kept.
const copyJobsKept = 20

// How a copy is.
const (
	CopyRunning   = "running"
	CopyDone      = "done"
	CopyCancelled = "cancelled"
	CopyFailed    = "failed"
	CopyStopped   = "stopped" // by the node stopping
)

// CopyJob is a copy to another volume.
type CopyJob struct {
	ID string `json:"id"`
	By string `json:"by"`
	// From is the volume copied from; Snapshot, if not 0, its snapshot.
	From     string   `json:"from"`
	Snapshot int64    `json:"snapshot,omitempty"`
	Sources  []string `json:"sources"`
	// To is the volume copied into, Into the folder there.
	To       string     `json:"to"`
	Into     string     `json:"into"`
	Started  time.Time  `json:"started"`
	Finished *time.Time `json:"finished,omitempty"`
	State    string     `json:"state"`
	Error    string     `json:"error,omitempty"`
	// Copied is where each source went, in order, as far as it got.
	Copied []string `json:"copied,omitempty"`
	// Files and Bytes were copied, of TotalFiles and TotalBytes counted
	// so far.
	Files      int64 `json:"files"`
	Bytes      int64 `json:"bytes"`
	TotalFiles int64 `json:"total_files"`
	TotalBytes int64 `json:"total_bytes"`
}

// copyRuns are the copies running on this node, by id.
type copyRuns struct {
	mu   sync.Mutex // also orders changes to the records
	runs map[string]*copyRun
}

type copyRun struct {
	cancel context.CancelFunc
	p      *vfs.CopyProgress
}

// counted fills in j's progress from p.
func (j *CopyJob) counted(p *vfs.CopyProgress) {
	j.Files, j.Bytes = p.Files.Load(), p.Bytes.Load()
	j.TotalFiles, j.TotalBytes = p.TotalFiles.Load(), p.TotalBytes.Load()
}

// StartCopy starts copying sources, paths in from -- a volume, or a
// snapshot's view of one -- into the folder into of the volume to, in the
// background, for by, an administrator. ctx's actor makes the copies.
func (s *Server) StartCopy(ctx context.Context, by string, from *vfs.Volume, sources []string, to, into string) (CopyJob, error) {
	if len(sources) == 0 {
		return CopyJob{}, fmt.Errorf("%w: name what to copy", ErrInvalid)
	}
	dst, err := s.Volume(ctx, to)
	if err != nil {
		return CopyJob{}, err
	}
	if dst.ID() == from.ID() {
		return CopyJob{}, fmt.Errorf("%w: a copy in volume %s needs no job", ErrInvalid, to)
	}
	into = path.Clean("/" + into)
	if e, err := dst.Stat(ctx, into); err != nil {
		return CopyJob{}, err
	} else if !e.IsDir {
		return CopyJob{}, fmt.Errorf("%w: %s in volume %s is not a folder", ErrInvalid, into, to)
	}
	for i, p := range sources {
		sources[i] = path.Clean("/" + p)
		if sources[i] == "/" {
			return CopyJob{}, fmt.Errorf("%w: a whole volume is not copied this way", ErrInvalid)
		}
		if _, err := from.Stat(ctx, sources[i]); err != nil {
			return CopyJob{}, err
		}
	}
	var id [8]byte
	rand.Read(id[:])
	job := CopyJob{ID: hex.EncodeToString(id[:]), By: by, From: from.Name(), Sources: sources, To: dst.Name(), Into: into,
		Started: s.now().UTC(), State: CopyRunning}
	if snap, ok := from.SnapshotInfo(); ok {
		job.Snapshot = snap.ID
	}
	run := &copyRun{p: &vfs.CopyProgress{}}
	jctx, cancel := context.WithCancel(vfs.WithActor(s.bg, vfs.ActorOf(ctx)))
	run.cancel = cancel
	s.copies.mu.Lock()
	err = s.saveCopy(ctx, job)
	if err == nil {
		if s.copies.runs == nil {
			s.copies.runs = map[string]*copyRun{}
		}
		s.copies.runs[job.ID] = run
	}
	s.copies.mu.Unlock()
	if err != nil {
		cancel()
		return CopyJob{}, err
	}
	s.log.Info("copy to another volume started", "id", job.ID, "from", job.From, "to", job.To)
	go s.runCopy(jctx, job, from, dst, run)
	return job, nil
}

// runCopy copies, then records how it ended.
func (s *Server) runCopy(ctx context.Context, job CopyJob, from, dst *vfs.Volume, run *copyRun) {
	defer run.cancel()
	var err error
	for _, src := range job.Sources {
		var to string
		to, err = from.CopyTo(ctx, src, dst, job.Into, run.p)
		if to != "" {
			job.Copied = append(job.Copied, to)
		}
		if err != nil {
			break
		}
	}
	t := s.now().UTC()
	job.Finished = &t
	job.counted(run.p)
	switch {
	case err == nil:
		job.State = CopyDone
	case s.bg.Err() != nil:
		job.State = CopyStopped
	case errors.Is(err, context.Canceled):
		job.State = CopyCancelled
	default:
		job.State, job.Error = CopyFailed, err.Error()
	}
	s.copies.mu.Lock()
	delete(s.copies.runs, job.ID)
	if serr := s.saveCopy(context.WithoutCancel(ctx), job); serr != nil {
		s.log.Warn("a copy's record was not kept", "id", job.ID, "err", serr)
	}
	s.copies.mu.Unlock()
	s.log.Info("copy to another volume ended", "id", job.ID, "state", job.State, "files", job.Files, "bytes", job.Bytes)
}

// saveCopy puts job's record first, in place of its older one. Called
// with s.copies.mu held.
func (s *Server) saveCopy(ctx context.Context, job CopyJob) error {
	return s.update(ctx, func(tx systemstore.Tx) error {
		jobs, err := readCopies(tx)
		if err != nil {
			return err
		}
		out := []CopyJob{job}
		for _, j := range jobs {
			if j.ID != job.ID && len(out) < copyJobsKept {
				out = append(out, j)
			}
		}
		raw, err := json.Marshal(out)
		if err != nil {
			return err
		}
		return tx.SetSetting(copyJobs, raw)
	})
}

func readCopies(tx systemstore.Tx) ([]CopyJob, error) {
	raw, ok, err := tx.Setting(copyJobs)
	if err != nil || !ok {
		return nil, err
	}
	var jobs []CopyJob
	if err := json.Unmarshal(raw, &jobs); err != nil {
		return nil, fmt.Errorf("the copies' records: %w", err)
	}
	return jobs, nil
}

// Copies lists the copies to another volume, newest first: those running,
// with their progress, and how the last ones ended.
func (s *Server) Copies(ctx context.Context) ([]CopyJob, error) {
	// Read under the lock a copy holds while it saves how it ended and
	// leaves runs: read before it, a copy just done would look stopped.
	s.copies.mu.Lock()
	defer s.copies.mu.Unlock()
	var jobs []CopyJob
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		jobs, err = readCopies(tx)
		return err
	}); err != nil {
		return nil, err
	}
	for i := range jobs {
		j := &jobs[i]
		if j.State != CopyRunning {
			continue
		}
		if run := s.copies.runs[j.ID]; run != nil {
			j.counted(run.p)
		} else {
			j.State = CopyStopped // the node restarted
		}
	}
	if jobs == nil {
		jobs = []CopyJob{}
	}
	return jobs, nil
}

// CancelCopy stops a copy to another volume. What was copied stays.
func (s *Server) CancelCopy(ctx context.Context, id string) error {
	s.copies.mu.Lock()
	run := s.copies.runs[id]
	s.copies.mu.Unlock()
	if run == nil {
		return fmt.Errorf("%w: no copy %q is running", ErrNotFound, id)
	}
	run.cancel()
	return nil
}
