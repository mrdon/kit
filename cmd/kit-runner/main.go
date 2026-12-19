// Command kit-runner runs agent code in a bubblewrap sandbox on a machine
// the tenant owns, on behalf of a Kit server (docs/agent-sandbox.md).
//
//	printf %s <registration token> | sudo kit-runner install --url https://kit.example --token-file -
//	kit-runner run
//
// It is one static binary and needs no root at runtime.
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/mrdon/kit/internal/buildinfo"
	"github.com/mrdon/kit/internal/sandbox/runner"
)

// updatePublicKey is the base64 ed25519 key self-updates are checked
// against, set at build time:
//
//	-ldflags "-X main.updatePublicKey=<base64>"
//
// Empty means this build never self-updates.
var updatePublicKey string

const usage = `kit-runner: sandbox runner for Kit

Commands:
  install     Install as a systemd service (sudo; or --user for your own account)
  uninstall   Remove what install created
  run         Connect to Kit and serve sandbox sessions
  register    Redeem a registration token and save this runner's key
  check       Verify a sandbox can start on this machine
  version     Print the version

Release tooling:
  release-keygen   Create a signing key pair for runner releases
  release-sign     Sign a runner binary for self-update
  release-verify   Check a binary's signature against a public key

Run "kit-runner <command> -h" for a command's flags.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmds := map[string]func([]string) error{
		"install": cmdInstall, "uninstall": cmdUninstall, "run": cmdRun,
		"register": cmdRegister, "check": cmdCheck, "version": cmdVersion,
		"release-keygen": cmdKeygen, "release-sign": cmdSign, "release-verify": cmdVerify,
	}
	cmd, ok := cmds[os.Args[1]]
	if !ok {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	err := cmd(os.Args[2:])
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
	case errors.Is(err, runner.ErrRestart):
		// A new binary is in place; systemd starts it.
	case errors.Is(err, runner.ErrRevoked):
		fmt.Fprintln(os.Stderr, "kit-runner:", err)
		os.Exit(runner.ExitRevoked)
	default:
		fmt.Fprintln(os.Stderr, "kit-runner:", err)
		os.Exit(1)
	}
}

// defaultStateDir is $KIT_RUNNER_STATE_DIR, else ~/.local/state/kit-runner.
func defaultStateDir() string {
	if d := os.Getenv("KIT_RUNNER_STATE_DIR"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "kit-runner-state"
	}
	return filepath.Join(home, ".local", "state", "kit-runner")
}

func updateKey() ed25519.PublicKey {
	raw, err := base64.StdEncoding.DecodeString(updatePublicKey)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil
	}
	return ed25519.PublicKey(raw)
}

func cmdVersion([]string) error {
	signed := "self-update off (no release key built in)"
	if updateKey() != nil {
		signed = "self-update on"
	}
	fmt.Printf("kit-runner %s (%s), %s\n", buildinfo.Version, buildinfo.Commit, signed)
	return nil
}

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	stateDir := fs.String("state-dir", defaultStateDir(), "where the runner keeps its key, images and sessions")
	hostRoot := fs.Bool("host-root", false,
		"DEVELOPMENT ONLY: bind this machine's /usr read-only as the sandbox root instead of the image from Kit")
	limits := fs.String("limits", "auto", "per-session limits through systemd: auto, off or require")
	insecure := fs.Bool("insecure-dev", false, insecureHelp)
	if err := fs.Parse(args); err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	r, err := runner.New(runner.Config{
		StateDir:      *stateDir,
		Version:       buildinfo.Version,
		HostRoot:      *hostRoot,
		Limits:        runner.LimitsMode(*limits),
		UpdateKey:     updateKey(),
		AllowInsecure: *insecure,
		Logger:        log,
	})
	if err != nil {
		return err
	}
	if updateKey() == nil {
		log.Warn("SELF-UPDATE IS OFF: this kit-runner was built without a release public key and will never update itself")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return r.Run(ctx)
}

func cmdRegister(args []string) error {
	fs := flag.NewFlagSet("register", flag.ContinueOnError)
	stateDir := fs.String("state-dir", defaultStateDir(), "where to save the runner's key")
	url := fs.String("url", "", "Kit's base URL, e.g. https://kit.example")
	tokenFile := fs.String("token-file", "", tokenFileHelp)
	insecure := fs.Bool("insecure-dev", false, insecureHelp)
	if err := fs.Parse(args); err != nil {
		return err
	}
	token, err := readToken(*tokenFile, os.Stdin)
	if err != nil {
		return err
	}
	id, err := runner.Register(context.Background(), runner.RegisterOptions{
		StateDir: *stateDir, URL: *url, Token: token, Version: buildinfo.Version, AllowInsecure: *insecure,
	})
	if err != nil {
		return err
	}
	fmt.Printf("Registered as %q (%s). Key saved in %s.\n", id.Name, id.RunnerID, *stateDir)
	return nil
}

func cmdCheck([]string) error {
	res, err := runner.Check("")
	if err != nil {
		return err
	}
	fmt.Printf("Sandbox OK (%s): no network, no /home, read-only root, none of the runner's environment.\n", res.Bwrap)
	if res.Limits {
		fmt.Println("Per-session limits OK (systemd user scopes).")
	} else {
		fmt.Printf("Per-session limits are NOT available in this shell: %s\n", res.LimitsNote)
		fmt.Println("(They need a systemd user manager; the installed service has one.)")
	}
	return nil
}

const (
	tokenFileHelp = "file holding the registration token; - reads it from standard input. " +
		"There is deliberately no --token flag: a token on a command line is visible to every user of the machine. " +
		"$KIT_RUNNER_TOKEN is used when this is not given"
	insecureHelp = "DEVELOPMENT ONLY: allow a plain-http Kit that is not on this machine"
)

// readToken gets the registration token without it ever being a command
// line argument: from a file, from standard input ("-"), or from
// $KIT_RUNNER_TOKEN.
func readToken(file string, stdin io.Reader) (string, error) {
	var raw []byte
	var err error
	switch file {
	case "":
		return strings.TrimSpace(os.Getenv("KIT_RUNNER_TOKEN")), nil
	case "-":
		raw, err = io.ReadAll(io.LimitReader(stdin, 4096))
	default:
		raw, err = os.ReadFile(file)
	}
	if err != nil {
		return "", fmt.Errorf("reading the registration token: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

func installFlags(name string, args []string) (runner.InstallOptions, string, error) {
	var o runner.InstallOptions
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.StringVar(&o.URL, "url", "", "Kit's base URL, e.g. https://kit.example")
	tokenFile := fs.String("token-file", "", tokenFileHelp)
	fs.BoolVar(&o.UserMode, "user", false, "install for your own account with systemctl --user (no sudo)")
	fs.BoolVar(&o.DryRun, "dry-run", false, "print what would be done and change nothing")
	fs.BoolVar(&o.HostRoot, "host-root", false, "DEVELOPMENT ONLY: run the service with --host-root")
	fs.BoolVar(&o.AllowInsecure, "insecure-dev", false, insecureHelp)
	err := fs.Parse(args)
	return o, *tokenFile, err
}

func cmdInstall(args []string) error {
	o, tokenFile, err := installFlags("install", args)
	if err != nil {
		return err
	}
	if o.Token, err = readToken(tokenFile, os.Stdin); err != nil {
		return err
	}
	return runner.Install(o)
}

func cmdUninstall(args []string) error {
	o, _, err := installFlags("uninstall", args)
	if err != nil {
		return err
	}
	return runner.Uninstall(o)
}
