package modelprovider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"kagari/internal/config"
)

func TestForegroundRequestsPrecedeQueuedBackgroundOnSharedEndpoint(t *testing.T) {
	for _, apiType := range []config.ModelAPIType{config.ModelAPIResponses, config.ModelAPIChatCompletions} {
		t.Run(string(apiType), func(t *testing.T) {
			firstStarted := make(chan struct{})
			releaseFirst := make(chan struct{})
			requestOrder := make(chan string, 3)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode request: %v", err)
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				encoded, _ := json.Marshal(body)
				request := string(encoded)
				marker := "unknown"
				for _, candidate := range []string{"BACKGROUND_FIRST", "BACKGROUND_QUEUED", "FOREGROUND"} {
					if strings.Contains(request, candidate) {
						marker = candidate
						break
					}
				}
				if marker == "BACKGROUND_FIRST" {
					close(firstStarted)
					<-releaseFirst
				} else {
					requestOrder <- marker
				}
				writePriorityResponse(t, w, r)
			}))
			defer server.Close()

			cfg := config.Model{
				APIType: apiType, BaseURL: server.URL + "/v1", APIKey: "test-key", Name: "fixture-model",
				Timeout: 5 * time.Second, MaxOutputTokens: 500, MaxConcurrentRequests: 1,
			}
			configured, err := New(context.Background(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			key, err := normalizeEndpoint(cfg.BaseURL)
			if err != nil {
				t.Fatal(err)
			}
			endpointGates.Lock()
			gate := endpointGates.byURL[key]
			endpointGates.Unlock()
			if gate == nil {
				t.Fatal("provider did not register the endpoint gate")
			}

			errorsSeen := make(chan error, 3)
			generate := func(ctx context.Context, prompt string) {
				_, err := configured.Generate(ctx, []*schema.AgenticMessage{schema.UserAgenticMessage(prompt)}, model.WithMaxTokens(128))
				errorsSeen <- err
			}
			go generate(context.Background(), "BACKGROUND_FIRST")
			select {
			case <-firstStarted:
			case <-time.After(2 * time.Second):
				t.Fatal("first background request did not reach the endpoint")
			}
			go generate(context.Background(), "BACKGROUND_QUEUED")
			waitForEndpointWaiters(t, gate, 1)
			go generate(WithForeground(context.Background()), "FOREGROUND")
			waitForEndpointWaiters(t, gate, 2)

			close(releaseFirst)
			select {
			case got := <-requestOrder:
				if got != "FOREGROUND" {
					t.Fatalf("request after active call = %q, want foreground before queued background", got)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("foreground request did not reach the endpoint")
			}
			select {
			case got := <-requestOrder:
				if got != "BACKGROUND_QUEUED" {
					t.Fatalf("request after foreground = %q, want queued background", got)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("queued background request did not reach the endpoint")
			}
			for i := 0; i < 3; i++ {
				select {
				case err := <-errorsSeen:
					if err != nil {
						t.Fatalf("model request failed: %v", err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("model request did not finish")
				}
			}
		})
	}
}

func TestStreamingModelCallReleasesSharedEndpointAfterCompletion(t *testing.T) {
	for _, apiType := range []config.ModelAPIType{config.ModelAPIResponses, config.ModelAPIChatCompletions} {
		t.Run(string(apiType), func(t *testing.T) {
			var calls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				var request map[string]any
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Errorf("decode request: %v", err)
					return
				}
				if request["stream"] == true {
					writePriorityStream(t, w, r)
					return
				}
				writePriorityResponse(t, w, r)
			}))
			defer server.Close()
			m, err := New(context.Background(), config.Model{
				APIType: apiType, BaseURL: server.URL + "/v1", APIKey: "test-key", Name: "fixture-model",
				Timeout: 3 * time.Second, MaxOutputTokens: 500, MaxConcurrentRequests: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			stream, err := m.Stream(context.Background(), []*schema.AgenticMessage{schema.UserAgenticMessage("stream first")})
			if err != nil {
				t.Fatal(err)
			}
			for {
				_, err = stream.Recv()
				if err == nil {
					continue
				}
				if err != io.EOF {
					t.Fatalf("read model stream: %v", err)
				}
				break
			}
			stream.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if _, err := m.Generate(ctx, []*schema.AgenticMessage{schema.UserAgenticMessage("after stream")}); err != nil {
				t.Fatalf("request after completed stream did not get the released slot: %v", err)
			}
			if calls != 2 {
				t.Fatalf("endpoint request count = %d, want 2", calls)
			}
		})
	}
}

func waitForEndpointWaiters(t *testing.T, gate *endpointGate, count int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		gate.mu.Lock()
		got := len(gate.waiting)
		gate.mu.Unlock()
		if got >= count {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("endpoint has fewer than %d queued waiters", count)
}

func writePriorityResponse(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if strings.HasSuffix(r.URL.Path, "/responses") {
		_, err := fmt.Fprint(w, `{"id":"resp_priority","object":"response","status":"completed","model":"fixture-model","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
		if err != nil {
			t.Errorf("write responses result: %v", err)
		}
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": "chatcmpl_priority", "object": "chat.completion", "created": 1, "model": "fixture-model",
		"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
		"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
	})
}

func writePriorityStream(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, ok := w.(http.Flusher)
	if !ok {
		t.Fatal("response writer does not support streaming")
	}
	send := func(event string, fields map[string]any) {
		fields["type"] = event
		encoded, err := json.Marshal(fields)
		if err != nil {
			t.Errorf("encode stream event: %v", err)
			return
		}
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, encoded)
		flusher.Flush()
	}
	if strings.HasSuffix(r.URL.Path, "/responses") {
		send("response.output_text.delta", map[string]any{"output_index": 0, "content_index": 0, "item_id": "msg_1", "delta": "ok"})
		send("response.completed", map[string]any{"response": map[string]any{
			"id": "resp_stream", "object": "response", "status": "completed", "model": "fixture-model",
			"output": []any{map[string]any{"type": "message", "id": "msg_1", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "ok"}}}},
			"usage":  map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
		}})
		return
	}
	chunks := []map[string]any{
		{"id": "chatcmpl_stream", "object": "chat.completion.chunk", "created": 1, "model": "fixture-model", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": nil}}},
		{"id": "chatcmpl_stream", "object": "chat.completion.chunk", "created": 1, "model": "fixture-model", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}},
	}
	for _, chunk := range chunks {
		encoded, err := json.Marshal(chunk)
		if err != nil {
			t.Errorf("encode chat stream chunk: %v", err)
			return
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		flusher.Flush()
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}
