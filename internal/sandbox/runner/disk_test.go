package runner

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

// These tests fill disks on purpose. Every budget here is a few MB and
// everything lands in the test's temp directory.

// Commands that end inside one poll were never measured, and nothing
// refused the next one: four quick writes left 380 MB on a 20 MB budget.
func TestDiskBudget_ShortCommandsAreMeasuredAndTheNextRefused(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	s.limits = proto.Limits{DiskMB: 5}
	write := func(n string) proto.ExecResult {
		return run(t, m, s, `head -c 3000000 /dev/zero > /workspace/tmp/f`+n+`; echo wrote`)
	}
	if res := write("1"); res.OverDisk || !strings.Contains(res.Stdout, "wrote") {
		t.Fatalf("3 MB in a 5 MB workspace: %+v", res)
	}
	res := write("2")
	if !res.OverDisk || !strings.Contains(res.Stderr, "finished, but") {
		t.Fatalf("a short command took the workspace to 6 MB of 5 and was not flagged: %+v", res)
	}
	res = write("3")
	if !res.OverDisk || strings.Contains(res.Stdout, "wrote") || !strings.Contains(res.Stderr, "not run") {
		t.Fatalf("a command ran in a workspace already over budget: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(s.dir, "tmp", "f3")); err == nil {
		t.Fatal("the refused command wrote its file")
	}
	if m.roomFor(s, 1) {
		t.Fatal("a write from Kit is allowed into a workspace over budget")
	}
	if got := measure(s.dir, 1<<62, 1<<62).bytes; got > 8<<20 {
		t.Fatalf("%d MB on disk against a 5 MB budget", got>>20)
	}
}

// A crash in the sandbox must not reach the host's core-dump handler,
// which runs as root and writes outside every limit.
func TestSandboxCrashLeavesNoCoreDump(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	res := run(t, m, s, `grep 'Max core file size' /proc/self/limits; ulimit -c unlimited 2>&1; ulimit -c`)
	fields := strings.Fields(strings.SplitN(res.Stdout, "\n", 2)[0])
	if len(fields) < 6 || fields[4] != "1" || fields[5] != "1" {
		t.Fatalf("core limit in the sandbox is not 1/1 (soft/hard): %q", res.Stdout)
	}
	if !strings.HasSuffix(strings.TrimSpace(res.Stdout), "\n0") {
		t.Fatalf("the core limit could be raised from inside: %+v", res)
	}

	// Crash a uniquely named program and look for its dump everywhere a
	// host puts one.
	const comm = "kitcoreprobe7"
	hostDumps := func() []string {
		var found []string
		for _, dir := range []string{"/var/lib/systemd/coredump", "/var/crash", "/var/lib/apport/coredump"} {
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				if strings.Contains(e.Name(), comm) {
					found = append(found, filepath.Join(dir, e.Name()))
				}
			}
		}
		return found
	}
	before := len(hostDumps())
	res = run(t, m, s, `python3 -c 'import ctypes, os, signal
ctypes.CDLL(None).prctl(15, b"`+comm+`", 0, 0, 0)
os.kill(os.getpid(), signal.SIGSEGV)'; echo "rc=$?"; ls /workspace/tmp`)
	if !strings.Contains(res.Stdout, "rc=139") {
		t.Fatalf("the probe did not die of SIGSEGV: %+v", res)
	}
	if strings.Contains(res.Stdout, "core") {
		t.Errorf("a core file was written in the workspace: %q", res.Stdout)
	}
	time.Sleep(1500 * time.Millisecond) // a dump handler runs after the process is gone
	if after := hostDumps(); len(after) != before {
		t.Fatalf("the crash left a core dump on the host: %v", after)
	}
}

