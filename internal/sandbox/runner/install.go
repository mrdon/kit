package runner

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
)

const (
	serviceName = "kit-runner"
	systemUser  = "kit-runner"
	systemHome  = "/var/lib/kit-runner"
	// systemBinary is owned by the service user, in a directory it owns,
	// because the runner replaces its own binary when it self-updates.
	// Nothing else runs it: root never executes this file.
	systemBinary = systemHome + "/bin/kit-runner"
	// systemLink is a convenience for people at a shell.
	systemLink = "/usr/local/bin/kit-runner"
	systemUnit = "/etc/systemd/system/kit-runner.service"
	// ExitRevoked is the exit status for a revoked runner; the unit tells
	// systemd not to restart on it.
	ExitRevoked = 77
)

// InstallOptions drives Install and Uninstall. The function fields exist
// so the whole flow can be exercised without touching the machine: tests
// (and --dry-run) replace the commands and redirect the files.
type InstallOptions struct {
	URL, Token string
	// UserMode installs a systemctl --user service for the current user
	// instead of a system service under a dedicated user. No sudo needed.
	UserMode bool
	// HostRoot is passed through to the service (development only).
	HostRoot bool
	// AllowInsecure is passed through as --insecure-dev (development only).
	AllowInsecure bool
	// DryRun prints every step and changes nothing.
	DryRun bool
	// Root is prepended to every file path written (tests).
	Root string
	// Home is the invoking user's home for UserMode; defaults to $HOME.
	Home string
	// Exe is the running binary to copy; defaults to os.Executable().
	Exe string
	Out io.Writer

	// Run executes a command; env entries are added to its environment.
	Run func(env []string, name string, args ...string) error
	// LookupUID resolves a user name to its numeric id.
	LookupUID func(name string) (string, error)
	// Euid reports the effective uid.
	Euid func() int
}

func (o *InstallOptions) defaults() error {
	if o.Out == nil {
		o.Out = os.Stdout
	}
	if o.Run == nil {
		o.Run = runCommand
	}
	if o.LookupUID == nil {
		o.LookupUID = func(name string) (string, error) {
			u, err := user.Lookup(name)
			if err != nil {
				return "", err
			}
			return u.Uid, nil
		}
	}
	if o.Euid == nil {
		o.Euid = os.Geteuid
	}
	if o.Home == "" {
		o.Home = os.Getenv("HOME")
	}
	if o.Exe == "" {
		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("finding this binary: %w", err)
		}
		o.Exe = exe
	}
	return nil
}

func runCommand(env []string, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}

// layout is where one install mode puts things.
type layout struct {
	binary, stateDir, unit string
	// link, if set, is a symlink to the binary on the usual PATH.
	link string
	// asUser prefixes a command so it runs as the service user.
	asUser []string
	// systemctl is "systemctl" plus "--user" in user mode.
	systemctl []string
}

func (o *InstallOptions) layout() layout {
	if o.UserMode {
		return layout{
			binary:    filepath.Join(o.Home, ".local/bin/kit-runner"),
			stateDir:  filepath.Join(o.Home, ".local/state/kit-runner"),
			unit:      filepath.Join(o.Home, ".config/systemd/user/kit-runner.service"),
			systemctl: []string{"systemctl", "--user"},
		}
	}
	return layout{
		binary:    systemBinary,
		link:      systemLink,
		stateDir:  filepath.Join(systemHome, "state"),
		unit:      systemUnit,
		asUser:    []string{"runuser", "-u", systemUser, "--"},
		systemctl: []string{"systemctl"},
	}
}

// step runs one command, or prints it under --dry-run.
func (o *InstallOptions) step(env []string, argv ...string) error {
	fmt.Fprintf(o.Out, "  $ %s\n", strings.Join(argv, " "))
	if o.DryRun {
		return nil
	}
	return o.Run(env, argv[0], argv[1:]...)
}

