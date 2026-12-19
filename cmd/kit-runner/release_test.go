package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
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