// Empty files cost no blocks: 150,000 of them went unnoticed.
func TestDiskBudget_EntryCap(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	m.maxEntries = 300
	res := run(t, m, s, `i=0; while [ $i -lt 3000 ]; do : > /workspace/tmp/e$i; i=$((i+1)); done; echo finished`)
	if !res.OverDisk || !strings.Contains(res.Stderr, "too many files") {
		t.Fatalf("3000 empty files against a cap of 300 were not stopped: %+v", res)
	}
	if res = run(t, m, s, `echo ran`); !res.OverDisk || strings.Contains(res.Stdout, "ran") {
		t.Fatalf("a command ran in a workspace over its file cap: %+v", res)
	}
}

func TestLowInodesStopCommands(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	if _, inodes, ok := freeSpace(s.dir); !ok || inodes < 0 {
		t.Skip("skipping: this filesystem does not count inodes")
	}
	m.inodeFloor = 1 << 60
	if res := run(t, m, s, `echo ran`); !res.OverDisk || strings.Contains(res.Stdout, "ran") || !strings.Contains(res.Stderr, "inodes") {
		t.Fatalf("a command ran on a disk with no inodes to spare: %+v", res)
	}
}

// A file deleted while still open is on no path. The watcher finds it
// through the sandbox's /proc entries.
func TestDiskBudget_DeletedOpenFilesCount(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	s.limits = proto.Limits{DiskMB: 5}
	start := time.Now()
	res := run(t, m, s, `python3 - <<'PY'
import os, time
held = []
for i in range(4):
    f = open('/workspace/tmp/u%d' % i, 'wb'); os.unlink('/workspace/tmp/u%d' % i)
    f.write(b'x' * (3 << 20)); f.flush(); held.append(f)
time.sleep(15)
print("finished")
PY`)
	if !res.OverDisk || strings.Contains(res.Stdout, "finished") {
		t.Fatalf("12 MB held in deleted files against a 5 MB budget was not stopped (%s): %+v", time.Since(start), res)
	}
	// The files died with the command: the session is usable again.
	if res = run(t, m, s, `echo ran`); res.OverDisk || !strings.Contains(res.Stdout, "ran") {
		t.Fatalf("the session stayed over budget after the holder was killed: %+v", res)
	}
}

// The measuring walk runs on the host as the runner while code in the
// sandbox rearranges the tree. It must never leave the session: not to
// count a host directory, and not to chmod one.
func TestMeasureNeverFollowsASwappedSymlink(t *testing.T) {
	base := t.TempDir()
	session, outside, locked := filepath.Join(base, "session"), filepath.Join(base, "outside"), filepath.Join(base, "locked")
	for _, d := range []string{filepath.Join(session, "real"), outside, locked} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "big"), make([]byte, 4<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	link, toLocked := filepath.Join(session, "link"), filepath.Join(session, "locked")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(locked, toLocked); err != nil {
		t.Fatal(err)
	}
	a, real := filepath.Join(session, "a"), filepath.Join(session, "real")
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { // "a" flips between a directory and a symlink out
		defer close(done)
		_ = os.Rename(real, a)
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.Rename(a, real)
			_ = os.Rename(link, a)
			_ = os.Rename(a, link)
			_ = os.Rename(toLocked, a)
			_ = os.Rename(a, toLocked)
			_ = os.Rename(real, a)
		}
	}()
	deadline := time.Now().Add(1500 * time.Millisecond)
	n := 0
	for time.Now().Before(deadline) {
		n++
		if u := measure(session, 1<<62, 1<<62); u.bytes > 1<<20 {
			close(stop)
			<-done
			t.Fatalf("walk %d counted %d bytes from outside the session", n, u.bytes)
		}
		openUp(session)
	}
	close(stop)
	<-done
	if fi, err := os.Stat(locked); err != nil || fi.Mode().Perm() != 0 {
		t.Fatalf("a directory outside the session was chmodded through a symlink: %v %v", fi.Mode(), err)
	}
	t.Logf("%d walks while the tree was flipped", n)
}

func TestSandboxDevShmIsCapped(t *testing.T) {
	m, s, _ := testManager(t, LimitsOff)
	res := run(t, m, s, `df -k /dev/shm | tail -1 | awk '{print $2}'`)
	if got := strings.TrimSpace(res.Stdout); got != "65536" {
		t.Fatalf("/dev/shm is %s KiB, want %d: %+v", got, shmMB<<10, res)
	}
}

