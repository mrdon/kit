package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/mrdon/kit/internal/sandbox/proto"
)

// CheckResult is what Check found.
type CheckResult struct {
	Bwrap  string // path used
	Limits bool   // systemd per-session limits work
	// LimitsNote explains why limits are off, when they are.
	LimitsNote string
}

const userNSHelp = `a bubblewrap sandbox could not be started on this machine.

Most likely unprivileged user namespaces are blocked. To fix:
  - Debian/Ubuntu: sudo apt install bubblewrap   (the packaged bwrap carries the AppArmor profile Ubuntu 24.04+ needs)
  - if it is installed and still fails on Ubuntu:
      sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0
  - on other kernels: sudo sysctl -w kernel.unprivileged_userns_clone=1
Then run "kit-runner check" again.`

// Check proves a sandbox can start here and that it is actually isolated:
// it runs a command under bubblewrap, and confirms the command saw no
// network device but loopback, no /home, and a read-only root. It uses the
// host root (no image is needed to test namespaces) and changes nothing.
func Check(bwrapPath string) (*CheckResult, error) {
	bw, err := newBwrapper(bwrapPath, LimitsOff)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "kit-runner-check-")
	if err != nil {
		return nil, fmt.Errorf("creating a scratch directory: %w", err)
	}
	defer func() { _ = wipe(dir) }()
	if err := os.MkdirAll(dir+"/tmp", 0o755); err != nil {
		return nil, fmt.Errorf("creating a scratch directory: %w", err)
	}
	script := `echo started; ` +
		`[ "$(grep -c : /proc/net/dev)" = 1 ] && echo net-ok; ` +
		`[ ! -e /home ] && echo home-ok; ` +
		`touch /kit-probe 2>/dev/null || echo ro-ok; ` +
		`echo x > /workspace/tmp/probe && echo ws-ok`
	ctx := context.Background()
	res, err := runSandboxed(ctx, bw.command("", proto.Limits{}, bw.args(RootHost, "", dir, script)), 30*time.Second, nil)
	if err != nil {
		return nil, fmt.Errorf("%w\n\n%s", err, userNSHelp)
	}
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "started") {
		return nil, fmt.Errorf("%s\n\nbwrap said: %s", userNSHelp, strings.TrimSpace(res.Stderr))
	}
	for _, want := range []string{"net-ok", "home-ok", "ro-ok", "ws-ok"} {
		if !strings.Contains(res.Stdout, want) {
			return nil, errors.New("the sandbox started but is not isolated as expected (failed check: " + want + ")")
		}
	}
	out := &CheckResult{Bwrap: bw.bwrap, Limits: true}
	if err := probeSystemd(); err != nil {
		out.Limits = false
		out.LimitsNote = err.Error()
	}
	return out, nil
}
