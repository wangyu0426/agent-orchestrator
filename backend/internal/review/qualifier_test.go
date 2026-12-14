package review

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

func TestVerifyPinnedSpanRejectsOversizedSourceFile(t *testing.T) {
	root := t.TempDir()
	content := make([]byte, maxQualificationSourceFileBytes+1)
	if err := os.WriteFile(filepath.Join(root, "large.go"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	ref := reviewcontract.EvidenceReference{
		ID: "large", Kind: reviewcontract.EvidenceSourceSpan, HeadSHA: strings.Repeat("a", 40),
		Path: "large.go", BlobSHA: strings.Repeat("b", 40), StartLine: 1, EndLine: 1,
		ContentSHA256: reviewcontract.TextDigest(string(content)),
	}
	if verifyPinnedSpan(root, ref.HeadSHA, ref) {
		t.Fatal("oversized source file was read and qualified")
	}
}