func (o *InstallOptions) write(path string, data []byte, mode os.FileMode) error {
	fmt.Fprintf(o.Out, "  write %s\n", path)
	if o.DryRun {
		return nil
	}
	full := filepath.Join(o.Root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return fmt.Errorf("creating %s: %w", filepath.Dir(path), err)
	}
	if err := os.WriteFile(full, data, mode); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return os.Chmod(full, mode)
}

// Install sets the runner up as a service: copies the binary, checks that
// a sandbox starts, registers with Kit, and enables a systemd unit. System
// mode is the only thing in kit-runner that needs root, and only here: the
// service itself runs as the unprivileged kit-runner user.
func Install(o InstallOptions) error {
	if err := o.defaults(); err != nil {
		return err
	}
	if o.URL == "" || o.Token == "" {
		return errors.New("install needs --url and a registration token on --token-file (\"-\" reads it from standard input); make one in Kit's console under Admin, Sandbox runners")
	}
	if err := CheckKitURL(o.URL, o.AllowInsecure); err != nil {
		return err
	}
	if !o.UserMode && !o.DryRun && o.Root == "" && o.Euid() != 0 {
		return errors.New("a system install needs root: run with sudo, or use --user to install for your own account")
	}
	l := o.layout()
	bin, err := os.ReadFile(o.Exe)
	if err != nil {
		return fmt.Errorf("reading this binary: %w", err)
	}
	fmt.Fprintln(o.Out, "Installing kit-runner:")
	uid, err := o.prepareAccount(l)
	if err != nil {
		return err
	}
	if err := o.placeBinary(l, bin); err != nil {
		return err
	}
	// Fails with the fix spelled out if sandboxes do not work here.
	if err := o.step(nil, append(l.asUser, l.binary, "check")...); err != nil {
		return fmt.Errorf("sandbox check failed, nothing was registered: %w", err)
	}
	// The token goes in the environment, not on the command line, where
	// any local user could read it from the process list.
	reg := append(l.asUser, l.binary, "register", "--url", o.URL, "--state-dir", l.stateDir)
	if o.AllowInsecure {
		reg = append(reg, "--insecure-dev")
	}
	if err := o.step([]string{"KIT_RUNNER_TOKEN=" + o.Token}, reg...); err != nil {
		return fmt.Errorf("registering with Kit: %w", err)
	}
	if err := o.write(l.unit, []byte(unitFile(o, l, uid)), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", "--now", serviceName}} {
		if err := o.step(nil, append(l.systemctl, args...)...); err != nil {
			return err
		}
	}
	fmt.Fprintln(o.Out, "Done. The runner will appear in Kit's runner list within a few seconds.")
	return nil
}

// placeBinary installs the binary where the service user can replace it
// (self-update), and links it onto the PATH.
func (o *InstallOptions) placeBinary(l layout, bin []byte) error {
	if err := o.write(l.binary, bin, 0o755); err != nil {
		return err
	}
	if o.UserMode {
		return nil
	}
	dir := filepath.Dir(l.binary)
	if err := o.step(nil, "chown", "-R", systemUser+":", filepath.Join(o.Root, dir)); err != nil {
		return err
	}
	fmt.Fprintf(o.Out, "  link %s -> %s\n", l.link, l.binary)
	if o.DryRun {
		return nil
	}
	full := filepath.Join(o.Root, l.link)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return fmt.Errorf("creating %s: %w", filepath.Dir(l.link), err)
	}
	_ = os.Remove(full)
	if err := os.Symlink(l.binary, full); err != nil {
		return fmt.Errorf("linking %s: %w", l.link, err)
	}
	return nil
}

