package usage

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	usagesvc "github.com/aoagents/agent-orchestrator/backend/internal/service/usage"
)

type codexEfficiencyStore interface {
	GetCodexEfficiencyCursor(ctx context.Context, key string) (string, error)
	GetCodexEfficiencyWatermark(ctx context.Context, nativeID string) (string, error)
	ApplyCodexEfficiencyChunk(ctx context.Context, key, cursor, nativeID, watermark string, events []domain.CodexEfficiencyEvent, snapshots []domain.CodexQuotaSnapshot) error
	ListAgentAccounts(ctx context.Context) ([]domain.AgentAccount, error)
}

// CodexEfficiencyCollector tails the host's explicitly enabled rollout homes.
// It never opens the home itself or reads a provider credential.
type CodexEfficiencyCollector struct {
	store codexEfficiencyStore
	homes []string
}

// NewCodexEfficiencyCollector constructs a host rollout collector for the configured homes.
func NewCodexEfficiencyCollector(store codexEfficiencyStore, homes []string) *CodexEfficiencyCollector {
	return &CodexEfficiencyCollector{store: store, homes: homes}
}

var codexEfficiencyFilename = regexp.MustCompile(
	`^rollout-(?:[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}-[0-9]{2}-[0-9]{2}-)?([[:xdigit:]]{8}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{12})(?:_[[:xdigit:]-]+)?\.jsonl$`,
)

type codexEfficiencyFile struct {
	root     *os.Root
	name, id string
}

// Poll scans each unique rollout root and advances each native thread in
// filename order. A resume segment cannot overtake an older unfinished segment
// just because it is in a different directory.
func (c *CodexEfficiencyCollector) Poll(ctx context.Context) error {
	accounts, err := c.store.ListAgentAccounts(ctx)
	homes := append([]string(nil), c.homes...)
	for _, account := range accounts {
		if account.Provider == domain.AgentAccountProviderCodex {
			homes = append(homes, account.Home)
		}
	}
	seen := map[string]bool{}
	var files []codexEfficiencyFile
	var roots []*os.Root
	defer func() {
		for _, root := range roots {
			_ = root.Close()
		}
	}()
	failures := 0
	for _, home := range homes {
		if !filepath.IsAbs(home) {
			continue
		}
		for _, dir := range []string{"sessions", "archived_sessions"} {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Managed account homes intentionally share the device rollout
			// directories via symlinks. Resolve the configured root once,
			// then confine every file open to the resulting directory.
			resolved, resolveErr := filepath.EvalSymlinks(filepath.Join(home, dir))
			if errors.Is(resolveErr, fs.ErrNotExist) || seen[resolved] {
				continue
			}
			if resolveErr != nil {
				failures++
				continue
			}
			seen[resolved] = true
			root, rootErr := os.OpenRoot(resolved)
			if rootErr != nil {
				failures++
				continue
			}
			roots = append(roots, root)
			var walkFailures int
			files, walkFailures = findCodexEfficiencyFiles(ctx, root, files)
			failures += walkFailures
		}
	}
	slices.SortStableFunc(files, func(a, b codexEfficiencyFile) int {
		return cmp.Or(cmp.Compare(a.id, b.id), cmp.Compare(path.Base(a.name), path.Base(b.name)))
	})
	blocked := map[string]bool{}
	for _, file := range files {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if blocked[file.id] {
			continue
		}
		more, fileErr := c.pollFile(ctx, file.root, file.name, file.id)
		if fileErr != nil {
			failures++
		}
		blocked[file.id] = more || fileErr != nil
	}
	if failures > 0 || err != nil {
		return fmt.Errorf("could not read %d rollout paths (account inventory unavailable: %t)", failures, err != nil)
	}
	return ctx.Err()
}

func findCodexEfficiencyFiles(ctx context.Context, root *os.Root, files []codexEfficiencyFile) ([]codexEfficiencyFile, int) {
	failures := 0
	_ = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case walkErr != nil:
			failures++
		case entry.Type().IsRegular():
			if match := codexEfficiencyFilename.FindStringSubmatch(path.Base(name)); match != nil {
				files = append(files, codexEfficiencyFile{root: root, name: name, id: strings.ToLower(match[1])})
			}
		}
		return nil
	})
	return files, failures
}

