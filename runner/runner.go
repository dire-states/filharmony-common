// Package runner runs the fm-* task binaries from the filosophy repo and keeps
// a record of every run as a job in a directory.
package runner

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dire-states/filharmony-common/store"
)

// Job states.
const (
	Running     = "running"
	Done        = "done"
	Failed      = "failed"
	Canceled    = "canceled"
	Interrupted = "interrupted" // the daemon stopped while it ran
)

// TaskError is the error envelope of an fm-* binary, or a crash.
type TaskError struct {
	Kind    string   `json:"kind"`
	Message string   `json:"message"`
	Sectors []uint64 `json:"sectors,omitempty"`
}

func (e *TaskError) Error() string { return e.Kind + ": " + e.Message }

// Job is the record of one task binary run, kept in jobs/<id>.json.
type Job struct {
	ID         string          `json:"id"`
	Task       string          `json:"task"`
	Sector     *uint64         `json:"sector,omitempty"`
	State      string          `json:"state"`
	StartedAt  time.Time       `json:"started_at"`
	EndedAt    *time.Time      `json:"ended_at,omitempty"`
	DurationMs int64           `json:"duration_ms,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	Error      *TaskError      `json:"error,omitempty"`
	StderrTail string          `json:"stderr_tail,omitempty"`
	// GPUFallback is the proofs library's own warning that it could not use
	// the GPU and worked on the CPU instead: the proof is good, only slow.
	GPUFallback string `json:"gpu_fallback,omitempty"`
	// Pid is the task process (and its process group) while the job runs.
	Pid int `json:"pid,omitempty"`
}

// Priorities for task processes. Sealing runs niced so PoSt, which has hard
// deadlines, always gets the CPU first.
const (
	PrioPoSt    = 0
	PrioSealing = 10
)

// heavyTasks are the sealing steps that use most of the machine; only one
// runs at a time.
var heavyTasks = map[string]bool{"fm-pc1": true, "fm-pc2": true, "fm-c2": true, "fm-snap-encode": true, "fm-snap-prove": true}

// keepJobs is how many finished job records MarkInterrupted leaves in the
// jobs directory; older ones are deleted with their stderr logs.
var keepJobs = 2000

// Runner executes the fm-* binaries and keeps their job records.
type Runner struct {
	binDir string
	env    []string
	dir    string // jobs directory

	heavy chan struct{} // semaphore for heavyTasks

	mu       sync.Mutex
	cancels  map[string]context.CancelFunc
	finished map[string]chan struct{} // closed once a background job is done
	stopping bool                     // Shutdown was called
}

// New returns a runner for the binaries in binDir, with the proof params and
// parent cache it passes to them, keeping job records in jobsDir.
func New(binDir, paramsDir, parentsDir, jobsDir string) (*Runner, error) {
	if err := os.MkdirAll(jobsDir, 0o755); err != nil {
		return nil, err
	}
	return &Runner{
		binDir: binDir,
		// The tasks log warnings unless told otherwise: without RUST_LOG the
		// proofs library says nothing, not even that it fell back to the CPU.
		env: append(append([]string{"RUST_LOG=warn"}, os.Environ()...),
			"FIL_PROOFS_PARAMETER_CACHE="+paramsDir,
			"FIL_PROOFS_PARENT_CACHE="+parentsDir,
		),
		dir:      jobsDir,
		heavy:    make(chan struct{}, 1),
		cancels:  map[string]context.CancelFunc{},
		finished: map[string]chan struct{}{},
	}, nil
}

// SetEnv adds variables to the tasks' environment, over the daemon's own
// (config.Tasks). The parameter and parent cache stay as New set them. Call it
// before the first task runs.
func (r *Runner) SetEnv(env map[string]string) {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// Later entries win in os/exec: keep the two caches last.
	n := len(r.env) - 2
	merged := append([]string{}, r.env[:n]...)
	for _, k := range keys {
		merged = append(merged, k+"="+env[k])
	}
	r.env = append(merged, r.env[n:]...)
}

func newJobID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return time.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

// jobID is the form of newJobID. Ids come in from callers and name a file.
var jobID = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-[0-9a-f]{8}$`)

func (r *Runner) jobPath(id string) string { return filepath.Join(r.dir, id+".json") }

func (r *Runner) save(j *Job) error { return store.WriteJSON(r.jobPath(j.ID), j) }

// Run executes task with req synchronously and records it as a job. It
// returns the job; the job's Error is set if the task failed. err is only for
// failures to record the job.
func (r *Runner) Run(ctx context.Context, task string, sector *uint64, req any, prio int) (*Job, error) {
	j := &Job{ID: newJobID(), Task: task, Sector: sector, State: Running, StartedAt: time.Now().UTC()}
	// Recorded from the start, like a background job: if the daemon dies
	// while it runs, the next one finds the process and stops it.
	if err := r.save(j); err != nil {
		return j, err
	}
	return j, r.exec(ctx, j, req, prio)
}

