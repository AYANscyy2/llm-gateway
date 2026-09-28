package middleware

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// chain is the production middleware order: RequestID outside so the
// stack log carries one, AccessLog outside Recover so it sees the 500.
func chain(logger *slog.Logger, h http.Handler) http.Handler {
	return RequestID(AccessLog(logger, Recover(logger, h)))
}

// serve runs one request and reports whether the handler aborted the
// response. net/http swallows ErrAbortHandler at the connection level;
// calling ServeHTTP directly does not, so the test does it here.
func serve(h http.Handler, w http.ResponseWriter, r *http.Request) (aborted bool) {
	defer func() {
		switch v := recover(); v {
		case nil:
		case http.ErrAbortHandler:
			aborted = true
		default:
			panic(v)
		}
	}()
	h.ServeHTTP(w, r)
	return false
}

func TestRecover(t *testing.T) {
	const secret = "panic-value-that-must-not-leak"
	cases := []struct {
		name       string
		handler    http.HandlerFunc
		wantStatus int
		wantJSON   bool // 500 in the OpenAI error envelope
		wantLog    bool
		wantAbort  bool   // response already committed: aborted, not answered
		wantBody   string // expected body prefix when not JSON
	}{
		{
			name:       "string panic before any write",
			handler:    func(http.ResponseWriter, *http.Request) { panic(secret) },
			wantStatus: http.StatusInternalServerError, wantJSON: true, wantLog: true,
		},
		{
			name:       "error panic before any write",
			handler:    func(http.ResponseWriter, *http.Request) { panic(errors.New(secret)) },
			wantStatus: http.StatusInternalServerError, wantJSON: true, wantLog: true,
		},
		{
			name: "nil panic before any write",
			// Go 1.21+ delivers a *runtime.PanicNilError, so recover() is
			// non-nil and this is still handled.
			handler:    func(http.ResponseWriter, *http.Request) { panic(nil) },
			wantStatus: http.StatusInternalServerError, wantJSON: true, wantLog: true,
		},
		{
			name: "runtime panic before any write",
			handler: func(http.ResponseWriter, *http.Request) {
				var m map[string]string
				// The nil-map write is the point: an unplanned runtime
				// panic, not one this test raised on purpose.
				m["boom"] = "x" //nolint:staticcheck // SA5000: deliberate
			},
			wantStatus: http.StatusInternalServerError, wantJSON: true, wantLog: true,
		},
		{
			name: "panic after WriteHeader leaves the partial body alone",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "partial")
				panic(secret)
			},
			wantStatus: http.StatusOK, wantLog: true, wantAbort: true, wantBody: "partial",
		},
		{
			name: "panic after a bare flush is treated as committed",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				// No explicit WriteHeader: the flush itself sends 200.
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Errorf("flush: %v", err)
				}
				panic(secret)
			},
			wantStatus: http.StatusOK, wantLog: true, wantAbort: true,
		},
		{
			name:       "no panic passes through untouched",
			handler:    func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") },
			wantStatus: http.StatusOK, wantBody: "ok",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs strings.Builder
			logger := slog.New(NewJSONHandler(&logs))
			rec := httptest.NewRecorder()
			aborted := serve(chain(logger, tc.handler), rec,
				httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))

			if aborted != tc.wantAbort {
				t.Errorf("aborted = %v, want %v", aborted, tc.wantAbort)
			}
			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			body := rec.Body.String()
			if strings.Contains(body, secret) {
				t.Errorf("panic value leaked to the client: %q", body)
			}
			if tc.wantJSON {
				var got struct {
					Error struct {
						Message string  `json:"message"`
						Type    string  `json:"type"`
						Code    *string `json:"code"`
					} `json:"error"`
				}
				if err := json.Unmarshal([]byte(body), &got); err != nil {
					t.Fatalf("body is not JSON (%v): %q", err, body)
				}
				if got.Error.Type != "api_error" || got.Error.Message != "internal server error" {
					t.Errorf("error body = %+v", got.Error)
				}
				if got.Error.Code == nil || *got.Error.Code != "internal_error" {
					t.Errorf("code = %v, want internal_error", got.Error.Code)
				}
				if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
					t.Errorf("content-type = %q", ct)
				}
			} else if tc.wantBody != "" && body != tc.wantBody {
				t.Errorf("body = %q, want %q", body, tc.wantBody)
			}

			logged := strings.Contains(logs.String(), `"msg":"panic in handler"`)
			if logged != tc.wantLog {
				t.Errorf("panic logged = %v, want %v (logs: %s)", logged, tc.wantLog, logs.String())
			}
			if tc.wantLog {
				assertPanicLog(t, logs.String(), rec.Header().Get(HeaderRequestID))
			}
			// The access log must report what the client actually got.
			if !strings.Contains(logs.String(), `"status":`+strconv.Itoa(tc.wantStatus)) {
				t.Errorf("access log missing status %d: %s", tc.wantStatus, logs.String())
			}
		})
	}
}

