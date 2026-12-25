package config

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestOperatorTokenDigestReadsTheGatewayFileEveryTime(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv(OperatorCredentialFileEnv, "")
	path := filepath.Join(home, ".config", "ao-operator-gateway", "merge.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	// "enabled" is the merge kill switch, so it must not affect other owner routes.
	for _, token := range []string{"first-token", "rotated-token"} {
		want := sha256.Sum256([]byte(token))
		if err := os.WriteFile(path, []byte(`{"enabled":false,"tokenSha256":"`+hex.EncodeToString(want[:])+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := OperatorTokenDigest(); err != nil || got != want {
			t.Fatalf("digest for %s = %x, %v", token, got, err)
		}
	}
	for _, override := range []string{"~/.config/ao-operator-gateway/merge.json", path} {
		t.Setenv(OperatorCredentialFileEnv, override)
		if got, err := OperatorTokenDigest(); err != nil || got == ([32]byte{}) {
			t.Fatalf("override %q: digest = %x, %v", override, got, err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got, err := OperatorTokenDigest(); err == nil || got != ([32]byte{}) {
		t.Fatalf("missing file: digest = %x, %v, want a zero digest and an error", got, err)
	}
}

func TestOperatorTokenDigestRefusesUnsafeOrInvalidFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "merge.json")
	t.Setenv(OperatorCredentialFileEnv, path)
	valid := strings.Repeat("ab", 32)
	for name, content := range map[string]string{
		"empty":      ``,
		"not JSON":   `secret-content`,
		"no hash":    `{"enabled":true}`,
		"null hash":  `{"tokenSha256":null}`,
		"short hash": `{"tokenSha256":"abcd"}`,
		"upper case": `{"tokenSha256":"` + strings.ToUpper(valid) + `"}`,
		"not hex":    `{"tokenSha256":"` + strings.Repeat("zz", 32) + `"}`,
		"other key":  `{"TokenSha256":"` + valid + `"}`,
		"too large":  `{"tokenSha256":"` + valid + `"}` + strings.Repeat(" ", maxOperatorCredentialBytes),
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := OperatorTokenDigest()
		if err == nil || got != ([32]byte{}) {
			t.Errorf("%s: digest = %x, %v, want refusal", name, got, err)
		} else if strings.Contains(err.Error(), "secret-content") {
			t.Errorf("%s: error contains file contents", name)
		}
	}
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.WriteFile(path, []byte(`{"tokenSha256":"`+valid+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o620); err != nil {
		t.Fatal(err)
	}
	if _, err := OperatorTokenDigest(); err == nil {
		t.Error("accepted a credential file that other users can write")
	}
}
