package service

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/models/rerank"
	"github.com/Tencent/WeKnora/internal/types"
)

// Guards the last provider/output boundary, including tools/history read earlier
// in the round. The underlying chat model and its owner never change.
type webKnowledgeGuardedChat struct{ inner chat.Chat }

type webKnowledgeGuardedRerank struct{ rerank.Reranker }

func (r *webKnowledgeGuardedRerank) MaxPassageRunes(query string) int {
	return rerank.MaxPassageRunes(r.Reranker, query)
}

func (r *webKnowledgeGuardedRerank) Rerank(ctx context.Context, query string,
	documents []string,
) ([]rerank.RankResult, error) {
	if err := validateWebModelEvidence(ctx); err != nil {
		return nil, err
	}
	results, err := r.Reranker.Rerank(ctx, query, documents)
	if err != nil {
		return nil, err
	}
	if err := validateWebModelEvidence(ctx); err != nil {
		return nil, err
	}
	return results, nil
}

func (c *webKnowledgeGuardedChat) GetModelName() string { return c.inner.GetModelName() }
func (c *webKnowledgeGuardedChat) GetModelID() string   { return c.inner.GetModelID() }

func validateWebModelEvidence(ctx context.Context) error {
	scope, strict, err := access.WebKnowledgeReadScopeFromContext(ctx)
	if err != nil {
		return err
	}
	if strict {
		return scope.ValidateOutput(ctx)
	}
	return nil
}

func (c *webKnowledgeGuardedChat) Chat(ctx context.Context, messages []chat.Message,
	opts *chat.ChatOptions,
) (*types.ChatResponse, error) {
	if err := validateWebModelEvidence(ctx); err != nil {
		return nil, err
	}
	result, err := c.inner.Chat(ctx, messages, opts)
	if err != nil {
		return nil, err
	}
	if err := validateWebModelEvidence(ctx); err != nil {
		return nil, err
	}
	return result, nil
}

func (c *webKnowledgeGuardedChat) ChatStream(ctx context.Context, messages []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	if err := validateWebModelEvidence(ctx); err != nil {
		return nil, err
	}
	providerCtx, cancel := context.WithCancel(ctx)
	stream, err := c.inner.ChatStream(providerCtx, messages, opts)
	if err != nil {
		cancel()
		return nil, err
	}
	out := make(chan types.StreamResponse, 1)
	go func() {
		defer close(out)
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-stream:
				if !ok {
					return
				}
				if err := validateWebModelEvidence(providerCtx); err != nil {
					cancel()
					message := "Knowledge access changed; this answer was stopped. Please retry."
					if errors.Is(err, access.ErrWebKnowledgeCoverageIncomplete) {
						message = "Authorized knowledge coverage is incomplete; this answer was stopped. Please retry."
					}
					select {
					case out <- types.StreamResponse{
						ResponseType: types.ResponseTypeError, Done: true,
						Content: message, FinishReason: types.FinishReasonIncomplete,
					}:
					case <-ctx.Done():
					}
					return
				}
				select {
				case out <- chunk:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out, nil
}
