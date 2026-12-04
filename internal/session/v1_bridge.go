package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const v1BranchType = "v1.branch"

// RootKind describes where a root's writable history belongs.
type RootKind uint8

const (
	LegacyV1 RootKind = iota + 1
	BranchedV2
	NativeV2
)

// RootResolution identifies a legacy root, a published branch, or a native tree.
type RootResolution struct {
	Kind   RootKind
	TreeID string
	Anchor *V1Anchor
}

// ResolveRoot locates a root without creating a v2 tree.
func (h *History) ResolveRoot(ctx context.Context, id string) (RootResolution, error) {
	return h.root(ctx, id, false)
}

// ResumeRoot claims or reopens a root tree for subsequent appends.
func (h *History) ResumeRoot(ctx context.Context, id string) (RootResolution, error) {
	return h.root(ctx, id, true)
}

func v1TreeID(id string) string {
	if treeIDPattern.MatchString(id) {
		return id
	}
	return sessionKey(id)[:32]
}

func (h *History) root(ctx context.Context, id string, resume bool) (RootResolution, error) {
	if err := validateV1ID(id); err != nil {
		return RootResolution{}, err
	}
	treeID := v1TreeID(id)
	result, err := h.treeRoot(ctx, id, treeID)
	if err != nil {
		return RootResolution{}, err
	}
	switch result.Kind {
	case NativeV2:
		return result, nil
	case BranchedV2:
		if resume {
			return h.resumeV1Branch(ctx, result)
		}
		return result, nil
	default:
		return h.captureV1Root(ctx, id, treeID, resume)
	}
}

// treeRoot's zero result denotes an absent candidate tree.
func (h *History) treeRoot(ctx context.Context, id, treeID string) (RootResolution, error) {
	replay, err := h.trees.OpenReplay(ctx, treeID, 0)
	if err != nil {
		if cause := ioContextErr(ctx); cause != nil {
			return RootResolution{}, cause
		}
		if errors.Is(err, fs.ErrNotExist) {
			return RootResolution{}, nil
		}
		return RootResolution{}, err
	}
	defer replay.Close()
	page, err := replay.Next(ctx, 1)
	if err != nil {
		return RootResolution{}, err
	}
	if len(page) != 1 || page[0].Seq != 1 {
		return RootResolution{}, treeCorrupt(treeID, 0, errors.New("missing first tree event"))
	}
	first := page[0]
	if first.Type == v1BranchType {
		anchor, err := decodeV1Branch(treeID, first.Payload)
		if err != nil {
			return RootResolution{}, treeCorrupt(treeID, 0, err)
		}
		if anchor.V1SessionID != id {
			if id != treeID {
				return RootResolution{}, fmt.Errorf("%w: tree %q belongs to v1 session %q, requested %q", ErrTreeSeqConflict, treeID, anchor.V1SessionID, id)
			}
			exists, err := h.hasV1(id)
			if err != nil {
				return RootResolution{}, err
			}
			if exists {
				return RootResolution{}, fmt.Errorf("%w: v1 session %q is also the tree ID for v1 session %q", ErrTreeSeqConflict, id, anchor.V1SessionID)
			}
		}
		return RootResolution{Kind: BranchedV2, TreeID: treeID, Anchor: &anchor}, nil
	}

	exists, err := h.hasV1(id)
	if err != nil {
		return RootResolution{}, err
	}
	if exists {
		return RootResolution{}, fmt.Errorf("%w: native tree %q occupies the candidate for v1 session %q", ErrTreeSeqConflict, treeID, id)
	}
	if id != treeID {
		return RootResolution{}, missingV1(id)
	}
	return RootResolution{Kind: NativeV2, TreeID: treeID}, nil
}

func (h *History) captureV1Root(ctx context.Context, id, treeID string, publish bool) (result RootResolution, err error) {
	captured := false
	// Run after the legacy log and turn lock have been released.
	defer func() {
		if err != nil && !captured {
			result, err = h.recheckV1RootAfterCaptureError(ctx, id, treeID, publish, err)
		}
	}()

	exists, err := h.hasV1(id)
	if err != nil {
		return RootResolution{}, err
	}
	if !exists {
		return RootResolution{}, missingV1(id)
	}
	dir := h.v1Dir(id)
	if h.sources == nil {
		if h.beforeCaptureLock != nil {
			h.beforeCaptureLock()
		}
		lock, err := lockV1Turn(ctx, dir, id)
		if err != nil {
			return RootResolution{}, err
		}
		defer unlockFile(lock)
	}
	log, err := h.openV1(ctx, dir, id, false)
	if err != nil {
		return RootResolution{}, err
	}
	defer log.closeV1()
	cache, cacheErr := h.v1Cache(dir, id)
	anchor, err := log.captureV1Anchor(ctx, cache, cacheErr)
	if err != nil {
		return RootResolution{}, err
	}
	if anchor.ParentID != "" {
		return RootResolution{}, fmt.Errorf("session %q is a child of %q", id, anchor.ParentID)
	}
	if h.sources == nil {
		if err := log.measureCommitted(ctx); err != nil {
			return RootResolution{}, log.corrupt(anchor.End, err)
		}
		if log.size != anchor.End || log.end != anchor.End {
			return RootResolution{}, log.corrupt(anchor.End, errors.New("v1 log end changed during capture"))
		}
	}
	if err := ioContextErr(ctx); err != nil {
		return RootResolution{}, err
	}
	captured = true
	if !publish {
		// The shared turn lock still excludes v1 writers. Check whether a
		// branch was published before we captured this prefix.
		located, err := h.treeRoot(ctx, id, treeID)
		if err != nil || located.Kind != 0 {
			return located, err
		}
		return RootResolution{Kind: LegacyV1, Anchor: &anchor}, nil
	}
	return h.publishV1Root(ctx, id, treeID, anchor)
}

