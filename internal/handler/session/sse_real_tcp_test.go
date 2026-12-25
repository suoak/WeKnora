package session

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Real local TCP integration for the production SSE handler:
//   - real Gin ContinueStream handler + production setSSEHeaders,
//   - production writeStreamResponse JSON serializer and frame bytes,
//   - production sseKeepAlive object/interval/write path,
//   - real net/http chunked response over a loopback socket (not ResponseRecorder),
//   - bounded ~15s idle pulse followed by a real second stream frame.
//
// This proves only the local producer->HTTP chain. It does not prove production
// proxy idle behavior, a real model answer, or upstream provider latency.

type realTCPFixture struct {
	Keepalive     string `json:"keepalive"`
	InitialFrame  string `json:"initial_frame"`
	FollowupFrame string `json:"followup_frame"`
	CompleteFrame string `json:"complete_frame"`
}

func loadRealTCPFixture(t *testing.T) realTCPFixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "w1-sse-real-tcp.json"))
	require.NoError(t, err)
	var f realTCPFixture
	require.NoError(t, json.Unmarshal(raw, &f))
	require.Equal(t, ": keep-alive\n\n", f.Keepalive)
	require.Contains(t, f.InitialFrame, `"response_type":"thinking"`)
	require.Contains(t, f.FollowupFrame, `"response_type":"answer"`)
	require.Contains(t, f.CompleteFrame, `"response_type":"complete"`)
	return f
}

type realTCPStreamStore struct {
	interfaces.StreamManager
	mu     sync.Mutex
	events []interfaces.StreamEvent
	later  []interfaces.StreamEvent
}

func (s *realTCPStreamStore) GetEvents(
	_ context.Context, _, _ string, fromOffset int,
) ([]interfaces.StreamEvent, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := append(append([]interfaces.StreamEvent(nil), s.events...), s.later...)
	if fromOffset >= len(all) {
		return nil, len(all), nil
	}
	out := append([]interfaces.StreamEvent(nil), all[fromOffset:]...)
	return out, len(all), nil
}

func (s *realTCPStreamStore) AppendEvent(context.Context, string, string, interfaces.StreamEvent) error {
	return nil
}

func (s *realTCPStreamStore) AppendSteerEvents(context.Context, string, string, []interfaces.StreamEvent) error {
	return nil
}

func (s *realTCPStreamStore) GetSteerEvents(
	context.Context, string, string, int,
) ([]interfaces.StreamEvent, int, error) {
	return nil, 0, nil
}

func (s *realTCPStreamStore) UpdateSteerEventData(
	context.Context, string, string, string, map[string]interface{},
) (bool, error) {
	return false, nil
}

func (s *realTCPStreamStore) DeleteSteerEvent(context.Context, string, string, string) (bool, error) {
	return false, nil
}

func (s *realTCPStreamStore) SetLiveRun(context.Context, string, string, string) error {
	return nil
}

func (s *realTCPStreamStore) ClaimLiveRun(context.Context, string, string, string) error {
	return nil
}

func (s *realTCPStreamStore) GetLiveRun(context.Context, string) (string, string, error) {
	return "", "", nil
}

func (s *realTCPStreamStore) ClearLiveRun(context.Context, string, string) error {
	return nil
}

type realTCPSessionService struct{ interfaces.SessionService }

func (s *realTCPSessionService) GetSession(_ context.Context, id string) (*types.Session, error) {
	return &types.Session{ID: id, TenantID: 1}, nil
}

type realTCPMessageService struct{ interfaces.MessageService }

func (s *realTCPMessageService) GetMessage(_ context.Context, sessionID, messageID string) (*types.Message, error) {
	return &types.Message{ID: messageID, SessionID: sessionID, RequestID: "request"}, nil
}

type realTCPFileService struct{ interfaces.FileService }

func (s *realTCPFileService) GetFile(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("not used")
}

func (s *realTCPFileService) GetFileURL(context.Context, string) (string, error) {
	return "", errors.New("not used")
}

