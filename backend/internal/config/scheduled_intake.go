package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ScheduledIntakeOwnerTokenEnv is the legacy operator capability override.
const ScheduledIntakeOwnerTokenEnv = "AO_SCHEDULED_INTAKE_OWNER_TOKEN"

const scheduledIntakeOwnerTokenFile = "scheduled-intake-owner-token"

// ScheduledIntakeOwnerToken resolves the opt-in local capability. The
// environment override preserves existing operator and daemon configuration.
func ScheduledIntakeOwnerToken(dataDir string) (string, error) {
	token := strings.TrimSpace(os.Getenv(ScheduledIntakeOwnerTokenEnv))
	if token == "" {
		var err error
		token, err = readScheduledIntakeOwnerToken(dataDir)
		if err != nil || token == "" {
			return token, err
		}
	}
	if len(token) < 32 || len(token) > 4096 || strings.ContainsFunc(token, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return "", errors.New("scheduled intake owner capability must contain 32 to 4096 printable ASCII characters without whitespace")
	}
	return token, nil
}

func readScheduledIntakeOwnerToken(dataDir string) (string, error) {
	path := filepath.Join(dataDir, scheduledIntakeOwnerTokenFile)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect scheduled intake owner credential file: %w", err)
	}
	if runtime.GOOS == "windows" {
		return "", errors.New("use AO_SCHEDULED_INTAKE_OWNER_TOKEN on Windows, where Unix file permissions cannot be verified")
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return "", errors.New("scheduled intake owner credential file must be a regular owner-only file (mode 0600)")
	}
	f, err := os.Open(path) // #nosec G304 -- fixed filename under the local daemon data directory.
	if err != nil {
		return "", fmt.Errorf("open scheduled intake owner credential file: %w", err)
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Mode().Perm()&0o077 != 0 {
		return "", errors.New("could not verify the opened scheduled intake owner credential file")
	}
	const maxFileSize = 4097 // allow one trailing newline
	data, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil || len(data) > maxFileSize {
		return "", errors.New("could not read the scheduled intake owner credential file")
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", errors.New("scheduled intake owner credential file is empty")
	}
	return token, nil
}
