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
)

// sandboxEnv is the whole environment a command gets. The runner's own
// environment is cleared, so nothing leaks in by accident.
var sandboxEnv = [][2]string{
	{"PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
	{"HOME", "/workspace/tmp"},
	{"TMPDIR", "/tmp"},
	{"LANG", "C.UTF-8"},
	{"PYTHONUNBUFFERED", "1"},
}

// bwrapper builds sandbox command lines. It is the only place a command
// from Kit is ever turned into a process, and it always wraps it in
// bubblewrap: there is no code path that runs one directly on the host.
type bwrapper struct {
	bwrap      string // path to bwrap
	systemdRun string // path to systemd-run; empty means no limits
}

// isolationArgs are the namespace flags every sandbox gets: fresh user,
// PID, network (loopback only, no route out), IPC, UTS and cgroup
// namespaces, no capabilities, and death with the runner.
func isolationArgs() []string {
	return []string{
		"--unshare-user", "--unshare-pid", "--unshare-net", "--unshare-ipc",
		"--unshare-uts", "--unshare-cgroup-try",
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

// args is the full bwrap argument list for one command. The order matters:
// the root first, then the mounts inside it, then the root is remounted
// read-only (RootHost's root is a tmpfs bwrap creates, writable until then).
func (b *bwrapper) args(mode RootMode, rootfs, workspace, cmd string) []string {
	args := isolationArgs()
	args = append(args, rootArgs(mode, rootfs)...)
	args = append(args,
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/tmp",
		"--bind", workspace, "/workspace",
		"--remount-ro", "/",
		"--chdir", "/workspace/tmp",
		"--clearenv",
	)
	for _, kv := range sandboxEnv {
		args = append(args, "--setenv", kv[0], kv[1])
	}
	return append(args, "--", "/bin/sh", "-c", cmd)
}

// command wraps the bwrap invocation in a transient systemd scope when
// limits are available, so memory, CPU and process count are capped by
// the kernel for everything in the sandbox.
func (b *bwrapper) command(unit string, lim proto.Limits, bwrapArgs []string) *exec.Cmd {
	if b.systemdRun == "" {
		return exec.Command(b.bwrap, bwrapArgs...)
	}
	lim = withDefaults(lim)
	args := []string{
		"--user", "--scope", "--quiet", "--collect", "--unit", unit,
		"-p", "MemoryMax=" + strconv.Itoa(lim.MemoryMB) + "M",
		"-p", "MemorySwapMax=0",
		"-p", "TasksMax=" + strconv.Itoa(lim.Pids),
		"-p", "CPUQuota=" + strconv.Itoa(lim.CPUs*100) + "%",
		"--", b.bwrap,
	}
	return exec.Command(b.systemdRun, append(args, bwrapArgs...)...)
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
	b := &bwrapper{bwrap: bwrapPath}
	if mode == LimitsOff {
		return b, nil
	}
	err := probeSystemd()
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
	out, err := exec.CommandContext(ctx, path, "--user", "--scope", "--quiet", "--collect",
		"-p", "MemoryMax=64M", "-p", "TasksMax=16", "-p", "CPUQuota=100%", "--", "true").CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
