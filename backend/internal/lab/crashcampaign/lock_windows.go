//go:build windows

package crashcampaign

import "errors"

// The campaign is Linux/POSIX-only; refuse rather than run unlocked.
func lockFile(string) (func(), error) { return nil, errors.New("crashcampaign: unsupported platform") }
