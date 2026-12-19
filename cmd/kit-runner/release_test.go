package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The release tooling end to end, as scripts/build-runner-dist.sh uses
// it: sign with the private key from the environment, verify with the
// public key, and refuse anything that was signed as something else.
func TestReleaseSignAndVerify(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub)
	bin := filepath.Join(t.TempDir(), "kit-runner-linux-amd64")
	if err := os.WriteFile(bin, []byte("a runner binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("KIT_RUNNER_SIGNING_KEY", "")
	if err := cmdSign([]string{"--version", "v1.0.0", "--arch", "amd64", bin}); err == nil {
		t.Fatal("signed with no key")
	}
	if _, err := os.Stat(bin + ".sig"); err == nil {
		t.Fatal("a signature file was written with no key")
	}

	t.Setenv("KIT_RUNNER_SIGNING_KEY", base64.StdEncoding.EncodeToString(priv))
	if err := cmdSign([]string{"--version", "v1.0.0", "--arch", "amd64", bin}); err != nil {
		t.Fatalf("sign: %v", err)
	}
	verify := func(version, arch, key string) error {
		return cmdVerify([]string{"--version", version, "--arch", arch, "--pubkey", key, bin})
	}
	if err := verify("v1.0.0", "amd64", pubB64); err != nil {
		t.Fatalf("verify: %v", err)
	}
	otherPub, _, _ := ed25519.GenerateKey(rand.Reader)
	for name, err := range map[string]error{
		"another version": verify("v1.0.1", "amd64", pubB64),
		"another arch":    verify("v1.0.0", "arm64", pubB64),
		"another key":     verify("v1.0.0", "amd64", base64.StdEncoding.EncodeToString(otherPub)),
		"no key":          verify("v1.0.0", "amd64", ""),
	} {
		if err == nil {
			t.Errorf("%s: the signature verified", name)
		}
	}
	if err := os.WriteFile(bin, []byte("a different binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := verify("v1.0.0", "amd64", pubB64); err == nil {
		t.Error("a changed binary still verifies")
	}
}

// go.mod's `go` line is the one place the Go version is written. The
// Docker stage that builds the runner must be that exact version (it
// builds with GOTOOLCHAIN=local, so a mismatch is a failed or
// irreproducible deploy), and nothing else may pin its own.
func TestGoVersionHasOneSource(t *testing.T) {
	read := func(path string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("..", "..", path))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	m := regexp.MustCompile(`(?m)^go (\d+\.\d+\.\d+)$`).FindStringSubmatch(read("go.mod"))
	if m == nil {
		t.Fatal("go.mod has no exact `go MAJOR.MINOR.PATCH` line")
	}
	want := m[1]

	docker := read("Dockerfile")
	arg := regexp.MustCompile(`(?m)^ARG RUNNER_GO_VERSION=(\S+)$`).FindStringSubmatch(docker)
	if arg == nil || arg[1] != want {
		t.Errorf("Dockerfile: ARG RUNNER_GO_VERSION=%v, but go.mod says go %s; change the Dockerfile to match", arg, want)
	}
	if !strings.Contains(docker, "FROM golang:${RUNNER_GO_VERSION}-alpine AS runner") || !strings.Contains(docker, "ENV GOTOOLCHAIN=local") {
		t.Error("Dockerfile: the runner stage must build on golang:${RUNNER_GO_VERSION} with GOTOOLCHAIN=local, so no toolchain is downloaded")
	}
	if !strings.Contains(docker, "COPY --from=runner /runner-dist /usr/local/share/kit-runner") {
		t.Error("Dockerfile: the image must carry the runner binaries")
	}

	script := read("scripts/build-runner-dist.sh")
	if regexp.MustCompile(`go1\.\d+`).MatchString(script) || !strings.Contains(script, "GOTOOLCHAIN=local") {
		t.Error("scripts/build-runner-dist.sh must take the Go version from go.mod and never download a toolchain")
	}
	workflow := read(".github/workflows/runner-release.yml")
	if !strings.Contains(workflow, "go-version-file: go.mod") || regexp.MustCompile(`go-version: `).MatchString(workflow) {
		t.Error("runner-release.yml must take the Go version from go.mod (go-version-file)")
	}
}

// The registration token never has to be a command line argument.
func TestReadToken(t *testing.T) {
	t.Setenv("KIT_RUNNER_TOKEN", "kitreg_fromenv")
	if got, err := readToken("", strings.NewReader("ignored")); err != nil || got != "kitreg_fromenv" {
		t.Fatalf("env: %q, %v", got, err)
	}
	if got, err := readToken("-", strings.NewReader("  kitreg_fromstdin\n")); err != nil || got != "kitreg_fromstdin" {
		t.Fatalf("stdin: %q, %v", got, err)
	}
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("kitreg_fromfile\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := readToken(file, nil); err != nil || got != "kitreg_fromfile" {
		t.Fatalf("file: %q, %v", got, err)
	}
	if _, err := readToken(filepath.Join(t.TempDir(), "missing"), nil); err == nil {
		t.Fatal("a missing token file was not an error")
	}
	// There is no --token flag to put it on a command line with.
	for _, name := range []string{"install", "register"} {
		if _, _, err := installFlags(name, []string{"--token", "kitreg_x"}); err == nil {
			t.Errorf("%s accepts --token", name)
		}
	}
}
