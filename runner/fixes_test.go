package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// alive reports whether pid is a running process (not gone, not a zombie).
func alive(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	// "pid (comm) state ...": the state follows the last ")".
	s := string(b)
	i := strings.LastIndex(s, ")")
	return i >= 0 && i+2 < len(s) && s[i+2] != 'Z'
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 100 {
		if ok() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// orphan starts task as a previous daemon would have (own process group) and
// records it as a running job.
func orphan(t *testing.T, r *Runner, task string, args ...string) (*exec.Cmd, *Job) {
	t.Helper()
	cmd := exec.Command(filepath.Join(r.binDir, task), args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	j := &Job{ID: newJobID(), Task: task, State: Running, StartedAt: time.Now(), Pid: cmd.Process.Pid}
	if err := r.save(j); err != nil {
		t.Fatal(err)
	}
	return cmd, j
}

// An orphan is found and stopped even after its binary was rebuilt, which
// makes /proc name it "<path> (deleted)".
func TestKillOrphanOfARebuiltBinary(t *testing.T) {
	r, bin := newTestRunner(t)
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip(err)
	}
	data, err := os.ReadFile(sleep)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "fm-pc1"), data, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd, j := orphan(t, r, "fm-pc1", "60")
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	if err := os.Remove(filepath.Join(bin, "fm-pc1")); err != nil {
		t.Fatal(err)
	}
	got, err := r.MarkInterrupted()
	if err != nil || len(got) != 1 || got[0].ID != j.ID || got[0].State != Interrupted {
		t.Fatalf("%+v %v", got, err)
	}
	select {
	case <-exited:
	case <-time.After(30 * time.Second): // generous: the machine may be busy proving
		t.Fatal("the orphan still runs")
	}
}

// What a task started outlives the task: the group is stopped all the same.
func TestKillOrphanGroupWithoutItsLeader(t *testing.T) {
	r, bin := newTestRunner(t)
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	fakeTask(t, bin, "fm-pc2", "sleep 60 &\necho $! > "+pidFile+"\n")
	cmd, _ := orphan(t, r, "fm-pc2")
	if err := cmd.Wait(); err != nil { // the leader is gone
		t.Fatal(err)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || !alive(child) {
		t.Fatalf("child %q not running: %v", b, err)
	}
	if _, err := r.MarkInterrupted(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the task's child to stop", func() bool { return !alive(child) })
}

// A pid that now belongs to something else is left alone.
func TestKillOrphanSparesAReusedPid(t *testing.T) {
	r, _ := newTestRunner(t)
	sleep := exec.Command("sleep", "60")
	sleep.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sleep.Start(); err != nil {
		t.Skip(err)
	}
	defer func() { _ = sleep.Process.Kill(); _ = sleep.Wait() }()
	j := &Job{ID: newJobID(), Task: "fm-c2", State: Running, StartedAt: time.Now(), Pid: sleep.Process.Pid}
	if err := r.save(j); err != nil {
		t.Fatal(err)
	}
	if _, err := r.MarkInterrupted(); err != nil {
		t.Fatal(err)
	}
	if !alive(sleep.Process.Pid) {
		t.Fatal("killed a process that is not the task")
	}
}

// Shutdown stops running jobs; their records say interrupted, as after a
// crash, and nothing new starts.
func TestShutdownInterruptsJobs(t *testing.T) {
	r, bin := newTestRunner(t)
	fakeTask(t, bin, "fm-slow", "cat >/dev/null; sleep 60\n")
	done := make(chan *Job, 1)
	j, err := r.Start("fm-slow", nil, map[string]int{}, PrioSealing, func(j *Job) { done <- j })
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the task to start", func() bool { got, _ := r.Get(j.ID); return got != nil && got.Pid > 0 })
	if j.Pid != 0 || j.State != Running {
		t.Fatalf("Start returned the running job, not a copy: %+v", j)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r.Shutdown(ctx)
	select {
	case fin := <-done:
		if fin.State != Interrupted || fin.Error == nil || fin.Error.Kind != "interrupted" {
			t.Fatalf("%+v", fin)
		}
	default:
		t.Fatal("Shutdown returned before the job was done")
	}
	if got, _ := r.Get(j.ID); got.State != Interrupted || got.Pid != 0 {
		t.Fatalf("record: %+v", got)
	}
	if _, err := r.Start("fm-slow", nil, map[string]int{}, PrioSealing, func(*Job) {}); err == nil {
		t.Fatal("a job started after Shutdown")
	}
	if l, _ := r.List(0); len(l) != 1 {
		t.Fatalf("the refused job left a record: %d", len(l))
	}
}

// A synchronous job has a record with its pid while it runs, so a daemon that
// dies under it leaves something to find.
func TestRunIsRecordedWhileItRuns(t *testing.T) {
	r, bin := newTestRunner(t)
	fakeTask(t, bin, "fm-wpost", "cat >/dev/null; sleep 60\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ran := make(chan *Job, 1)
	go func() {
		j, _ := r.Run(ctx, "fm-wpost", nil, map[string]int{}, PrioPoSt)
		ran <- j
	}()
	var pid int
	waitFor(t, "the running record", func() bool {
		l, _ := r.List(0)
		if len(l) == 1 && l[0].State == Running && l[0].Pid > 0 {
			pid = l[0].Pid
		}
		return pid > 0
	})
	cancel()
	if j := <-ran; j.State != Canceled || j.Pid != 0 {
		t.Fatalf("%+v", j)
	}
	waitFor(t, "the task to stop", func() bool { return !alive(pid) })
}

func TestListAllAndPrune(t *testing.T) {
	r, _ := newTestRunner(t)
	var ids []string
	for i := range 6 {
		// Ids sort by their timestamp; make them differ.
		id := fmt.Sprintf("20260101-00000%d-0000000%d", i, i)
		ids = append(ids, id)
		state := Done
		if i == 0 {
			state = Running // never pruned: it is flagged instead
		}
		if err := r.save(&Job{ID: id, Task: "fm-ap", State: state, StartedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r.dir, id+".stderr.log"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(r.dir, ids[5]+".json.123.tmp"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if l, _ := r.List(0); len(l) != 6 {
		t.Fatalf("list all: %d", len(l))
	}
	if l, _ := r.List(2); len(l) != 2 || l[0].ID != ids[5] {
		t.Fatalf("list 2: %+v", l)
	}
	old := keepJobs
	keepJobs = 2
	defer func() { keepJobs = old }()
	if got, err := r.MarkInterrupted(); err != nil || len(got) != 1 || got[0].ID != ids[0] {
		t.Fatalf("%+v %v", got, err)
	}
	l, _ := r.List(0)
	var left []string
	for _, j := range l {
		left = append(left, j.ID)
	}
	// The two newest, and the interrupted one.
	if strings.Join(left, " ") != strings.Join([]string{ids[5], ids[4], ids[0]}, " ") {
		t.Fatalf("left: %v", left)
	}
	rest, _ := filepath.Glob(filepath.Join(r.dir, "*"))
	if len(rest) != 6 { // three records, three logs, no temp file
		t.Fatalf("files left: %v", rest)
	}
}
