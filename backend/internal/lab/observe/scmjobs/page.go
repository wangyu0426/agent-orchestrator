package scmjobs

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

const pageTokenVersion = "v1"

// pageBinding is what a token is tied to. A token from another repository,
// generation, operation or bound cannot continue this job.
func pageBinding(j Job) string {
	return strings.Join([]string{string(j.Operation), j.SourceGeneration, j.Repo.Provider, j.Repo.Host, j.Repo.Repo, j.UpdatedAfter.UTC().Format("2006-01-02T15:04:05.999999999Z"), strconv.Itoa(effectivePageSize(j))}, "\x00")
}

func effectivePageSize(j Job) int {
	if j.PageSize == 0 {
		return DefaultPageSize
	}
	return j.PageSize
}

func pageSum(binding string, offset int) string {
	sum := sha256.Sum256([]byte(pageTokenVersion + "\x00" + binding + "\x00" + strconv.Itoa(offset)))
	return hex.EncodeToString(sum[:12])
}

// encodePageToken returns the opaque token for the page starting at offset.
func encodePageToken(j Job, offset int) string {
	raw := fmt.Sprintf("%s.%d.%s", pageTokenVersion, offset, pageSum(pageBinding(j), offset))
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// decodePageToken returns the offset a token continues from, or
// ErrInvalidPageToken for anything that is not an exact token for this job.
func decodePageToken(j Job, token string) (int, error) {
	if token == "" {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return 0, ErrInvalidPageToken
	}
	parts := strings.Split(string(raw), ".")
	if len(parts) != 3 || parts[0] != pageTokenVersion {
		return 0, ErrInvalidPageToken
	}
	offset, err := strconv.Atoi(parts[1])
	if err != nil || offset <= 0 || strconv.Itoa(offset) != parts[1] {
		return 0, ErrInvalidPageToken
	}
	if parts[2] != pageSum(pageBinding(j), offset) {
		return 0, ErrInvalidPageToken
	}
	return offset, nil
}
