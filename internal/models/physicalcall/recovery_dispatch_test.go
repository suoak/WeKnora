package physicalcall

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func recoveryDispatchContext(ctx context.Context, recorder Recorder, prompt string) context.Context {
	return WithScope(ctx, recorder, Metadata{
		TenantID: 1, LogicalOperationID: "stage-" + prompt, ModelID: "synthetic",
		PromptHash: prompt, RecoveryPlanID: "same-plan",
	})
}

func TestPhysicalRecoveryUnknownStopsSameAndDifferentRequests(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Length", "1000")
		_, _ = io.WriteString(w, `{"incomplete":`)
	}))
	defer server.Close()
	ctx := WithSourceRecovery(context.Background(), "same-plan", "source", "version")
	recorder := &memoryRecorder{}
	first, observation := Observe(recoveryDispatchContext(ctx, recorder, "first-hash"))
	_, err := send(first, t, clientFor(server), server.URL)
	if err == nil || !errors.Is(observation.Err(), ErrOutcomeUnknown) {
		t.Fatalf("truncated HTTP did not retain unknown physical evidence: %v", err)
	}
	// usageRecordingChat marks this shared state after observing the failed
	// physical result; the transport must enforce it even for a new prompt.
	NoteSourceRecoveryUnresolved(first)
	for _, prompt := range []string{"first-hash", "different-hash"} {
		_, err = send(recoveryDispatchContext(ctx, recorder, prompt), t, clientFor(server), server.URL)
		if !errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("later stage lost the unknown identity: %v", err)
		}
	}
	if calls.Load() != 1 || len(recorder.started) != 1 || len(recorder.finished) != 1 {
		t.Fatal("a later stage reached HTTP or created a false physical admission")
	}
	// An ordinary call has no source recovery state and retains its contract.
	_, _ = send(scopeContext(recorder), t, clientFor(server), server.URL)
	if calls.Load() != 2 {
		t.Fatal("source failure leaked into ordinary model work")
	}
}

func TestPhysicalRecoveryUnknownRetainsAdmittedInflightAndStopsWaitingStages(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = WithSourceRecovery(ctx, "same-plan", "source", "version")
	arrived := make(chan string, 2)
	releaseUnknown, releaseKnown := make(chan struct{}), make(chan struct{})
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		arrived <- r.URL.Path
		release := releaseKnown
		if r.URL.Path == "/unknown" {
			release = releaseUnknown
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		if r.URL.Path == "/unknown" {
			w.Header().Set("Content-Length", "1000")
			_, _ = io.WriteString(w, `{"incomplete":`)
			return
		}
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer server.Close()
	recorder := &memoryRecorder{}
	unknownDone, knownDone := make(chan error, 1), make(chan error, 1)
	go func() {
		work, observation := Observe(recoveryDispatchContext(ctx, recorder, "unknown-hash"))
		_, err := send(work, t, clientFor(server), server.URL+"/unknown")
		if errors.Is(observation.Err(), ErrOutcomeUnknown) {
			NoteSourceRecoveryUnresolved(work)
		}
		unknownDone <- err
	}()
	go func() {
		_, err := send(recoveryDispatchContext(ctx, recorder, "known-hash"), t, clientFor(server), server.URL+"/known")
		knownDone <- err
	}()
	for range 2 {
		select {
		case <-arrived: // Both requests were admitted and sent before unknown.
		case <-ctx.Done():
			t.Fatal("both concurrent physical requests did not arrive")
		}
	}
	close(releaseUnknown)
	if err := <-unknownDone; err == nil || !SourceRecoveryUnresolved(ctx) {
		t.Fatalf("unknown result was not observed before scheduling later stages: %v", err)
	}
	for _, prompt := range []string{"unknown-hash", "never-started-hash"} {
		_, err := send(recoveryDispatchContext(ctx, recorder, prompt), t, clientFor(server), server.URL+"/late")
		if !errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("late stage was not refused: %v", err)
		}
	}
	close(releaseKnown)
	if err := <-knownDone; err != nil {
		t.Fatalf("already admitted work was disguised as unsent: %v", err)
	}
	if calls.Load() != 2 || len(recorder.started) != 2 || len(recorder.finished) != 2 {
		t.Fatal("physical admissions and actual in-flight HTTP do not reconcile")
	}
	var incomplete, complete int
	for _, result := range recorder.finished {
		if result.Outcome == "response_incomplete" {
			incomplete++
		}
		if result.Outcome == "http_success" && result.BodyComplete && len(result.ResponseHash) == 64 {
			complete++
		}
	}
	if incomplete != 1 || complete != 1 || strings.TrimSpace(recorder.started[0].PhysicalCallID) == "" {
		t.Fatal("lost evidence of the unknown request or its previously admitted sibling")
	}
}