func TestUnknownLimitsModeIsAnError(t *testing.T) {
	if _, err := newBwrapper("/bin/true", "requier"); err == nil || !strings.Contains(err.Error(), "unknown limits mode") {
		t.Fatalf("a misspelt limits mode was accepted: %v", err)
	}
}

// More than MaxListedFiles files under keep/ used to be an error, and
// the run then saved nothing. Now the listing is the first part,
// shallowest paths first, and says it was cut.
func TestChangedFiles_TruncatesShallowFirst(t *testing.T) {
	dir := t.TempDir()
	deep := filepath.Join(dir, "keep", "venv", "lib")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range proto.MaxListedFiles + 200 {
		if err := os.WriteFile(filepath.Join(deep, "m"+strconv.Itoa(i)+".py"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"report.csv", "notes.md"} {
		if err := os.WriteFile(filepath.Join(dir, "keep", name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	res, rerr := changedFiles(t.Context(), dir, "keep", nil)
	if rerr != nil {
		t.Fatalf("a big tree is an error again: %v", rerr)
	}
	if !res.Truncated || len(res.Files) != proto.MaxListedFiles {
		t.Fatalf("truncated=%v with %d files, want the first %d and the flag", res.Truncated, len(res.Files), proto.MaxListedFiles)
	}
	if res.Files[0].Path != "keep/notes.md" || res.Files[1].Path != "keep/report.csv" {
		t.Fatalf("the top-level files must come first, got %s, %s", res.Files[0].Path, res.Files[1].Path)
	}
	again, _ := changedFiles(t.Context(), dir, "keep", nil)
	if again.Files[2].Path != res.Files[2].Path || again.Files[4999].Path != res.Files[4999].Path {
		t.Fatal("the same tree gave a different part the second time")
	}
}

// Sparse files are free to make and slow to hash: a listing reads only
// so much, says it stopped, and does not hash the same file twice.
func TestChangedFiles_HashBudgetAndCache(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "keep")
	if err := os.MkdirAll(keep, 0o755); err != nil {
		t.Fatal(err)
	}
	const n = 50 // x 25 MB = 1.25 GB, over the 1 GB a listing will hash
	for i := range n {
		f, err := os.Create(filepath.Join(keep, "s"+strconv.Itoa(100+i)))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(proto.MaxFileBytes); err != nil {
			t.Skipf("skipping: no sparse files here: %v", err)
		}
		f.Close()
	}
	var cache hashCache
	first, rerr := changedFiles(t.Context(), dir, "keep", &cache)
	if rerr != nil {
		t.Fatal(rerr)
	}
	want := proto.MaxListedHashBytes / proto.MaxFileBytes
	if !first.Truncated || len(first.Files) != want {
		t.Fatalf("first listing: truncated=%v, %d files; want cut at %d", first.Truncated, len(first.Files), want)
	}
	start := time.Now()
	second, rerr := changedFiles(t.Context(), dir, "keep", &cache)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if second.Truncated || len(second.Files) != n {
		t.Fatalf("second listing: truncated=%v, %d files; the cached ones should not count against the budget", second.Truncated, len(second.Files))
	}
	if second.Files[0].SHA256 != first.Files[0].SHA256 || second.Files[0].SHA256 == "" {
		t.Fatal("a cached hash differs")
	}
	// A changed file is hashed again.
	if err := os.WriteFile(filepath.Join(keep, "s100"), []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	third, _ := changedFiles(t.Context(), dir, "keep", &cache)
	if third.Files[0].SHA256 == first.Files[0].SHA256 || third.Files[0].Size != 7 {
		t.Fatalf("a changed file kept its cached hash: %+v", third.Files[0])
	}
	t.Logf("second listing of %d cached 25 MB files took %s", want, time.Since(start).Round(time.Millisecond))
}
