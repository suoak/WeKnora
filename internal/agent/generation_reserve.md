# Final generation scheduling

A search body does not encode the next required action. The same successful
search result can precede an answer, a required document read, or a conversation
lookup. Neither elapsed time nor tool-call counts can distinguish those tasks.

When completed, non-degraded search evidence reaches the generation reserve:

- A search-only tool surface retains the existing direct final-generation path.
- The default knowledge-reading surface gets at most one additional model
  decision with all its existing tools. Decision and selected tools share half
  the remaining retrieval window; the original parent remains authoritative.
- A validated `GENERATION_READY` control response permits one final generation.
  The marker is buffered and never becomes user answer text. Selected tools must
  actually complete successfully; a required document read must supply body
  evidence before final generation. Incomplete or paginated results fail closed.
- A conversation lookup retains the existing non-retrieval workflow semantics
  and the parent deadline. External tool surfaces bypass this reserve policy.

This adds at most one billed decision call to an eligible default-tool turn.
It uses the configured model and reasoning settings. Usage is recorded through
the existing stream driver. There are no retries of the decision and no fallback
from a decision timeout: a timeout cannot establish that required work is done.
Cancellation, authorization changes and new user instructions retain priority.

The retrieval, final-generation and overall limits remain 180, 60 and 240
seconds. Decision time consumes the existing budget; it never extends a deadline.
An uncooperative provider that ignores its child deadline cannot produce a
successful terminal by consuming the parent window and falling back to old data.

When the overall-minus-generation boundary coincides with the retrieval hard
deadline, waiting for it would leave no legal decision window. In that case
reserve admission begins half a generation budget before the retrieval deadline
(150 seconds with the defaults). The existing decision and required tools still
share half the remaining retrieval time; final generation still gets at most
60 seconds and never outlives the original 240-second overall cap or parent.
An earlier caller-derived reserve boundary remains unchanged. Admission requires
complete search bodies and never bypasses a required read or authorization check.
A longer post-retrieval allowance already covers the generation budget and does
not activate this earlier decision policy. The decision lead must lie after
retrieval start; a generation budget larger than retrieval cannot preempt the
first ordinary follow-up round.

Mixed batches and uncertain results still never acquire complete-search credit.
An independent ordinary-round admission uses the longest completed ordinary
round, with half a synthesis budget as a conservative cost floor. If another
ordinary round would leave insufficient room for the existing half-window
required-work decision, known successful, non-degraded retrieval requests enter
that decision instead. This is not direct final-generation admission: the marker
and any selected necessary tools retain all their existing checks. Reads on this
new path must return a whole first-page envelope, not focused or partial content.
Incomplete results, including a document list with a next page, cannot earn
an early decision. Keep the ordinary path under its existing deadline if the
evidence is incomplete or the predicted cost leaves too little time for the
decision. A duration estimate alone cannot reject a faster ordinary reply.
Short caller windows and a
synthesis budget at least as long as retrieval keep their existing scheduling.
New user instructions reset the estimate and invalidate prior decisions. External tool surfaces,
parent cancellation, live authorization and all original budgets stay unchanged.
Complete-search credit keeps its original reserve policy. Observed round cost
is a scheduling estimate, not a guarantee about the next provider call; the
unchanged child and parent deadlines still govern a slower decision or tool.

The synthesis budget start/end diagnostics record only relative milliseconds,
the effective limiting boundary (`synthesis`, `overall` or `parent`), and timeout
or cancellation disposition. The terminal's existing synthesis failure category
does not by itself establish which of those limits ended a particular request.
