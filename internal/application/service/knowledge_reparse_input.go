package service

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
)

type (
	reparseInputKey      struct{}
	verifiedReparseInput struct {
		tenant                                                uint64
		kb, knowledge, cleanup, owner, path, name, kind, hash string
		objectType, channel, storedKind                       string
		size                                                  int64
		content                                               []byte
	}
)

// captureReparseInput reads ONLY the descriptor whose source binding has just
// been verified. Its digest is checked again over the captured bytes, so an
// in-place mutation between the streaming check and this read cannot slip in.
// The private snapshot is local to this single admitted consumer, never a task
// payload or an authority to access another file.
func (s *knowledgeService) captureReparseInput(
	ctx context.Context,
	k *types.Knowledge,
	payload types.DocumentProcessPayload,
	proof string,
	file io.ReadSeeker,
) (context.Context, error) {
	id, owner, claimed := types.ReparseDocumentClaim(ctx)
	if k == nil || file == nil || !claimed || id != payload.ReparseCleanupID || payload.TenantID != k.TenantID ||
		payload.KnowledgeID != k.ID || payload.KnowledgeBaseID != k.KnowledgeBaseID ||
		payload.FilePath != k.FilePath || payload.FileName != k.FileName || payload.URL != "" ||
		payload.FileURL != "" || k.FileSize <= 0 {
		return ctx, types.ErrReparseCleanupReview
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return ctx, err
	}
	content, err := io.ReadAll(io.LimitReader(reparseContextReader{ctx, file}, k.FileSize+1))
	if err != nil {
		return ctx, err
	}
	if err := ctx.Err(); err != nil {
		return ctx, err
	}
	if int64(len(content)) != k.FileSize {
		return ctx, types.ErrReparseCleanupReview
	}
	full := sha256.Sum256(content)
	old := md5.Sum(content)
	want := hex.EncodeToString(old[:])
	if len(k.FileHash) == 64 {
		want = hex.EncodeToString(full[:])
	} else if len(k.FileHash) != 32 {
		return ctx, types.ErrReparseCleanupReview
	}
	if !strings.EqualFold(want, k.FileHash) {
		return ctx, types.ErrReparseCleanupReview
	}
	bound, _ := json.Marshal([]any{
		k.TenantID, k.KnowledgeBaseID, k.ID, k.FilePath, k.FileHash, k.FileSize,
		hex.EncodeToString(full[:]),
	})
	digest := sha256.Sum256(bound)
	if proof == "" || hex.EncodeToString(digest[:]) != proof || proof != types.ReparseOriginalProof(ctx, k.ID) {
		return ctx, types.ErrReparseCleanupReview
	}
	input := verifiedReparseInput{
		tenant: k.TenantID, kb: k.KnowledgeBaseID, knowledge: k.ID, cleanup: id,
		owner: owner, path: k.FilePath, name: payload.FileName, kind: payload.FileType, hash: k.FileHash,
		size: k.FileSize, content: content, objectType: k.Type, channel: k.Channel, storedKind: k.FileType,
	}
	return context.WithValue(ctx, reparseInputKey{}, input), nil
}

func reparseInputContent(
	ctx context.Context,
	k *types.Knowledge,
	payload types.DocumentProcessPayload,
) ([]byte, bool, error) {
	input, present := ctx.Value(reparseInputKey{}).(verifiedReparseInput)
	if !present && payload.ReparseCleanupID == "" {
		return nil, false, nil
	}
	id, owner, claimed := types.ReparseDocumentClaim(ctx)
	if !present || !claimed || k == nil || id != input.cleanup || owner != input.owner ||
		payload.ReparseCleanupID != input.cleanup || payload.TenantID != input.tenant || k.TenantID != input.tenant ||
		payload.KnowledgeBaseID != input.kb || k.KnowledgeBaseID != input.kb ||
		payload.KnowledgeID != input.knowledge || k.ID != input.knowledge || payload.FilePath != input.path ||
		k.FilePath != input.path || payload.FileName != input.name || k.FileName != input.name ||
		payload.FileType != input.kind || k.FileHash != input.hash || k.FileSize != input.size {
		return nil, true, types.ErrReparseCleanupReview
	}
	if k.Type != input.objectType || k.Channel != input.channel || k.FileType != input.storedKind {
		return nil, true, types.ErrReparseCleanupReview
	}
	// A parser may reuse/mutate ReadRequest memory. Never let it change the
	// verified snapshot used by another conversion within this handler.
	return append([]byte(nil), input.content...), true, nil
}
