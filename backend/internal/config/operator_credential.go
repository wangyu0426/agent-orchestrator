package config

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// OperatorTokenEnv holds the operator gateway token in the owner's shell. Only
// the CLI reads it. The daemon removes it before launching workers.
const OperatorTokenEnv = "AO_OPERATOR_TOKEN" // #nosec G101 -- this names an environment variable; it is not a credential value.

// OperatorCredentialFileEnv overrides the gateway's credential file. The gateway
// reads the same variable, so both processes can share one override.
const OperatorCredentialFileEnv = "AO_GATEWAY_MERGE_CONFIG" // #nosec G101 -- this names an environment variable; it is not a credential value.

const maxOperatorCredentialBytes = 64 << 10

var errOperatorCredential = errors.New("the operator gateway credential file is missing, unsafe or invalid")

// OperatorTokenDigest reads the SHA-256 of the operator gateway token from the
// gateway's own merge.json. The daemon reads that file instead of keeping a
// second copy, so there is one token to rotate. Callers read it per request.
//
// "enabled" in that file is the gateway's merge kill switch and is ignored here,
// as it is by the gateway's other write routes. A file that other users can
// write is refused. Errors never carry file contents.
func OperatorTokenDigest() ([32]byte, error) {
	var digest [32]byte
	path, err := operatorCredentialPath()
	if err != nil {
		return digest, errOperatorCredential
	}
	f, err := os.Open(path) // #nosec G304 -- operator-configured gateway credential file.
	if err != nil {
		return digest, errOperatorCredential
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0o022 != 0) {
		return digest, errOperatorCredential
	}
	data, err := io.ReadAll(io.LimitReader(f, maxOperatorCredentialBytes+1))
	if err != nil || len(data) > maxOperatorCredentialBytes {
		return digest, errOperatorCredential
	}
	// A map keeps key matching exact, as in the gateway; struct decoding would
	// also accept other letter cases.
	var fields map[string]json.RawMessage
	var encoded string
	if json.Unmarshal(data, &fields) != nil || json.Unmarshal(fields["tokenSha256"], &encoded) != nil {
		return digest, errOperatorCredential
	}
	if len(encoded) != hex.EncodedLen(len(digest)) || strings.ToLower(encoded) != encoded {
		return digest, errOperatorCredential
	}
	if _, err := hex.Decode(digest[:], []byte(encoded)); err != nil {
		return [32]byte{}, errOperatorCredential
	}
	return digest, nil
}

func operatorCredentialPath() (string, error) {
	path := os.Getenv(OperatorCredentialFileEnv)
	if path != "" && !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if path != "" {
		return filepath.Join(home, path[2:]), nil
	}
	return filepath.Join(home, ".config", "ao-operator-gateway", "merge.json"), nil
}
