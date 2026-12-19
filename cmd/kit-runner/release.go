package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/mrdon/kit/internal/sandbox/proto"
	"github.com/mrdon/kit/internal/sandbox/runner"
)

// cmdKeygen prints a new release key pair. The private half signs
// releases and belongs in a secret store; the public half is compiled
// into every runner.
func cmdKeygen([]string) error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return fmt.Errorf("generating key: %w", err)
	}
	fmt.Printf("KIT_RUNNER_SIGNING_KEY=%s\n", base64.StdEncoding.EncodeToString(priv))
	fmt.Printf("KIT_RUNNER_UPDATE_PUBKEY=%s\n", base64.StdEncoding.EncodeToString(pub))
	fmt.Fprintln(os.Stderr, "Keep the signing key secret. Build runners with the public key (see scripts/build-runner-dist.sh).")
	return nil
}

// cmdSign writes <binary>.sig: the detached signature the self-update
// check verifies. The key comes from $KIT_RUNNER_SIGNING_KEY so it never
// appears on a command line.
func cmdSign(args []string) error {
	fs := flag.NewFlagSet("release-sign", flag.ContinueOnError)
	version := fs.String("version", "", "release version, e.g. v0.1.0")
	arch := fs.String("arch", "", "amd64 or arm64")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || *version == "" || *arch == "" {
		return errors.New("usage: kit-runner release-sign --version v0.1.0 --arch amd64 <binary>")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(os.Getenv("KIT_RUNNER_SIGNING_KEY")))
	if err != nil || len(raw) != ed25519.PrivateKeySize {
		return errors.New("KIT_RUNNER_SIGNING_KEY is not set to a release signing key (see release-keygen)")
	}
	bin, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		return fmt.Errorf("reading binary: %w", err)
	}
	sig := runner.SignRelease(ed25519.PrivateKey(raw), *version, *arch, bin)
	if err := os.WriteFile(fs.Arg(0)+".sig", []byte(sig+"\n"), 0o644); err != nil {
		return fmt.Errorf("writing signature: %w", err)
	}
	return nil
}

// cmdVerify checks <binary>.sig against a public key, the way a runner's
// self-update will. The build script runs it so a release can never ship
// with a signature its own runners would refuse.
func cmdVerify(args []string) error {
	fs := flag.NewFlagSet("release-verify", flag.ContinueOnError)
	version := fs.String("version", "", "release version, e.g. v0.1.0")
	arch := fs.String("arch", "", "amd64 or arm64")
	pubkey := fs.String("pubkey", "", "base64 release public key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || *version == "" || *arch == "" {
		return errors.New("usage: kit-runner release-verify --version v0.1.0 --arch amd64 --pubkey <key> <binary>")
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(*pubkey))
	if err != nil || len(key) != ed25519.PublicKeySize {
		return errors.New("--pubkey is not a release public key")
	}
	bin, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		return fmt.Errorf("reading binary: %w", err)
	}
	sig, err := os.ReadFile(fs.Arg(0) + ".sig")
	if err != nil {
		return fmt.Errorf("reading signature: %w", err)
	}
	sum := sha256.Sum256(bin)
	return runner.VerifyRelease(key, proto.Manifest{
		Version: *version, Arch: *arch, SHA256: hex.EncodeToString(sum[:]), Signature: string(sig),
	}, bin)
}