// assertPanicLog checks the one line we promise operators: request_id,
// a stack, and the frame that actually panicked.
func assertPanicLog(t *testing.T, logs, requestID string) {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		var rec struct {
			Msg       string `json:"msg"`
			Level     string `json:"level"`
			RequestID string `json:"request_id"`
			Stack     string `json:"stack"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil || rec.Msg != "panic in handler" {
			continue
		}
		if rec.Level != "ERROR" {
			t.Errorf("panic logged at %s, want ERROR", rec.Level)
		}
		if rec.RequestID == "" || rec.RequestID != requestID {
			t.Errorf("request_id = %q, want %q", rec.RequestID, requestID)
		}
		if !strings.Contains(rec.Stack, "runtime/panic.go") && !strings.Contains(rec.Stack, "recover_test.go") {
			t.Errorf("stack does not reach the panic site: %s", rec.Stack)
		}
		return
	}
	t.Fatalf("no panic log line in %s", logs)
}

// TestRecoverPassesThroughErrAbortHandler pins that the stdlib's own
// abort signal is not converted into a 500: callers who raise it mean it.
func TestRecoverPassesThroughErrAbortHandler(t *testing.T) {
	var logs strings.Builder
	logger := slog.New(NewJSONHandler(&logs))
	h := Recover(logger, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))

	var got any
	func() {
		defer func() { got = recover() }()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	}()
	if got != http.ErrAbortHandler {
		t.Errorf("recovered %v, want ErrAbortHandler", got)
	}
	if strings.Contains(logs.String(), "panic in handler") {
		t.Errorf("ErrAbortHandler should not be logged as a panic: %s", logs.String())
	}
}

// TestRecoverAbortsCommittedResponse runs over a real connection: after a
// panic mid-stream the client must see the bytes sent so far and then a
// broken stream, never a JSON error appended to a half-written body.
func TestRecoverAbortsCommittedResponse(t *testing.T) {
	logger := slog.New(NewJSONHandler(io.Discard))
	srv := httptest.NewServer(chain(logger, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: one\n\n")
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flush: %v", err)
		}
		panic("boom mid-stream")
	})))
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	// The connection is cut mid-response, so an error here is the point.
	if err == nil {
		t.Errorf("read succeeded, want a truncated response; body = %q", body)
	}
	if got := string(body); got != "data: one\n\n" {
		t.Errorf("body = %q, want only the pre-panic chunk", got)
	}
}

// TestPanicDoesNotDisturbConcurrentStream is the requirement that matters
// operationally: one request blowing up must not cost any other request.
// A slow stream runs for the whole test while panicking requests hammer
// the same server; the stream must arrive complete and in order.
func TestPanicDoesNotDisturbConcurrentStream(t *testing.T) {
	const chunks = 20
	logger := slog.New(NewJSONHandler(io.Discard))
	release := make(chan struct{})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /boom", func(http.ResponseWriter, *http.Request) { panic("boom") })
	mux.HandleFunc("GET /stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)
		for i := range chunks {
			if _, err := io.WriteString(w, "data: "+strconv.Itoa(i)+"\n\n"); err != nil {
				t.Errorf("write chunk %d: %v", i, err)
				return
			}
			if err := rc.Flush(); err != nil {
				t.Errorf("flush chunk %d: %v", i, err)
				return
			}
			if i == 0 {
				<-release // let the panics happen mid-stream
			}
		}
	})
	srv := httptest.NewServer(chain(logger, mux))
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	first, err := br.ReadString('\n')
	if err != nil || first != "data: 0\n" {
		t.Fatalf("first chunk = %q, %v", first, err)
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Each panicking request must get its own well-formed 500.
			r, err := srv.Client().Get(srv.URL + "/boom")
			if err != nil {
				t.Errorf("panicking request: %v", err)
				return
			}
			defer r.Body.Close()
			b, _ := io.ReadAll(r.Body)
			if r.StatusCode != http.StatusInternalServerError {
				t.Errorf("status = %d, want 500", r.StatusCode)
			}
			if !strings.Contains(string(b), `"type":"api_error"`) {
				t.Errorf("body = %q", b)
			}
		}()
	}
	wg.Wait()
	close(release)

	// The stream must still deliver every remaining chunk, in order.
	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("reading the rest of the stream: %v", err)
	}
	var want strings.Builder
	want.WriteString("\n") // the blank line closing chunk 0
	for i := 1; i < chunks; i++ {
		want.WriteString("data: " + strconv.Itoa(i) + "\n\n")
	}
	if string(rest) != want.String() {
		t.Errorf("stream truncated or reordered:\n got %q\nwant %q", rest, want.String())
	}
}

// TestRecoverPreservesResponseControllerCapabilities makes sure the extra
// wrapper does not hide the deadline support sse.Writer depends on.
func TestRecoverPreservesResponseControllerCapabilities(t *testing.T) {
	logger := slog.New(NewJSONHandler(io.Discard))
	srv := httptest.NewServer(chain(logger, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rc := http.NewResponseController(w)
		if err := rc.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Errorf("SetWriteDeadline: %v", err)
		}
		if err := rc.Flush(); err != nil {
			t.Errorf("Flush: %v", err)
		}
	})))
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d", resp.StatusCode)
	}
}