func (h *History) recheckV1RootAfterCaptureError(ctx context.Context, id, treeID string, publish bool, captureErr error) (RootResolution, error) {
	if cause := ioContextErr(ctx); cause != nil {
		return RootResolution{}, cause
	}
	result, treeErr := h.treeRoot(ctx, id, treeID)
	if cause := ioContextErr(ctx); cause != nil {
		return RootResolution{}, cause
	}
	if treeErr != nil {
		return RootResolution{}, treeErr
	}
	if result.Kind == 0 {
		return RootResolution{}, captureErr
	}
	if publish && result.Kind == BranchedV2 {
		return h.resumeV1Branch(ctx, result)
	}
	return result, nil
}

func lockV1Turn(ctx context.Context, dir, id string) (*os.File, error) {
	if err := ioContextErr(ctx); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, lockName)
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("session %q: %w", id, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("session %q: %s is not a regular file", id, lockName)
	}
	file, err := openRead(path)
	if err != nil {
		return nil, fmt.Errorf("session %q: %w", id, err)
	}
	if err := tryFileLock(file, false); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("session %q: %w", id, err)
	}
	return file, nil
}

func (h *History) v1Cache(dir, id string) (metadata, error) {
	if h.sources != nil {
		raw := h.sources[id].Meta
		if raw == nil {
			return metadata{}, fs.ErrNotExist
		}
		return decodeV1Cache(raw)
	}
	file, err := openRead(filepath.Join(dir, metaName))
	if err != nil {
		return metadata{}, err
	}
	defer file.Close()
	raw, err := io.ReadAll(file)
	if err != nil {
		return metadata{}, err
	}
	return decodeV1Cache(raw)
}

func decodeV1Cache(raw []byte) (metadata, error) {
	if err := validateJSON(raw); err != nil {
		return metadata{}, err
	}
	var m metadata
	var crc string
	if err := decodeTreeObject(raw, map[string]any{
		"v": v1BranchField(&m.Version), "session_id": v1BranchField(&m.ID),
		"parent_id": v1BranchField(&m.ParentID), "kind": v1BranchField(&m.Kind),
		"title": v1BranchField(&m.Title), "workspace": v1BranchField(&m.Workspace),
		"mode": v1BranchField(&m.Mode), "model": v1BranchField(&m.Model),
		"created_at": v1BranchField(&m.CreatedAt), "updated_at": v1BranchField(&m.UpdatedAt),
		"summary_through": v1BranchField(&m.SummaryThrough), "has_summary": v1BranchField(&m.HasSummary),
		"last_message_id": v1BranchField(&m.LastMessageID), "covered_offset": v1BranchField(&m.CoveredOffset),
		"boundary_crc": v1BranchField(&m.BoundaryCRC), "summary_offset": v1BranchField(&m.SummaryOffset),
		"summary_through_offset": v1BranchField(&m.SummaryThroughOffset), "meta_crc": v1BranchField(&crc),
	}); err != nil {
		return metadata{}, err
	}
	if m.Version != formatVersion {
		return metadata{}, fmt.Errorf("meta.json format version %d, want %d", m.Version, formatVersion)
	}
	if crc != m.checksum() {
		return metadata{}, errors.New("meta.json CRC32C mismatch")
	}
	return m, nil
}

func (l *sessionLog) captureV1Anchor(ctx context.Context, cache metadata, cacheErr error) (V1Anchor, error) {
	digest := sha256.New()
	cacheMatches := errors.Is(cacheErr, fs.ErrNotExist)
	state, err := l.replayV1(ctx, l.end, func(_ logEvent, state *metadata, line []byte) {
		_, _ = digest.Write(line)
		if state.CoveredOffset == cache.CoveredOffset {
			cacheMatches = *state == cache
		}
	})
	if err != nil {
		return V1Anchor{}, err
	}
	if l.size != l.end {
		return V1Anchor{}, l.corrupt(l.end, errors.New("unterminated event at end of log"))
	}
	if cacheErr != nil && !errors.Is(cacheErr, fs.ErrNotExist) {
		return V1Anchor{}, l.corrupt(0, fmt.Errorf("read meta.json: %w", cacheErr))
	}
	if !cacheMatches {
		return V1Anchor{}, l.corrupt(cache.CoveredOffset, errors.New("meta.json does not match the log at its covered offset"))
	}
	return v1Anchor(state, hex.EncodeToString(digest.Sum(nil))), nil
}

