package runner

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func fakeTask(t *testing.T, dir, name, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func newTestRunner(t *testing.T) (*Runner, string) {
	t.Helper()
	bin := t.TempDir()
	r, err := New(bin, "/params", "/parents", filepath.Join(t.TempDir(), "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	return r, bin
}

func TestRunEnvelope(t *testing.T) {
	r, bin := newTestRunner(t)
	// The request arrives with the envelope version first; the env has the caches.
	fakeTask(t, bin, "fm-ok", `read req; case "$req" in '{"v":1,"x":1}') ;; *) echo "bad request $req" >&2; exit 3;; esac
[ "$FIL_PROOFS_PARAMETER_CACHE" = /params ] || exit 4
echo '{"ok":true,"y":2}'
`)
	fakeTask(t, bin, "fm-err", `cat >/dev/null; echo '{"ok":false,"error":{"kind":"faulty_sectors","message":"bad","sectors":[3]}}'`)
	fakeTask(t, bin, "fm-crash", `cat >/dev/null; echo boom >&2; exit 1`)
	ctx := context.Background()

	j, err := r.Run(ctx, "fm-ok", nil, map[string]int{"x": 1}, PrioPoSt)
	if err != nil || j.State != Done || string(j.Result) != `{"ok":true,"y":2}` {
		t.Fatalf("ok: %+v %v (%s)", j, err, j.StderrTail)
	}
	j, _ = r.Run(ctx, "fm-err", nil, map[string]int{}, PrioPoSt)
	if j.State != Failed || j.Error.Kind != "faulty_sectors" || len(j.Error.Sectors) != 1 {
		t.Fatalf("err: %+v", j)
	}
	j, _ = r.Run(ctx, "fm-crash", nil, map[string]int{}, PrioPoSt)
	if j.State != Failed || j.Error.Kind != "crash" || j.StderrTail != "boom\n" {
		t.Fatalf("crash: %+v", j)
	}
	if got, err := r.Get(j.ID); err != nil || got.State != Failed {
		t.Fatalf("get: %+v %v", got, err)
	}
	if l, _ := r.List(2); len(l) != 2 {
		t.Fatalf("list: %d", len(l))
	}
}

func TestStartWaitCancel(t *testing.T) {
	r, bin := newTestRunner(t)
	fakeTask(t, bin, "fm-sleep", "cat >/dev/null\nsleep 1\necho '{\"ok\":true}'\n")
	done := make(chan *Job, 2)
	j, err := r.Start("fm-sleep", nil, map[string]any{}, 0, func(j *Job) { done <- j })
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if got, _ := r.Wait(short, j.ID); got.State != Running {
		t.Fatalf("short wait: %+v", got)
	}
	if got, _ := r.Wait(context.Background(), j.ID); got.State != Done {
		t.Fatalf("wait: %+v", got)
	}
	if (<-done).State != Done {
		t.Fatal("done callback")
	}

	j, _ = r.Start("fm-sleep", nil, map[string]any{}, 0, func(j *Job) { done <- j })
	if !r.Cancel(j.ID) {
		t.Fatal("cancel")
	}
	if got := <-done; got.State != Canceled {
		t.Fatalf("canceled: %+v", got)
	}
}

func TestMarkInterrupted(t *testing.T) {
	r, _ := newTestRunner(t)
	j := &Job{ID: newJobID(), Task: "fm-pc1", State: Running, StartedAt: time.Now()}
	if err := r.save(j); err != nil {
		t.Fatal(err)
	}
	got, err := r.MarkInterrupted()
	if err != nil || len(got) != 1 || got[0].State != Interrupted {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestCancelStopsTheWholeTask(t *testing.T) {
	r, bin := newTestRunner(t)
	marker := filepath.Join(t.TempDir(), "started")
	// The task starts a child and waits for it, like a proof with helpers.
	fakeTask(t, bin, "fm-tree", "cat >/dev/null\nsleep 30 &\necho $! > "+marker+"\nwait\n")
	done := make(chan *Job, 1)
	j, err := r.Start("fm-tree", nil, map[string]any{}, PrioSealing, func(j *Job) { done <- j })
	if err != nil {
		t.Fatal(err)
	}
	var child int
	for range 100 {
		if b, err := os.ReadFile(marker); err == nil && len(b) > 1 {
			child, _ = strconv.Atoi(strings.TrimSpace(string(b)))
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if child == 0 {
		t.Fatal("the task did not start")
	}
	if got, _ := r.Get(j.ID); got.Pid == 0 {
		t.Fatalf("no pid recorded while running: %+v", got)
	}
	r.Cancel(j.ID)
	select {
	case got := <-done:
		if got.State != Canceled || got.Pid != 0 {
			t.Fatalf("canceled: %+v", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancel did not stop the task")
	}
	for range 50 {
		if syscall.Kill(child, 0) != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the task's child %d survived the cancel", child)
}

func TestRunDeadline(t *testing.T) {
	r, bin := newTestRunner(t)
	fakeTask(t, bin, "fm-hang", "cat >/dev/null\nsleep 30\n")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	j, err := r.Run(ctx, "fm-hang", nil, map[string]any{}, PrioPoSt)
	if err != nil || j.State != Failed || j.Error.Kind != "timeout" {
		t.Fatalf("%+v %v", j, err)
	}
}

func TestEmptyRequestAndBadIDs(t *testing.T) {
	r, bin := newTestRunner(t)
	fakeTask(t, bin, "fm-echo", `read req; [ "$req" = '{"v":1}' ] || { echo "bad request $req" >&2; exit 3; }; echo '{"ok":true}'`)
	if j, err := r.Run(context.Background(), "fm-echo", nil, struct{}{}, PrioPoSt); err != nil || j.State != Done {
		t.Fatalf("empty request: %+v %v", j, err)
	}
	if _, err := r.Run(context.Background(), "fm-echo", nil, []int{1}, PrioPoSt); err == nil {
		t.Fatal("a non-object request was accepted")
	}
	// An id names a file; it must not reach outside the jobs directory.
	if err := os.WriteFile(filepath.Join(filepath.Dir(r.dir), "secret.json"), []byte(`{"id":"x","state":"done"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"../secret", "", "x", "20260101-000000-zzzzzzzz"} {
		if j, err := r.Get(id); err == nil {
			t.Fatalf("Get(%q) = %+v", id, j)
		}
	}
}

func TestStartFailureIsRecorded(t *testing.T) {
	r, _ := newTestRunner(t)
	done := make(chan *Job, 1)
	// No such binary: the job must end failed on disk, not stay running.
	j, err := r.Start("fm-missing", nil, map[string]any{}, 0, func(j *Job) { done <- j })
	if err != nil {
		t.Fatal(err)
	}
	<-done
	if got, err := r.Wait(context.Background(), j.ID); err != nil || got.State != Failed {
		t.Fatalf("%+v %v", got, err)
	}
	// So must one whose request can't be sent at all.
	j, _ = r.Start("fm-missing", nil, []int{1}, 0, func(j *Job) { done <- j })
	<-done
	if got, _ := r.Get(j.ID); got.State != Failed || got.Error.Kind != "internal" {
		t.Fatalf("%+v", got)
	}
}

// SetEnv's variables reach the task over the daemon's own, and never replace
// the two caches the runner sets.
func TestSetEnv(t *testing.T) {
	t.Setenv("FH_FROM_DAEMON", "daemon")
	t.Setenv("FH_BOTH", "daemon")
	r, bin := newTestRunner(t)
	r.SetEnv(map[string]string{"FH_BOTH": "config", "FH_FROM_CONFIG": "1", "FIL_PROOFS_PARAMETER_CACHE": "/elsewhere"})
	fakeTask(t, bin, "fm-env", `cat >/dev/null
printf '{"ok":true,"got":"%s %s %s %s"}\n' "$FH_FROM_DAEMON" "$FH_BOTH" "$FH_FROM_CONFIG" "$FIL_PROOFS_PARAMETER_CACHE"
`)
	j, err := r.Run(context.Background(), "fm-env", nil, map[string]int{}, PrioPoSt)
	if err != nil || j.State != Done || string(j.Result) != `{"ok":true,"got":"daemon config 1 /params"}` {
		t.Fatalf("%+v %v (%s)", j, err, j.StderrTail)
	}
}

// A task that says in its log that it worked without the GPU is recorded as
// such, although it succeeded; tasks log warnings by default.
func TestGPUFallbackIsRecorded(t *testing.T) {
	r, bin := newTestRunner(t)
	fakeTask(t, bin, "fm-fallback", `cat >/dev/null
[ "$RUST_LOG" = warn ] || exit 5
echo '2026-01-01T00:00:00 WARN bellperson::gpu::locks > Cannot instantiate GPU Multiexp kernel! Error: no kernel image' >&2
echo '{"ok":true}'
`)
	fakeTask(t, bin, "fm-fine", `cat >/dev/null; echo "some other warning" >&2; echo '{"ok":true}'`)
	ctx := context.Background()
	j, err := r.Run(ctx, "fm-fallback", nil, map[string]int{}, PrioPoSt)
	if err != nil || j.State != Done || !strings.HasPrefix(j.GPUFallback, "Cannot instantiate GPU Multiexp kernel") {
		t.Fatalf("%+v %v", j, err)
	}
	if got, _ := r.Get(j.ID); got.GPUFallback == "" {
		t.Fatal("not in the saved record")
	}
	if j, _ = r.Run(ctx, "fm-fine", nil, map[string]int{}, PrioPoSt); j.State != Done || j.GPUFallback != "" {
		t.Fatalf("%+v", j)
	}
}
