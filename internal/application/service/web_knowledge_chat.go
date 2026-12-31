package service

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/models/rerank"
	"github.com/Tencent/WeKnora/internal/synthesistiming"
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
	return validateWebModelEvidenceAt(ctx, synthesistiming.GuardValidateEntry)
}

func validateWebModelEvidenceAt(ctx context.Context, stage synthesistiming.Stage) error {
	lookup := synthesistiming.Start(ctx, synthesistiming.GuardScope)
	scope, strict, err := access.WebKnowledgeReadScopeFromContext(ctx)
	lookup.End(err)
	if err != nil {
		return err
	}
	if strict {
		span := synthesistiming.Start(ctx, stage)
		err := scope.ValidateOutput(ctx)
		span.End(err)
		return err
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
	lifetime := synthesistiming.Start(ctx, synthesistiming.GuardStream)
	if err := answerwindow.CheckContext(ctx); err != nil {
		lifetime.End(err)
		return nil, err
	}
	if err := validateWebModelEvidence(ctx); err != nil {
		lifetime.End(err)
		if window := answerwindow.FromContext(ctx); window != nil {
			window.Reject(err)
		}
		return nil, err
	}
	providerCtx, cancel := context.WithCancel(ctx)
	stream, err := c.inner.ChatStream(providerCtx, messages, opts)
	if err != nil {
		cancel()
		lifetime.End(err)
		return nil, err
	}
	out := make(chan types.StreamResponse, 1)
	go func() {
		var streamErr error
		defer close(out)
		defer func() { lifetime.End(streamErr) }()
		defer cancel()
		for {
			receive := synthesistiming.Start(ctx, synthesistiming.GuardReceive)
			select {
			case <-ctx.Done():
				streamErr = ctx.Err()
				receive.End(streamErr)
				return
			case chunk, ok := <-stream:
				receive.End(nil)
				if !ok {
					synthesistiming.Observe(ctx, synthesistiming.GuardInputClosed)
					streamErr = ctx.Err()
					return
				}
				var controlProof *answerwindow.Proof
				if window := answerwindow.FromContext(ctx); window != nil {
					if len(chunk.ToolCalls) != 0 || chunk.ResponseType == types.ResponseTypeToolCall {
						if err := window.Tools(); err != nil {
							streamErr = err
							return
						}
					}
					var err error
					controlProof, err = window.BeginProof()
					if err != nil {
						streamErr = err
						return
					}
				}
				synthesistiming.Observe(ctx, synthesistiming.FirstGuardFrame)
				if chunk.ResponseType == types.ResponseTypeAnswer && chunk.Content != "" {
					synthesistiming.Observe(ctx, synthesistiming.FirstGuardContent)
				}
				for {
					if err := validateWebModelEvidenceAt(providerCtx, synthesistiming.GuardValidateFrame); err != nil {
						synthesistiming.Observe(ctx, synthesistiming.GuardRejected)
						streamErr = err
						if window := answerwindow.FromContext(ctx); window != nil {
							window.Reject(err)
						}
						cancel()
						message := "Knowledge access changed; this answer was stopped. Please retry."
						if errors.Is(err, access.ErrWebKnowledgeCoverageIncomplete) {
							message = "Authorized knowledge coverage is incomplete; " +
								"this answer was stopped. Please retry."
						}
						send := synthesistiming.Start(ctx, synthesistiming.GuardSend)
						select {
						case out <- types.StreamResponse{
							ResponseType: types.ResponseTypeError, Done: true,
							Content: message, FinishReason: types.FinishReasonIncomplete,
						}:
							send.End(nil)
						case <-ctx.Done():
							send.End(ctx.Err())
						}
						return
					}
					if window := answerwindow.FromContext(ctx); window != nil && controlProof != nil {
						if err := controlProof.CheckLocal(); err != nil {
							if err == answerwindow.ErrFreshSnapshotRequired {
								var err error
								controlProof, err = window.BeginProof()
								if err != nil {
									streamErr = err
									return
								}
								continue // Queue refresh is followed by a new full live proof.
							}
							streamErr = err
							return
						}
					}
					break
				}
				send := synthesistiming.Start(ctx, synthesistiming.GuardSend)
				select {
				case out <- chunk:
					send.End(nil)
				case <-ctx.Done():
					streamErr = ctx.Err()
					send.End(streamErr)
					return
				}
			}
		}
	}()
	return out, nil
}