// Start runs task in the background and calls done with the finished job. It
// returns the job as started; the running one is the goroutine's alone.
func (r *Runner) Start(task string, sector *uint64, req any, prio int, done func(*Job)) (*Job, error) {
	j := &Job{ID: newJobID(), Task: task, Sector: sector, State: Running, StartedAt: time.Now().UTC()}
	if err := r.save(j); err != nil {
		return nil, err
	}
	started := *j
	ctx, cancel := context.WithCancel(context.Background())
	fin := make(chan struct{})
	r.mu.Lock()
	if r.stopping {
		r.mu.Unlock()
		cancel()
		_ = os.Remove(r.jobPath(j.ID))
		return nil, errors.New("the daemon is shutting down")
	}
	r.cancels[j.ID] = cancel
	r.finished[j.ID] = fin
	r.mu.Unlock()
	go func() {
		defer cancel()
		if err := r.exec(ctx, j, req, prio); err != nil {
			// The task didn't run, or its outcome couldn't be saved. Try to
			// leave the record in a final state either way.
			if j.State == Running {
				j.State, j.Error = Failed, &TaskError{Kind: "internal", Message: err.Error()}
			}
			if serr := r.save(j); serr != nil {
				log.Printf("runner: saving job %s: %v", j.ID, serr)
			}
		}
		r.mu.Lock()
		delete(r.cancels, j.ID)
		r.mu.Unlock()
		done(j)
		r.mu.Lock()
		delete(r.finished, j.ID)
		r.mu.Unlock()
		close(fin)
	}()
	return &started, nil
}

// Shutdown stops every background job and waits, until ctx ends, for them to
// finish. Their records say interrupted, as after a crash, and their done
// callbacks run. No job can be started afterwards.
func (r *Runner) Shutdown(ctx context.Context) {
	r.mu.Lock()
	r.stopping = true
	var fins []chan struct{}
	for id, cancel := range r.cancels {
		cancel()
		fins = append(fins, r.finished[id])
	}
	r.mu.Unlock()
	for _, fin := range fins {
		select {
		case <-fin:
		case <-ctx.Done():
			return
		}
	}
}

// Cancel stops a running background job.
func (r *Runner) Cancel(id string) bool {
	r.mu.Lock()
	c, ok := r.cancels[id]
	r.mu.Unlock()
	if ok {
		c()
	}
	return ok
}

func (r *Runner) exec(ctx context.Context, j *Job, req any, prio int) error {
	if heavyTasks[j.Task] {
		select {
		case r.heavy <- struct{}{}:
			defer func() { <-r.heavy }()
		case <-ctx.Done():
			return r.finish(j, nil, "", ctx.Err())
		}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	// Every request carries the envelope version.
	body = bytes.TrimSpace(body)
	switch {
	case len(body) < 2 || body[0] != '{':
		return fmt.Errorf("the request for %s is not a JSON object", j.Task)
	case len(bytes.TrimSpace(body[1:len(body)-1])) == 0:
		body = []byte(`{"v":1}`)
	default:
		body = append([]byte(`{"v":1,`), body[1:]...)
	}

	stderrPath := filepath.Join(r.dir, j.ID+".stderr.log")
	stderr, err := os.Create(stderrPath)
	if err != nil {
		return err
	}
	defer stderr.Close()

	cmd := exec.CommandContext(ctx, filepath.Join(r.binDir, j.Task))
	cmd.Env = r.env
	cmd.Stdin = bytes.NewReader(body)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	// The task gets its own process group, so a cancel reaches whatever it
	// started, and a later daemon can find and stop it (MarkInterrupted).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 30 * time.Second

	if err := cmd.Start(); err != nil {
		return r.finish(j, nil, "", err)
	}
	if prio != 0 {
		// The group, not the process: that covers threads the task has
		// already started.
		_ = syscall.Setpriority(syscall.PRIO_PGRP, cmd.Process.Pid, prio)
	}
	j.Pid = cmd.Process.Pid
	_ = r.save(j)
	runErr := cmd.Wait()
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // anything it left behind
	j.Pid = 0
	if err := ctx.Err(); err != nil {
		// Wait reports a killed process, not why it was killed.
		runErr = err
	}
	j.GPUFallback = gpuFallback(stderrPath)
	return r.finish(j, stdout.Bytes(), tailFile(stderrPath, 4096), runErr)
}

// gpuFallbackMarks are what the proofs library logs (at warn level) when a
// GPU build carries on without the GPU.
var gpuFallbackMarks = []string{"falling back to CPU", "Cannot instantiate GPU", "no GPU found"}

// gpuFallback returns the first line of a task's log that says the GPU was
// not used, shortened, or "".
func gpuFallback(logPath string) string {
	f, err := os.Open(logPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(io.LimitReader(f, 16<<20))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		for _, m := range gpuFallbackMarks {
			if i := strings.Index(line, m); i >= 0 {
				if line = line[i:]; len(line) > 300 {
					line = line[:300]
				}
				return line
			}
		}
	}
	return ""
}

// finish records the outcome of a task run from its stdout envelope.
func (r *Runner) finish(j *Job, stdout []byte, stderrTail string, runErr error) error {
	now := time.Now().UTC()
	j.EndedAt = &now
	j.DurationMs = now.Sub(j.StartedAt).Milliseconds()

	var env struct {
		OK    bool       `json:"ok"`
		Error *TaskError `json:"error"`
	}
	parsed := len(stdout) > 0 && json.Unmarshal(stdout, &env) == nil
	switch {
	case parsed && env.OK:
		j.State, j.Result = Done, json.RawMessage(bytes.TrimSpace(stdout))
	case parsed && env.Error != nil:
		j.State, j.Error = Failed, env.Error
	case errors.Is(runErr, context.Canceled) && r.isStopping():
		j.State, j.Error = Interrupted, &TaskError{Kind: "interrupted", Message: "the daemon stopped while this job ran"}
	case errors.Is(runErr, context.Canceled):
		j.State, j.Error = Canceled, &TaskError{Kind: "canceled", Message: "canceled"}
	case errors.Is(runErr, context.DeadlineExceeded):
		j.State, j.Error = Failed, &TaskError{Kind: "timeout", Message: "stopped: it ran out of time"}
	default:
		msg := "task produced no result"
		if runErr != nil {
			msg = runErr.Error()
		}
		j.State, j.Error = Failed, &TaskError{Kind: "crash", Message: msg}
	}
	if j.State != Done {
		j.StderrTail = stderrTail
	}
	return r.save(j)
}

func (r *Runner) isStopping() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopping
}