// prepareAccount creates the service user (system mode) and turns on
// lingering, so the user's systemd manager, which applies the per-session
// limits, runs without anyone logged in. It returns the service user's uid.
func (o *InstallOptions) prepareAccount(l layout) (string, error) {
	name := systemUser
	if o.UserMode {
		name = os.Getenv("USER")
	} else if _, err := o.LookupUID(systemUser); err != nil || o.DryRun {
		err := o.step(nil, "useradd", "--system", "--create-home", "--home-dir", systemHome,
			"--shell", "/usr/sbin/nologin", systemUser)
		if err != nil {
			return "", err
		}
	}
	if err := o.step(nil, "loginctl", "enable-linger", name); err != nil {
		return "", err
	}
	uid, err := o.LookupUID(name)
	if err != nil {
		if o.DryRun {
			return "<uid>", nil
		}
		return "", fmt.Errorf("looking up user %s: %w", name, err)
	}
	return uid, nil
}

// unitFile renders the systemd unit. The system unit points the service at
// its user's systemd manager (XDG_RUNTIME_DIR), which is what lets an
// unprivileged process put each sandbox in a scope with limits.
//
// The service always runs with --limits require: an installed runner that
// cannot cap a session's memory, CPU and process count refuses to start
// rather than run sessions unbounded.
func unitFile(o InstallOptions, l layout, uid string) string {
	userMode := o.UserMode
	run := l.binary + " run --limits require --state-dir " + l.stateDir
	if o.HostRoot {
		run += " --host-root"
	}
	if o.AllowInsecure {
		run += " --insecure-dev"
	}
	var b strings.Builder
	b.WriteString("[Unit]\nDescription=Kit sandbox runner\nAfter=network-online.target\nWants=network-online.target\n")
	if !userMode {
		fmt.Fprintf(&b, "After=user@%s.service\nWants=user@%s.service\n", uid, uid)
	}
	b.WriteString("\n[Service]\n")
	if !userMode {
		fmt.Fprintf(&b, "User=%s\nEnvironment=XDG_RUNTIME_DIR=/run/user/%s\n", systemUser, uid)
		fmt.Fprintf(&b, "Environment=DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/%s/bus\n", uid)
		b.WriteString("NoNewPrivileges=yes\n")
	}
	fmt.Fprintf(&b, "ExecStart=%s\nRestart=always\nRestartSec=5\nRestartPreventExitStatus=%d\n", run, ExitRevoked)
	b.WriteString("\n[Install]\n")
	if userMode {
		b.WriteString("WantedBy=default.target\n")
	} else {
		b.WriteString("WantedBy=multi-user.target\n")
	}
	return b.String()
}

// Uninstall removes everything Install created. Steps that fail because
// the thing is already gone are reported and skipped.
func Uninstall(o InstallOptions) error {
	if err := o.defaults(); err != nil {
		return err
	}
	if !o.UserMode && !o.DryRun && o.Root == "" && o.Euid() != 0 {
		return errors.New("removing a system install needs root: run with sudo, or use --user")
	}
	l := o.layout()
	fmt.Fprintln(o.Out, "Removing kit-runner:")
	soft := func(argv ...string) {
		if err := o.step(nil, argv...); err != nil {
			fmt.Fprintf(o.Out, "    (skipped: %v)\n", err)
		}
	}
	soft(append(l.systemctl, "disable", "--now", serviceName)...)
	o.remove(l.unit)
	soft(append(l.systemctl, "daemon-reload")...)
	o.remove(l.binary)
	if l.link != "" {
		o.remove(l.link)
	}
	if o.UserMode {
		o.remove(l.stateDir)
	} else {
		soft("loginctl", "disable-linger", systemUser)
		soft("userdel", "--remove", systemUser)
	}
	fmt.Fprintln(o.Out, "Done. Revoke the runner in Kit so its key stops working.")
	return nil
}

func (o *InstallOptions) remove(path string) {
	fmt.Fprintf(o.Out, "  remove %s\n", path)
	if o.DryRun {
		return
	}
	if err := wipe(filepath.Join(o.Root, path)); err != nil {
		fmt.Fprintf(o.Out, "    (skipped: %v)\n", err)
	}
}