func (h *History) publishV1Root(ctx context.Context, id, treeID string, anchor V1Anchor) (RootResolution, error) {
	payload, err := json.Marshal(anchor)
	if err != nil {
		return RootResolution{}, err
	}
	_, err = h.trees.Append(ctx, treeID, 0, v1BranchType, payload)
	if err == nil {
		return RootResolution{Kind: BranchedV2, TreeID: treeID, Anchor: &anchor}, nil
	}
	if h.afterV1Append != nil {
		h.afterV1Append(err)
	}
	if errors.Is(err, ErrTreeCommitUnknown) {
		return RootResolution{}, err
	}
	if !errors.Is(err, ErrTreeSeqConflict) {
		return RootResolution{}, err
	}
	if cause := ioContextErr(ctx); cause != nil {
		return RootResolution{}, cause
	}
	winner, replayErr := h.treeRoot(ctx, id, treeID)
	if cause := ioContextErr(ctx); cause != nil {
		return RootResolution{}, cause
	}
	if replayErr != nil {
		return RootResolution{}, replayErr
	}
	if winner.Kind != BranchedV2 {
		return RootResolution{}, err
	}
	return h.resumeV1Branch(ctx, winner)
}

func (h *History) resumeV1Branch(ctx context.Context, result RootResolution) (RootResolution, error) {
	id := result.Anchor.V1SessionID
	log, err := h.openV1(ctx, h.v1Dir(id), id, true)
	if err != nil {
		return RootResolution{}, err
	}
	defer log.closeV1()
	if _, err := log.readV1(ctx, result.Anchor, nil); err != nil {
		return RootResolution{}, err
	}
	if err := ioContextErr(ctx); err != nil {
		return RootResolution{}, err
	}
	if h.sources == nil {
		syncTrees := h.syncTrees
		if syncTrees == nil {
			syncTrees = h.trees.syncDirectory
		}
		if err := syncTrees(h.trees.dir); err != nil {
			return RootResolution{}, fmt.Errorf("%w: sync trees for v1 branch %q: %w", ErrTreeCommitUnknown, result.TreeID, err)
		}
	}
	return result, nil
}

func decodeV1Branch(treeID string, raw json.RawMessage) (V1Anchor, error) {
	var a V1Anchor
	if err := decodeTreeObject(raw, map[string]any{
		"v1_session_id": v1BranchField(&a.V1SessionID), "parent_id": v1BranchField(&a.ParentID),
		"kind": v1BranchField(&a.Kind), "workspace": v1BranchField(&a.Workspace), "mode": v1BranchField(&a.Mode),
		"model": v1BranchField(&a.Model), "title": v1BranchField(&a.Title), "created_at": v1BranchField(&a.CreatedAt),
		"updated_at": v1BranchField(&a.UpdatedAt), "last_message_id": v1BranchField(&a.LastMessageID),
		"end": v1BranchField(&a.End), "prefix_sha256": v1BranchField(&a.PrefixSHA256),
	}); err != nil {
		return V1Anchor{}, fmt.Errorf("%s payload: %w", v1BranchType, err)
	}
	if err := validateV1ID(a.V1SessionID); err != nil || a.ParentID != "" || v1TreeID(a.V1SessionID) != treeID {
		return V1Anchor{}, errors.New("invalid v1 branch root identity or tree ID")
	}
	if a.Kind == "" || a.Workspace == "" || !validMode(a.Mode) || !validTime(a.CreatedAt) || !validTime(a.UpdatedAt) || a.LastMessageID < 0 || a.End <= 0 {
		return V1Anchor{}, errors.New("invalid v1 branch metadata")
	}
	if len(a.PrefixSHA256) != sha256.Size*2 || strings.ToLower(a.PrefixSHA256) != a.PrefixSHA256 {
		return V1Anchor{}, errors.New("invalid v1 branch SHA-256")
	}
	if _, err := hex.DecodeString(a.PrefixSHA256); err != nil {
		return V1Anchor{}, errors.New("invalid v1 branch SHA-256")
	}
	return a, nil
}

// json.Unmarshal accepts null for scalars. Cache and branch fields require
// scalar values even when their zero values are valid.
type v1BranchValue[T any] struct{ target *T }

func v1BranchField[T any](target *T) *v1BranchValue[T] { return &v1BranchValue[T]{target} }

func (v *v1BranchValue[T]) UnmarshalJSON(raw []byte) error {
	if string(raw) == "null" {
		return errors.New("expected non-null field")
	}
	return json.Unmarshal(raw, v.target)
}
