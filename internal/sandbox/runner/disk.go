package runner

import (
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// The workspace disk budget.
//
// A session's /workspace is a plain directory on the runner's disk, and
// an unprivileged process cannot give a directory a real quota (that
// takes root: a project quota or a loop mount). So the budget is held by
// two things together, and it is worth being exact about what each does:
//
//   - RLIMIT_FSIZE (trampoline.go) caps every single file at the budget.
//     This is enforced by the kernel and cannot be lifted from inside:
//     one `dd` cannot write past it, however fast the disk is.
//   - A watcher, while a command runs, measures the directory every
//     diskPoll and kills the command when the total is over budget, or
//     when the filesystem's free space falls under diskFloor. This is
//     what stops many files adding up. It is a poll, so a command can
//     overshoot by what it manages to write in one interval before it is
//     killed (on a fast SSD, on the order of 100 MB); it bounds the
//     damage, it is not a hard quota.
//
// A runner whose state directory is on its own filesystem gets a hard
// outer bound for free, and that is the recommended setup for a machine
// that matters.
const (
	diskPoll = 100 * time.Millisecond
	// diskFloor is the free space below which commands are killed no
	// matter whose budget is to blame.
	diskFloor = 512 << 20
)

// diskUsage returns the bytes of disk the tree at dir occupies, counting
// allocated blocks (a sparse file counts for what it really holds). Code
// in the sandbox owns the tree and can make a directory unreadable to
// hide what is in it; such directories are opened up and counted anyway.
func diskUsage(dir string) int64 {
	var total int64
	var walk func(string)
	walk = func(d string) {
		entries, err := os.ReadDir(d)
		if err != nil {
			if os.Chmod(d, 0o700) != nil {
				return
			}
			if entries, err = os.ReadDir(d); err != nil {
				return
			}
		}
		for _, e := range entries {
			p := filepath.Join(d, e.Name())
			var st syscall.Stat_t
			if syscall.Lstat(p, &st) != nil {
				continue
			}
			total += st.Blocks * 512
			if e.IsDir() {
				walk(p)
			}
		}
	}
	walk(dir)
	return total
}

// freeBytes is the space left, for an unprivileged writer, on the
// filesystem holding dir. ok is false when it cannot be read.
func freeBytes(dir string) (free int64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, false
	}
	return int64(st.Bavail) * st.Bsize, true //nolint:gosec // block counts fit
}

// overDisk reports whether the session directory is over budget, or the
// disk under it nearly full.
func overDisk(dir string, budget, floor int64) bool {
	if free, ok := freeBytes(dir); ok && free < floor {
		return true
	}
	return diskUsage(dir) > budget
}
