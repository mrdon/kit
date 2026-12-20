package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

// RootMode says what a sandbox sees as its root filesystem.
type RootMode string

const (
	// RootImage is production: the root is a versioned image fetched from
	// Kit, verified by sha256, cached and mounted read-only. Nothing of
	// the host's filesystem is visible.
	RootImage RootMode = "image"
	// RootHost is for development and tests only, and must be asked for
	// with --host-root: the host's own /usr (and /bin, /lib*, a few /etc
	// entries) are bound read-only so no image is needed. The sandbox
	// then sees the host's installed programs, though still not /home,
	// the runner's key, or the network.
	RootHost RootMode = "host"
)

// Default limits when Kit sends none.
const (
	defaultMemoryMB = 1024
	defaultCPUs     = 1
	defaultPids     = 256
	// defaultDiskMB is the budget for everything under /workspace.
	defaultDiskMB = 2048
	// tmpMB is the size of the sandbox's /tmp, a tmpfs. It is memory, so
	// it is kept well under the memory limit.
	tmpMB = 256
	// shmMB is the size of the sandbox's /dev/shm, likewise memory.
	shmMB = 64
)

// sandboxEnv is the whole environment a command gets, set with --setenv
// after --clearenv. Nothing of the runner's own environment reaches the
// command, or bwrap itself (see trampoline.go).
var sandboxEnv = [][2]string{
	{"PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
	{"HOME", "/workspace/tmp"},
	{"TMPDIR", "/tmp"},
	{"LANG", "C.UTF-8"},
	{"PYTHONUNBUFFERED", "1"},
}

// launchEnv is the environment of the processes between the runner and
// bwrap (systemd-run and the trampoline). It is an allow-list: only what
// systemd-run needs to reach the user's systemd manager. The trampoline
// then drops even these before bwrap starts.
func launchEnv() []string {
	env := []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	for _, k := range []string{"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// bwrapper builds sandbox command lines. It is the only place a command
// from Kit is ever turned into a process, and it always wraps it in
// bubblewrap: there is no code path that runs one directly on the host.
type bwrapper struct {
	bwrap      string // path to bwrap
	systemdRun string // path to systemd-run; empty means no limits
	self       string // this binary, which is also the trampoline
}

// isolationArgs are the namespace flags every sandbox gets: fresh user,
// PID, network (loopback only, no route out), IPC, UTS and cgroup
// namespaces, no capabilities, no further user namespaces (which would
// hand code inside a fresh set of capabilities to probe the kernel with),
// and death with the runner.
func isolationArgs() []string {
	return []string{
		"--unshare-user", "--unshare-pid", "--unshare-net", "--unshare-ipc",
		"--unshare-uts", "--unshare-cgroup-try",
		"--disable-userns", "--assert-userns-disabled",
		"--die-with-parent", "--new-session",
		"--hostname", "sandbox",
		"--cap-drop", "ALL",
	}
}

// rootArgs mounts the root filesystem read-only. For RootImage, rootfs is
// the unpacked image. For RootHost it is ignored.
func rootArgs(mode RootMode, rootfs string) []string {
	if mode == RootImage {
		return []string{"--ro-bind", rootfs, "/"}
	}
	args := []string{"--ro-bind", "/usr", "/usr"}
	// On a merged-/usr system these are symlinks into /usr; elsewhere
	// they are real directories.
	for _, dir := range []string{"bin", "sbin", "lib", "lib32", "lib64", "libx32"} {
		fi, err := os.Lstat("/" + dir)
		switch {
		case err != nil:
		case fi.Mode()&os.ModeSymlink != 0:
			args = append(args, "--symlink", "usr/"+dir, "/"+dir)
		default:
			args = append(args, "--ro-bind", "/"+dir, "/"+dir)
		}
	}
	for _, p := range []string{"/etc/alternatives", "/etc/ld.so.cache", "/etc/ld.so.conf", "/etc/ld.so.conf.d", "/etc/ssl/certs"} {
		args = append(args, "--ro-bind-try", p, p)
	}
	return args
}

// options is the bwrap option list for one sandbox, without the command.
// The order matters: the root first, then the mounts inside it, then the
// root is remounted read-only (RootHost's root is a tmpfs bwrap creates,
// writable until then).
func (b *bwrapper) options(mode RootMode, rootfs, workspace string) []string {
	args := isolationArgs()
	args = append(args, rootArgs(mode, rootfs)...)
	args = append(args,
		"--proc", "/proc",
		"--dev", "/dev",
		// /dev/shm is memory too, and world-writable: give it a size.
		"--size", strconv.Itoa(shmMB<<20), "--tmpfs", "/dev/shm",
		"--size", strconv.Itoa(tmpMB<<20), "--tmpfs", "/tmp",
		"--bind", workspace, "/workspace",
		"--remount-ro", "/",
		"--chdir", "/workspace/tmp",
		"--clearenv",
	)
	for _, kv := range sandboxEnv {
		args = append(args, "--setenv", kv[0], kv[1])
	}
	return args
}

// sandboxCmd is one sandbox ready to start. Close it after Start (or
// after deciding not to start).
type sandboxCmd struct {
	*exec.Cmd
	optsFile *os.File
}

func (c *sandboxCmd) Close() {
	if c.optsFile != nil {
		_ = c.optsFile.Close()
	}
}

// command builds the process for one sandboxed command:
//
//	[systemd-run --user --scope <limits> --] <self> __kit-sandbox-exec <max file>
//	    bwrap --args 3 -- /bin/sh -c <cmd>
//
// The bwrap options travel on file descriptor 3, not the command line:
// bwrap is PID 1 of the sandbox, so its command line is readable inside,
// and the options name host paths (the state directory, the image cache).
// The systemd scope, when limits are available, caps memory, CPU and
// process count for everything in the sandbox.
func (b *bwrapper) command(unit string, lim proto.Limits, opts []string, cmdline string) (*sandboxCmd, error) {
	lim = withDefaults(lim)
	optsFile, err := optionsFile(opts)
	if err != nil {
		return nil, err
	}
	argv := []string{b.self, trampolineArg, strconv.FormatInt(int64(lim.DiskMB)<<20, 10),
		b.bwrap, "--args", "3", "--", "/bin/sh", "-c", cmdline}
	if b.systemdRun != "" {
		argv = append([]string{
			b.systemdRun, "--user", "--scope", "--quiet", "--collect", "--unit", unit,
			"-p", "MemoryMax=" + strconv.Itoa(lim.MemoryMB) + "M",
			"-p", "MemorySwapMax=0",
			"-p", "TasksMax=" + strconv.Itoa(lim.Pids),
			"-p", "CPUQuota=" + strconv.Itoa(lim.CPUs*100) + "%",
			"--",
		}, argv...)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = launchEnv()
	cmd.ExtraFiles = []*os.File{optsFile} // becomes fd 3
	return &sandboxCmd{Cmd: cmd, optsFile: optsFile}, nil
}

// optionsFile returns an unlinked file holding the NUL-separated options,
// positioned at its start, for bwrap --args.
func optionsFile(opts []string) (*os.File, error) {
	f, err := os.CreateTemp("", "kit-sandbox-opts-")
	if err != nil {
		return nil, fmt.Errorf("preparing sandbox options: %w", err)
	}
	_ = os.Remove(f.Name())
	var buf strings.Builder
	for _, o := range opts {
		if strings.ContainsRune(o, 0) {
			f.Close()
			return nil, errors.New("sandbox option contains a NUL byte")
		}
		buf.WriteString(o)
		buf.WriteByte(0)
	}
	_, err = f.WriteString(buf.String())
	if err == nil {
		_, err = f.Seek(0, 0)
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("preparing sandbox options: %w", err)
	}
	return f, nil
}

func withDefaults(l proto.Limits) proto.Limits {
	if l.MemoryMB <= 0 {
		l.MemoryMB = defaultMemoryMB
	}
	if l.CPUs <= 0 {
		l.CPUs = defaultCPUs
	}
	if l.Pids <= 0 {
		l.Pids = defaultPids
	}
	if l.DiskMB <= 0 {
		l.DiskMB = defaultDiskMB
	}
	return l
}

// LimitsMode says how per-session limits are chosen.
type LimitsMode string

const (
	LimitsAuto    LimitsMode = "auto"    // use systemd if it works
	LimitsOff     LimitsMode = "off"     // never
	LimitsRequire LimitsMode = "require" // refuse to start without them
)

// newBwrapper finds bwrap and decides whether systemd limits are usable.
func newBwrapper(bwrapPath string, mode LimitsMode) (*bwrapper, error) {
	if bwrapPath == "" {
		p, err := exec.LookPath("bwrap")
		if err != nil {
			return nil, errors.New("bubblewrap is not installed (Debian/Ubuntu: sudo apt install bubblewrap)")
		}
		bwrapPath = p
	}
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("finding this binary, which starts every sandbox: %w", err)
	}
	b := &bwrapper{bwrap: bwrapPath, self: self}
	switch mode {
	case LimitsOff:
		return b, nil
	case LimitsAuto, LimitsRequire, "":
	default:
		// A typo must not quietly mean "auto", which can mean "none".
		return nil, fmt.Errorf("unknown limits mode %q: use auto, off or require", mode)
	}
	err = probeSystemd()
	if err == nil {
		b.systemdRun, _ = exec.LookPath("systemd-run")
		return b, nil
	}
	if mode == LimitsRequire {
		return nil, fmt.Errorf("per-session limits are required but systemd user scopes do not work here: %w", err)
	}
	return b, nil
}

// probeSystemd runs a trivial command in a limited user scope. It fails
// where there is no user manager or it does not delegate the controllers.
func probeSystemd() error {
	path, err := exec.LookPath("systemd-run")
	if err != nil {
		return errors.New("systemd-run not found")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--user", "--scope", "--quiet", "--collect",
		"-p", "MemoryMax=64M", "-p", "TasksMax=16", "-p", "CPUQuota=100%", "--", "true")
	cmd.Env = launchEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