// Wait blocks until job id is no longer running or ctx ends, and returns its
// latest record. A background job wakes it once its done callback has run, so
// whatever it drives has advanced by then; other jobs are polled.
func (r *Runner) Wait(ctx context.Context, id string) (*Job, error) {
	for {
		j, err := r.Get(id)
		if err != nil || j.State != Running {
			return j, err
		}
		r.mu.Lock()
		fin := r.finished[id]
		r.mu.Unlock()
		var poll <-chan time.Time
		if fin == nil {
			poll = time.After(2 * time.Second)
		}
		select {
		case <-fin:
		case <-poll:
		case <-ctx.Done():
			return j, nil
		}
	}
}

func (r *Runner) Get(id string) (*Job, error) {
	if !jobID.MatchString(id) {
		return nil, fmt.Errorf("no job %q", id)
	}
	var j Job
	if err := store.ReadJSON(r.jobPath(id), &j); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("no job %q", id)
		}
		return nil, err
	}
	return &j, nil
}

// List returns the most recent jobs first, at most limit of them (all for a
// limit of 0 or less).
func (r *Runner) List(limit int) ([]*Job, error) {
	names, err := filepath.Glob(filepath.Join(r.dir, "*.json"))
	if err != nil {
		return nil, err
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names))) // ids start with a timestamp
	var out []*Job
	for _, n := range names {
		if limit > 0 && len(out) == limit {
			break
		}
		var j Job
		if store.ReadJSON(n, &j) == nil {
			out = append(out, &j)
		}
	}
	return out, nil
}

// MarkInterrupted flags jobs left running by a previous daemon, and stops
// their processes if they outlived it: a step run again next to its orphan
// would write the same files. It is the daemon's start-up pass over the jobs
// directory, so it also tidies it: temp files of a write the crash cut short
// go, and so do the oldest records beyond keepJobs.
func (r *Runner) MarkInterrupted() ([]*Job, error) {
	store.CleanTmp(r.dir)
	names, err := filepath.Glob(filepath.Join(r.dir, "*.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(names) // ids start with a timestamp: oldest first
	var out []*Job
	for i, n := range names {
		var j Job
		if store.ReadJSON(n, &j) != nil || j.State != Running {
			if i < len(names)-keepJobs {
				_ = os.Remove(n)
				_ = os.Remove(strings.TrimSuffix(n, ".json") + ".stderr.log")
			}
			continue
		}
		r.killOrphan(&j)
		j.Pid = 0
		j.State = Interrupted
		j.Error = &TaskError{Kind: "interrupted", Message: "the daemon stopped while this job ran"}
		if err := r.save(&j); err != nil {
			return nil, err
		}
		out = append(out, &j)
	}
	return out, nil
}

// killOrphan kills the process group of j's task if it is still that task's
// (the pid may have been reused since).
func (r *Runner) killOrphan(j *Job) {
	if j.Pid <= 1 {
		return
	}
	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", j.Pid))
	switch {
	case err == nil:
		// A binary rebuilt while the task ran shows as "<path> (deleted)".
		if filepath.Base(strings.TrimSuffix(exe, " (deleted)")) != j.Task {
			return
		}
	case errors.Is(err, os.ErrNotExist):
		// The task itself is gone. If its group still has members they are
		// what it started: a pid is not given out again while a process
		// group goes by it.
		if syscall.Kill(-j.Pid, 0) != nil {
			return
		}
	default:
		return
	}
	log.Printf("runner: job %s: stopping its orphaned %s (process group %d)", j.ID, j.Task, j.Pid)
	_ = syscall.Kill(-j.Pid, syscall.SIGKILL)
	for range 50 {
		if syscall.Kill(-j.Pid, 0) != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func tailFile(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > n {
		_, _ = f.Seek(-n, io.SeekEnd)
	}
	b, _ := io.ReadAll(f)
	return string(b)
}
