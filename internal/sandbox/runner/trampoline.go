package runner

import (
	"fmt"
	"os"
	"strconv"
	"syscall"
)

// trampolineArg marks a process started to become a sandbox. The runner
// starts every sandbox as
//
//	<this binary> __kit-sandbox-exec <max file bytes> <bwrap> <bwrap args...>
//
// and that process does three things no flag of bwrap can do, then turns
// into bwrap:
//
//   - it caps the size of any one file the sandbox can write
//     (RLIMIT_FSIZE, inherited by everything inside and impossible to
//     raise there), which is the hard half of the workspace disk budget;
//   - it turns core dumps off for everything inside (RLIMIT_CORE = 1,
//     hard, so it cannot be raised). A crash in the sandbox is otherwise
//     handed to the HOST's core-dump handler, which runs as root, outside
//     every limit here, and writes the dump to the host's disk; the
//     FSIZE kill above is itself such a crash. The value is 1, not 0, on
//     purpose: with a piped core_pattern (systemd-coredump, apport) the
//     kernel still starts the handler at 0 and skips it only at 1, and 1
//     byte is under the smallest dump a file pattern will write.
//   - it execs bwrap with an EMPTY environment. bwrap stays alive as
//     PID 1 of the sandbox, and /proc/1/environ is readable inside it, so
//     whatever environment bwrap was started with is visible to sandboxed
//     code. --clearenv only cleans the command bwrap runs.
//
// It never runs a command from Kit: it can only become the program named
// by the runner itself.
const trampolineArg = "__kit-sandbox-exec"

// init turns the process into the sandbox when it was started as the
// trampoline. It lives in init, not in main, so that every binary that
// can start a sandbox (kit-runner, and the test binaries that run a
// runner in-process) can also be its trampoline.
func init() {
	if len(os.Args) < 4 || os.Args[1] != trampolineArg {
		return
	}
	fail := func(msg string, err error) {
		fmt.Fprintf(os.Stderr, "kit-runner sandbox start: %s: %v\n", msg, err)
		os.Exit(126)
	}
	maxFile, err := strconv.ParseUint(os.Args[2], 10, 64)
	if err != nil {
		fail("bad file size cap", err)
	}
	if maxFile > 0 {
		lim := syscall.Rlimit{Cur: maxFile, Max: maxFile}
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &lim); err != nil {
			fail("setting the file size cap", err)
		}
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{Cur: 1, Max: 1}); err != nil {
		fail("turning core dumps off", err)
	}
	// On success Exec does not return.
	fail("starting bwrap", syscall.Exec(os.Args[3], os.Args[3:], []string{}))
}