func TestRealTCPSSEProducerIdleKeepAliveAndReader(t *testing.T) {
	if testing.Short() {
		t.Skip("real 15s TCP SSE test skipped in -short")
	}
	gin.SetMode(gin.TestMode)
	fixture := loadRealTCPFixture(t)
	store := &realTCPStreamStore{events: []interfaces.StreamEvent{{
		ID: "first-frame", Type: types.ResponseTypeThinking,
		Content: "fixture-initial", Done: false, Timestamp: time.Unix(1, 0).UTC(),
	}}}
	h := &Handler{
		sessionService: &realTCPSessionService{},
		messageService: &realTCPMessageService{},
		streamManager:  store,
		fileService:    &realTCPFileService{},
	}
	r := gin.New()
	r.Use(middleware.ErrorHandler())
	r.GET("/sessions/continue-stream/:session_id", h.ContinueStream)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	srv := &http.Server{Handler: r}
	serveDone := make(chan struct{})
	go func() { defer close(serveDone); _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-serveDone
	})

	started := time.Now()
	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(24 * time.Second))
	reqText := fmt.Sprintf(
		"GET /sessions/continue-stream/sess-real-tcp-1?message_id=msg-real-tcp-1 HTTP/1.1\r\n"+
			"Host: %s\r\nAccept: text/event-stream\r\n\r\n",
		ln.Addr().String(),
	)
	_, err = io.WriteString(conn, reqText)
	require.NoError(t, err)

	br := bufio.NewReaderSize(conn, 64*1024)
	statusLine, err := br.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "HTTP/1.1 200 OK\r\n", statusLine)
	headers := map[string]string{}
	for {
		line, err := br.ReadString('\n')
		require.NoError(t, err)
		if line == "\r\n" {
			break
		}
		if k, v, ok := strings.Cut(line, ":"); ok {
			headers[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	headersAt := time.Now()
	require.Equal(t, "text/event-stream;charset=utf-8", headers["content-type"])
	require.Equal(t, "no-cache", headers["cache-control"])
	require.Equal(t, "keep-alive", strings.ToLower(headers["connection"]))
	require.Equal(t, "no", headers["x-accel-buffering"])
	require.Equal(t, "chunked", strings.ToLower(headers["transfer-encoding"]))

	firstChunk := readHTTPChunk(t, conn, br, 3*time.Second)
	firstFrameAt := time.Now()
	require.Equal(t, fixture.InitialFrame, string(firstChunk))
	firstHash := sha256.Sum256(firstChunk)

	keepChunk := readHTTPChunk(t, conn, br, 19*time.Second)
	keepAliveAt := time.Now()
	require.Equal(t, fixture.Keepalive, string(keepChunk))
	require.GreaterOrEqual(t, keepAliveAt.Sub(firstFrameAt), 14*time.Second,
		"idle keepalive must use production 15s interval")
	require.LessOrEqual(t, keepAliveAt.Sub(firstFrameAt), 18*time.Second,
		"idle keepalive must not be delayed")

	store.mu.Lock()
	store.later = append(store.later, interfaces.StreamEvent{
		ID: "after-idle", Type: types.ResponseTypeAnswer,
		Content: "fixture-after-idle", Done: false, Timestamp: time.Unix(2, 0).UTC(),
	})
	store.mu.Unlock()
	secondChunk := readHTTPChunk(t, conn, br, 3*time.Second)
	require.Equal(t, fixture.FollowupFrame, string(secondChunk))

	store.mu.Lock()
	store.later = append(store.later, interfaces.StreamEvent{
		ID: "complete", Type: types.ResponseTypeComplete, Done: true, Timestamp: time.Unix(3, 0).UTC(),
	})
	store.mu.Unlock()
	var terminal []byte
	for i := 0; i < 8; i++ {
		chunk, err := readHTTPChunkErr(conn, br, 3*time.Second)
		if err != nil {
			break
		}
		if strings.Contains(string(chunk), `"response_type":"complete"`) {
			terminal = chunk
			break
		}
	}
	require.Equal(t, fixture.CompleteFrame, string(terminal))
	require.LessOrEqual(t, time.Since(started), 30*time.Second)

	evidence := map[string]interface{}{
		"transport":          "real-loopback-tcp",
		"path":               "/sessions/continue-stream/sess-real-tcp-1",
		"status":             200,
		"headers_ms":         headersAt.Sub(started).Milliseconds(),
		"first_frame_ms":     firstFrameAt.Sub(started).Milliseconds(),
		"idle_keepalive_ms":  keepAliveAt.Sub(firstFrameAt).Milliseconds(),
		"headers":            headers,
		"first_frame_sha256": hex.EncodeToString(firstHash[:]),
		"first_frame_len":    len(firstChunk),
		"keepalive_hex":      hex.EncodeToString(keepChunk),
		"keepalive_bytes":    len(keepChunk),
		"second_frame_len":   len(secondChunk),
		"total_ms":           time.Since(started).Milliseconds(),
	}
	raw, _ := json.Marshal(evidence)
	t.Logf("REAL_TCP_SSE_EVIDENCE=%s", raw)
	if out := os.Getenv("W1_SSE_EVIDENCE_PATH"); out != "" {
		require.NoError(t, os.MkdirAll(filepath.Dir(out), 0o755))
		require.NoError(t, os.WriteFile(out, append(raw, '\n'), 0o644))
	}
}

// TestRealTCPSSEProducerFixtureServerForReader is a test-only fixture producer
// used by the cross-language Node reader. It serves the actual production
// ContinueStream handler over real loopback TCP, with fixture events emitted
// after the production 15s idle interval. It is skipped unless explicitly
// requested by the Node chain runner.
func TestRealTCPSSEProducerFixtureServerForReader(t *testing.T) {
	if os.Getenv("W1_SSE_FIXTURE_SERVER") != "1" {
		t.Skip("fixture server only runs for the real fetch-event-source reader chain")
	}
	gin.SetMode(gin.TestMode)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	baseH := &Handler{
		sessionService: &realTCPSessionService{},
		messageService: &realTCPMessageService{},
		fileService:    &realTCPFileService{},
	}
	r := gin.New()
	r.Use(middleware.ErrorHandler())
	r.GET("/fixture/sse-idle/:session_id", func(c *gin.Context) {
		mode := "normal"
		if c.Query("message_id") == "fixture-query-no-complete" {
			mode = "no-complete"
		}
		store := &realTCPStreamStore{events: []interfaces.StreamEvent{{
			ID: "first-frame", Type: types.ResponseTypeThinking,
			Content: "fixture-initial", Done: false, Timestamp: time.Unix(1, 0).UTC(),
		}}}
		h := *baseH
		h.streamManager = store
		// Start fixture timing at request arrival. The production keepalive
		// still waits its own real 15s interval and writes its own bytes.
		reqCtx := c.Request.Context()
		if mode == "no-complete" {
			// Bounded EOF without a terminal frame: the context must survive
			// past the production keepalive at 15s, then cancel, so the
			// production handler stops without emitting a fabricated completion.
			ctx, cancel := context.WithTimeout(c.Request.Context(), sseKeepAliveInterval+1500*time.Millisecond)
			c.Request = c.Request.WithContext(ctx)
			reqCtx = ctx
			defer cancel()
		}
		go func() {
			select {
			case <-reqCtx.Done():
				return
			case <-time.After(sseKeepAliveInterval + 100*time.Millisecond):
			}
			if mode == "normal" {
				store.mu.Lock()
				store.later = append(store.later, interfaces.StreamEvent{
					ID: "after-idle", Type: types.ResponseTypeAnswer,
					Content: "fixture-after-idle", Done: false, Timestamp: time.Unix(2, 0).UTC(),
				})
				store.mu.Unlock()
				select {
				case <-reqCtx.Done():
					return
				case <-time.After(100 * time.Millisecond):
				}
				store.mu.Lock()
				store.later = append(store.later, interfaces.StreamEvent{
					ID: "complete", Type: types.ResponseTypeComplete, Done: true, Timestamp: time.Unix(3, 0).UTC(),
				})
				store.mu.Unlock()
			}
		}()
		h.ContinueStream(c)
	})
	srv := &http.Server{Handler: r}
	serveDone := make(chan struct{})
	go func() { defer close(serveDone); _ = srv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-serveDone
		_ = ln.Close()
	}()
	fixtureURL := "http://" + ln.Addr().String()
	fmt.Printf("SSE_FIXTURE_URL=%s\n", fixtureURL)
	if path := os.Getenv("W1_SSE_FIXTURE_URL_FILE"); path != "" {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(fixtureURL+"\n"), 0o644))
	}
	// Keep the production handler alive while the cross-language reader runs.
	// The normal reader completes at ~15.2s and the no-complete case cancels
	// at sseKeepAliveInterval+1.5s; this bounded 19s fixture server window
	// leaves margin and always tears down, even if a remote runner dies.
	<-time.After(19 * time.Second)
}

