package runner

import (
	"os"
	"syscall"
)

// heldBytes adds up the files on the session's filesystem that processes
// in the session's sandbox hold open after deleting them. Such a file is
// on no path, so the walk in disk.go cannot see it, yet it takes disk
// until the last descriptor closes.
//
// The sandbox's processes are found by what they see as /workspace: the
// runner, which started them and owns their user namespace, can look
// through /proc/<pid>/root. This is as far as an unprivileged runner can
// go. It is a scan between polls like the rest of the budget, and a
// process that hides from /proc (it cannot, short of a kernel bug) or
// writes between two scans is bounded only by the free-space floor.
func heldBytes(sessionDir string) int64 {
	var want syscall.Stat_t
	if syscall.Stat(sessionDir, &want) != nil {
		return 0
	}
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	seen := map[uint64]bool{}
	var total int64
	for _, p := range procs {
		pid := p.Name()
		if pid[0] < '0' || pid[0] > '9' {
			continue
		}
		var ws syscall.Stat_t
		if syscall.Stat("/proc/"+pid+"/root/workspace", &ws) != nil || ws.Dev != want.Dev || ws.Ino != want.Ino {
			continue
		}
		fds, err := os.ReadDir("/proc/" + pid + "/fd")
		if err != nil {
			continue
		}
		for _, fd := range fds {
			var st syscall.Stat_t
			if syscall.Stat("/proc/"+pid+"/fd/"+fd.Name(), &st) != nil {
				continue
			}
			if st.Nlink != 0 || st.Dev != want.Dev || st.Mode&syscall.S_IFMT != syscall.S_IFREG || seen[st.Ino] {
				continue
			}
			seen[st.Ino] = true
			total += st.Blocks * 512
		}
	}
	return total
}