func (c *CodexEfficiencyCollector) pollFile(ctx context.Context, root *os.Root, name, nativeID string) (bool, error) {
	file, err := root.Open(name)
	if err != nil {
		return false, err
	}
	defer func() { _ = file.Close() }()
	stat, err := file.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		return false, err
	}
	identity, err := usagesvc.SourceIdentityFromFile(file)
	if err != nil {
		return false, err
	}
	key := stableSourceEventKey("codex-efficiency-file", identity, nativeID)
	raw, err := c.store.GetCodexEfficiencyCursor(ctx, key)
	if err != nil {
		return false, err
	}
	var state codexEfficiencyCursor
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &state); err != nil {
			return false, err
		}
	}

	reset := state.NativeID != nativeID || state.Offset > stat.Size() ||
		(state.Offset > 0 && state.Anchor != codexEfficiencyAnchor(file, state.Offset))
	var truncated bool
	if reset {
		truncated = state.Offset > 0
		state = codexEfficiencyCursor{NativeID: nativeID}
		// Verify that the on-disk header agrees with the native ID in the
		// filename before processing any usage from the file.
		line, readErr := bufio.NewReaderSize(file, defaultRecordBytes+1).ReadSlice('\n')
		if errors.Is(readErr, io.EOF) || errors.Is(readErr, bufio.ErrBufferFull) {
			return false, nil
		}
		if readErr != nil {
			return false, readErr
		}
		var envelope codexEnvelope
		var meta struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(line, &envelope) != nil || envelope.Type != "session_meta" ||
			json.Unmarshal(envelope.Payload, &meta) != nil || !strings.EqualFold(meta.ID, nativeID) {
			return false, nil
		}
		state.At = parseUsageTimestamp(envelope.Timestamp)
	}
	if state.Offset == stat.Size() {
		return false, nil
	}
	chunk, err := readJSONLChunkFromSnapshot(ctx, file, stat.Size(), state.Offset, 2*defaultRecordBytes, defaultRecordBytes, state.Discarding)
	if err != nil {
		return false, err
	}
	// A partial trailing record can leave unread bytes at the snapshot's EOF.
	more := chunk.nextOffset < chunk.fileSize
	if chunk.nextOffset == state.Offset {
		return more, nil
	}
	watermark, err := c.store.GetCodexEfficiencyWatermark(ctx, nativeID)
	if err != nil {
		return false, err
	}
	if watermark != "" {
		if err := json.Unmarshal([]byte(watermark), &state.Usage); err != nil {
			return false, err
		}
	}
	var batch codexEfficiencyBatch
	for _, record := range chunk.records {
		parseCodexEfficiencyRecord(&state, record, &batch)
	}
	if truncated || chunk.anomalies > 0 {
		batch.gap(&state, strconv.FormatInt(chunk.nextOffset, 10))
	}
	advance := chunk.nextOffset - state.Offset
	tailSize := min(advance, codexEfficiencyAnchorBytes)
	tail := make([]byte, tailSize)
	_, readErr := file.ReadAt(tail, chunk.nextOffset-tailSize)
	if readErr != nil || !bytes.Equal(tail, chunk.data[advance-tailSize:advance]) ||
		state.Offset > 0 && state.Anchor != codexEfficiencyAnchor(file, state.Offset) {
		return false, io.ErrUnexpectedEOF
	}
	state.Offset, state.Discarding = chunk.nextOffset, chunk.discardingOversizedRecord
	state.Anchor = codexEfficiencyAnchor(file, state.Offset)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if state.Anchor == "" {
		return false, io.ErrUnexpectedEOF
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return false, err
	}
	encodedWatermark, err := json.Marshal(state.Usage)
	if err != nil {
		return false, err
	}
	return more, c.store.ApplyCodexEfficiencyChunk(ctx, key, string(encoded), nativeID, string(encodedWatermark), batch.events, batch.snapshots)
}

const codexEfficiencyAnchorBytes = 256

func codexEfficiencyAnchor(file *os.File, offset int64) string {
	start := max(offset-codexEfficiencyAnchorBytes, 0)
	sample := make([]byte, offset-start)
	if _, err := file.ReadAt(sample, start); err != nil {
		return ""
	}
	if len(sample) == 0 {
		return ""
	}
	return stableSourceEventKey("codex-efficiency-anchor", string(sample))
}