// TestRealTCPSSEPeerResetStopsHandlerWithoutFabricatedCompletion closes a real
// TCP client after the initial frame and verifies the handler exits promptly
// from the request-context cancellation without sending another frame.
func TestRealTCPSSEPeerResetStopsHandlerWithoutFabricatedCompletion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &realTCPStreamStore{events: []interfaces.StreamEvent{{
		ID: "first-frame", Type: types.ResponseTypeThinking,
		Content: "fixture-initial", Done: false, Timestamp: time.Unix(1, 0).UTC(),
	}}}
	h := &Handler{
		sessionService: &realTCPSessionService{},
		messageService: &realTCPMessageService{},
		streamManager:  store,
		fileService:    &realTCPFileService{},
	}
	handlerDone := make(chan struct{})
	r := gin.New()
	r.GET("/sessions/continue-stream/:session_id", func(c *gin.Context) {
		defer close(handlerDone)
		h.ContinueStream(c)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &http.Server{Handler: r}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
		err := <-serveErr
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("unexpected Serve error: %v", err)
		}
	})
	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	require.NoError(t, err)
	reqText := fmt.Sprintf(
		"GET /sessions/continue-stream/sess-reset?message_id=msg-reset HTTP/1.1\r\n"+
			"Host: %s\r\nAccept: text/event-stream\r\n\r\n",
		ln.Addr().String(),
	)
	_, err = io.WriteString(conn, reqText)
	require.NoError(t, err)
	br := bufio.NewReader(conn)
	_, err = br.ReadString('\n') // status
	require.NoError(t, err)
	// Consume headers and the initial body chunk, then drop the real socket.
	for {
		line, err := br.ReadString('\n')
		require.NoError(t, err)
		if line == "\r\n" {
			break
		}
	}
	first := readHTTPChunk(t, conn, br, 3*time.Second)
	require.Contains(t, string(first), `"response_type":"thinking"`)
	require.NoError(t, conn.Close())
	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("handler stayed blocked after real TCP peer reset")
	}
}

func readHTTPChunk(t *testing.T, conn net.Conn, br *bufio.Reader, deadline time.Duration) []byte {
	t.Helper()
	b, err := readHTTPChunkErr(conn, br, deadline)
	require.NoError(t, err)
	return b
}

func readHTTPChunkErr(conn net.Conn, br *bufio.Reader, deadline time.Duration) ([]byte, error) {
	if err := conn.SetReadDeadline(time.Now().Add(deadline)); err != nil {
		return nil, err
	}
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	sizeStr := strings.TrimSpace(strings.TrimSuffix(line, "\n"))
	if i := strings.IndexByte(sizeStr, ';'); i >= 0 {
		sizeStr = sizeStr[:i]
	}
	var n int64
	if _, err := fmt.Sscanf(strings.TrimSpace(sizeStr), "%x", &n); err != nil {
		return nil, fmt.Errorf("chunk size %q: %w", sizeStr, err)
	}
	if n == 0 {
		return nil, io.EOF
	}
	buf := make([]byte, n+2)
	if _, err := io.ReadFull(br, buf); err != nil {
		return nil, err
	}
	return buf[:n], nil
}
