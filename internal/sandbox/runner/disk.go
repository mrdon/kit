package runner

import (
	"errors"
	"io/fs"
	"os"
	"strconv"
	"syscall"
	"time"
)

// The workspace disk budget.
//
// A session's /workspace is a plain directory on the runner's disk, and
// an unprivileged process cannot give a directory a real quota (that
// takes root: a project quota or a loop mount). So the budget is held by
// several things together, and it is worth being exact about what each
// does:
//
//   - RLIMIT_FSIZE (trampoline.go) caps every single file at the budget.
//     This is enforced by the kernel and cannot be lifted from inside:
//     one `dd` cannot write past it, however fast the disk is.
//   - The directory is measured (bytes and number of entries) before
//     every command and every write from Kit, while a command runs
//     (every diskPoll), and once more when a command exits. A session
//     found over budget gets no further command or write: Kit can still
//     read files out of it and must then close it.
//   - The filesystem's free space and free inodes are checked at the
//     same moments, and a command is killed when either falls under its
//     floor, no matter whose budget is to blame.
//   - Files a process in the sandbox holds open after deleting them are
//     on no path, so the walk cannot see them. They are found through
//     /proc/<pid>/fd of the sandbox's processes and counted (held.go).
//     Such a file dies with its command, so it can only be over budget
//     while that command runs.
//
// What this does not give: a hard quota. Between two measurements a
// command can write, in many files, as much as the disk takes in one
// diskPoll (on a fast SSD, a few hundred MB) before it is killed, and
// the next command is refused rather than the overshoot being undone.
// The floors are what protect the machine; the budget is what keeps one
// session from being the reason they trip.
//
// A runner whose state directory is on its own filesystem gets a hard
// outer bound for free, and that is the recommended setup for a machine
// that matters.
const (
	diskPoll = 100 * time.Millisecond
	// diskFloor is the free space below which commands are killed no
	// matter whose budget is to blame.
	diskFloor = 512 << 20
	// inodeFloor is the same for free inodes, on filesystems that count
	// them.
	inodeFloor = 20_000
	// defaultMaxEntries caps the files and directories in one session.
	// Empty files cost no blocks, so bytes alone do not bound them.
	defaultMaxEntries = 100_000
	// maxWalkDepth bounds how deep the measuring walk goes; it holds one
	// descriptor per level. A tree nested deeper counts as over budget.
	maxWalkDepth = 128
)

// Why a session is over budget; empty means it is not.
const (
	overBytes   = "it holds more than its disk budget"
	overEntries = "it holds too many files"
	overDepth   = "its directories are nested too deep to measure"
	overFloor   = "the runner's disk is nearly full"
	overInodes  = "the runner's disk is nearly out of inodes"
)

// usage is what a session directory occupies.
type usage struct {
	bytes   int64 // allocated blocks: a sparse file counts for what it holds
	entries int64
	tooDeep bool
}

// measure walks the tree at dir and adds it up, stopping early once the
// answer is "over" either way. Code in the sandbox owns the tree and
// changes it while it is walked. The walk goes through os.Root, one
// directory descriptor at a time, so a directory swapped for a symlink
// is never followed out of the session; and a directory made unreadable
// to hide what is in it is opened up through the same root, never by a
// path.
func measure(dir string, maxBytes, maxEntries int64) usage {
	var u usage
	root, err := os.OpenRoot(dir)
	if err != nil {
		return u
	}
	defer root.Close()
	walkUsage(root, &u, maxBytes, maxEntries, 0)
	return u
}

func (u *usage) over(maxBytes, maxEntries int64) bool {
	return u.tooDeep || u.bytes > maxBytes || u.entries > maxEntries
}

func walkUsage(root *os.Root, u *usage, maxBytes, maxEntries int64, depth int) {
	entries, err := readRoot(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if u.over(maxBytes, maxEntries) {
			return
		}
		name := e.Name()
		info, err := root.Lstat(name)
		if err != nil {
			continue
		}
		u.entries++
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			u.bytes += st.Blocks * 512
		}
		if !info.IsDir() {
			continue
		}
		if depth+1 >= maxWalkDepth {
			u.tooDeep = true
			return
		}
		sub, err := openSubRoot(root, name, info)
		if err != nil {
			continue
		}
		walkUsage(sub, u, maxBytes, maxEntries, depth+1)
		sub.Close()
	}
}

// readRoot lists the directory a root is open on.
func readRoot(root *os.Root) ([]fs.DirEntry, error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

// openSubRoot opens the directory name inside root, which Lstat just
// said is a real directory (was). If it has since been swapped for a
// symlink the open lands on something else: still inside the session,
// because os.Root refuses to leave it, but not what was measured, so it
// is refused. An unreadable directory is made readable through the root.
func openSubRoot(root *os.Root, name string, was fs.FileInfo) (*os.Root, error) {
	sub, err := root.OpenRoot(name)
	if errors.Is(err, fs.ErrPermission) {
		if root.Chmod(name, 0o700) != nil {
			return nil, err
		}
		sub, err = root.OpenRoot(name)
	}
	if err != nil {
		return nil, err
	}
	now, err := sub.Stat(".")
	if err != nil || !os.SameFile(was, now) {
		sub.Close()
		return nil, errors.New("directory changed while it was measured")
	}
	return sub, nil
}

// freeSpace is what is left, for an unprivileged writer, on the
// filesystem holding dir. ok is false when it cannot be read; inodes is
// -1 on a filesystem that does not count them.
func freeSpace(dir string) (bytes, inodes int64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, false
	}
	inodes = -1
	if st.Files > 0 {
		inodes = int64(st.Ffree) //nolint:gosec // inode counts fit
	}
	return int64(st.Bavail) * st.Bsize, inodes, true //nolint:gosec // block counts fit
}

// overBudget says why the session directory may take no more, or "".
// extra is bytes about to be written on top of what is there.
func (w diskWatch) overBudget(extra int64) string {
	if free, inodes, ok := freeSpace(w.dir); ok {
		if free-extra < w.floor {
			return overFloor
		}
		if inodes >= 0 && inodes < w.inodeFloor {
			return overInodes
		}
	}
	u := measure(w.dir, w.budget-extra, w.maxEntries)
	switch {
	case u.tooDeep:
		return overDepth
	case u.entries > w.maxEntries:
		return overEntries
	case u.bytes+extra > w.budget:
		return overBytes
	}
	if w.held != nil && u.bytes+extra+w.held(w.dir) > w.budget {
		return overBytes
	}
	return ""
}

// note is what a command's stderr is told when the budget stopped it.
func (w diskWatch) note(verb, why string) string {
	return "\n[" + verb + ": /workspace is over its limits (" + strconv.Itoa(w.mb) + " MB, " +
		strconv.FormatInt(w.maxEntries, 10) + " files): " + why + ". Nothing more can run in this sandbox.]\n"
}
