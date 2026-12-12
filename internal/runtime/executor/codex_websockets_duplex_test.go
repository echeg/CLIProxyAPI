package executor

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCodexWebsocketContinuationUsageEffort(t *testing.T) {
	const high = `{"type":"configuration_update","reasoning":{"effort":"high"}},`
	const low = `{"type":"configuration_update","reasoning":{"effort":"low"}},`
	const formatOnly = `{"type":"configuration_update","text":{"format":{"type":"text"}}},`
	type turnCase struct{ parent, baseline, update, want string }
	turns := []turnCase{
		{"", "xhigh", "", "xhigh"},
		{"r0", "xhigh", high, "high"},
		{"r1", "xhigh", "", "high"},
		{"r2", "xhigh", low, "low"},
		{"r3", "xhigh", "", "low"},
		{"r4", "xhigh", high, "high"},
		{"r4", "xhigh", formatOnly, "low"},
		{"r6", "xhigh", "", "low"},
		{"r0", "medium", "", "medium"},
		{"r5", "xhigh", "", "high"},
		{"", "xhigh", "", "xhigh"},
		{"missing", "medium", "", "medium"},
	}
	// Revisit a branch older than the duplex settings window.
	for range 17 {
		turns = append(turns, turnCase{"r5", "xhigh", "", "high"})
	}
	turns = append(turns, turnCase{"r3", "xhigh", "", "low"})
	for _, mode := range []string{"stream", "buffered", "duplex", "execute", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() {
					if errClose := conn.Close(); errClose != nil {
						t.Error(errClose)
					}
				}()
				for i, turn := range turns {
					_, body, errRead := conn.ReadMessage()
					if errRead != nil {
						t.Error(errRead)
						return
					}
					first := ojson.GetBytes(body, "input.0")
					var update string
					if first.Get("type").String() == "configuration_update" {
						update = first.Raw + ","
					}
					if ojson.GetBytes(body, "reasoning.effort").String() != turn.baseline ||
						ojson.GetBytes(body, "previous_response_id").String() != turn.parent || update != turn.update {
						t.Errorf("r%d: unexpected upstream request: %s", i, body)
					}
					for _, event := range []string{"response.created", "response.completed"} {
						frame := fmt.Sprintf(`{"type":%q,"response":{"id":"r%d","reasoning":{"effort":%q},"output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`, event, i, turn.baseline)
						if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(frame)); errWrite != nil {
							t.Error(errWrite)
							return
						}
					}
				}
				_, _, _ = conn.ReadMessage()
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ctx = coreusage.WithRequestedModelAlias(core.WithDownstreamWebsocket(ctx), t.Name())
			capture := &codexResponseModelUsageCapture{alias: t.Name(), records: make(chan coreusage.Record, 1)}
			coreusage.RegisterNamedPlugin(t.Name(), capture)
			t.Cleanup(func() { coreusage.RegisterNamedPlugin(t.Name(), codexResponseModelNoopUsagePlugin{}) })
			input := make(chan core.WebsocketInput, 1)
			duplex := mode == "duplex" || mode == "mixed"
			if duplex {
				ctx = core.WithWebsocketInput(ctx, input)
			}
			exec := NewCodexWebsocketsExecutor(&config.Config{Codex: config.CodexConfig{ResponseSteering: duplex, StreamBootstrapBuffering: mode == "buffered"}})
			exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
			defer exec.CloseExecutionSession(t.Name())
			auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "codex", Attributes: map[string]string{"base_url": server.URL, "websockets": "true"}, Metadata: map[string]any{"access_token": "test"}}
			opts := core.Options{SourceFormat: sdktranslator.FromString("codex"), Metadata: map[string]any{core.ExecutionSessionMetadataKey: t.Name()}}
			var result *core.StreamResult
			for i, turn := range turns {
				parent := ""
				if turn.parent != "" {
					parent = fmt.Sprintf(`"previous_response_id":%q,`, turn.parent)
				}
				body := fmt.Sprintf(`{"type":"response.create","model":"gpt-6-astra",%s"reasoning":{"effort":%q},"input":[%s{"role":"user","content":"turn %d"}]}`, parent, turn.baseline, turn.update, i)
				req := core.Request{Model: "gpt-6-astra", Payload: []byte(body)}
				switch {
				case mode == "execute" || (mode == "mixed" && i < 2):
					if _, errExecute := exec.Execute(ctx, auth, req, opts); errExecute != nil {
						t.Fatal(errExecute)
					}
				case duplex && result != nil:
					input <- core.WebsocketInput{Payload: req.Payload}
				default:
					var err error
					result, err = exec.ExecuteStream(ctx, auth, req, opts)
					if err != nil {
						t.Fatal(err)
					}
				}
				if result != nil {
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							t.Fatal(chunk.Err)
						}
						if duplex && ojson.GetBytes(chunk.Payload, "type").String() == "response.completed" {
							break
						}
					}
				}
				if got := capture.await(t).ReasoningEffort; got != turn.want {
					t.Errorf("r%d usage effort = %q, want %q", i, got, turn.want)
				}
			}
			if duplex {
				cancel()
				for range result.Chunks {
				}
				return
			}

			// Force a terminal write failure after selecting the original connection.
			testWebsocketWritePayloadHook = func(conn *websocket.Conn) {
				if errClose := conn.Close(); errClose != nil {
					t.Error(errClose)
				}
			}
			defer func() { testWebsocketWritePayloadHook = nil }()
			ctx = core.WithRequiredUpstreamWebsocket(ctx)
			req := core.Request{Model: "gpt-6-astra", Payload: []byte(`{"model":"gpt-6-astra","previous_response_id":"r5","reasoning":{"effort":"xhigh"},"input":[]}`)}
			var errWrite error
			if mode == "execute" {
				_, errWrite = exec.Execute(ctx, auth, req, opts)
			} else {
				_, errWrite = exec.ExecuteStream(ctx, auth, req, opts)
			}
			if errWrite == nil {
				t.Fatal("expected a write error")
			}
			if record := capture.await(t); !record.Failed || record.ReasoningEffort != "high" {
				t.Errorf("write failure: failed=%t effort=%q, want true, high", record.Failed, record.ReasoningEffort)
			}
		})
	}
}

// The upstream deliberately cannot finish the initial response until it reads
// steering. A serial request/response proxy deadlocks this test.
func TestCodexDuplexSteeringLifecycle(t *testing.T) {
	for _, boundary := range []string{"response.incomplete", "response.completed"} {
		t.Run(boundary, func(t *testing.T) {
			var connections atomic.Int32
			serverErrors := make(chan error, 1)
			serverDone := make(chan struct{})
			steer := []byte(`{"type":"response.steer","previous_response_id":"r1","input":[{"role":"user","content":[{"type":"input_text","text":"STEER_OK"}]}]}`)
			accepted := []byte(`{"type":"response.steer.accepted","sequence_number":2,"steer":{"id":"s1","previous_response_id":"r1"}}`)
			pending := []byte(`{"type":"response.steer.pending","sequence_number":8,"steer":{"id":"s2","previous_response_id":"r2"},"reason":"waiting_for_required_input","required_input":[{"type":"function_call_output","call_id":"c1","name":"lookup"}]}`)
			failed := []byte(`{"type":"response.steer.failed","sequence_number":14,"steer":{"id":"s3","previous_response_id":"missing","input":"recover me"},"error":{"code":"response_not_found","message":"missing response"}}`)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(serverDone)
				connections.Add(1)
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					serverErrors <- err
					return
				}
				defer func() { _ = conn.Close() }()
				// Timeouts are test failure bounds only; no production network deadline is added.
				_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
				read := func() []byte {
					_, b, err := conn.ReadMessage()
					if err != nil {
						t.Errorf("upstream read: %v", err)
					}
					return b
				}
				write := func(b []byte) {
					if err := conn.WriteMessage(websocket.TextMessage, b); err != nil {
						t.Errorf("upstream write: %v", err)
					}
				}
				first := read()
				if ojson.GetBytes(first, "type").String() != "response.create" {
					t.Errorf("initial create: %s", first)
				}
				write([]byte(`{"type":"response.created","response":{"id":"r1","output":[]}}`))
				if got := read(); !bytes.Equal(got, steer) {
					t.Errorf("steer transformed: %s", got)
				}
				write(accepted)
				write([]byte(fmt.Sprintf(`{"type":%q,"response":{"id":"r1","output":[],"incomplete_details":{"reason":"steered"}}}`, boundary)))
				write([]byte(`{"type":"response.created","response":{"id":"r2","output":[]}}`))
				got := read()
				if ojson.GetBytes(got, "type").String() != "response.steer" {
					t.Errorf("second control: %s", got)
				}
				write([]byte(`{"type":"response.steer.accepted","steer":{"id":"s2","previous_response_id":"r2"}}`))
				write([]byte(`{"type":"response.completed","response":{"id":"r2","output":[{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"}]}}`))
				write(pending)
				got = read()
				if ojson.GetBytes(got, "type").String() != "response.create" || ojson.GetBytes(got, "previous_response_id").String() != "r2" || ojson.GetBytes(got, "input.0.call_id").String() != "c1" {
					t.Errorf("tool continuation: %s", got)
				}
				if ojson.GetBytes(got, "instructions").String() != "New settings" {
					t.Errorf("explicit settings not applied: %s", got)
				}
				write([]byte(`{"type":"response.created","response":{"id":"r3","output":[]}}`))
				write([]byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"STEER_OK"}]}}`))
				write([]byte(`{"type":"response.completed","response":{"id":"r3","output":[]}}`))
				// Idle steering must also reach the same live upstream connection.
				got = read()
				if ojson.GetBytes(got, "previous_response_id").String() != "missing" {
					t.Errorf("idle control missing: %s", got)
				}
				write(failed)
				// Keep the socket alive until the client closes it; no automatic replay.
				_, _, _ = conn.ReadMessage()
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			input := make(chan core.WebsocketInput, 8)
			ctx = core.WithWebsocketInput(core.WithDownstreamWebsocket(ctx), input)
			ctx = coreusage.WithRequestedModelAlias(ctx, t.Name())
			ctx = coreusage.WithHomeSelection(ctx, coreusage.HomeSelection{Model: "home-route"})
			capture := &codexResponseModelUsageCapture{alias: t.Name(), records: make(chan coreusage.Record, 8)}
			coreusage.RegisterNamedPlugin(t.Name(), capture)
			t.Cleanup(func() { coreusage.RegisterNamedPlugin(t.Name(), codexResponseModelNoopUsagePlugin{}) })
			exec := NewCodexWebsocketsExecutor(&config.Config{Codex: config.CodexConfig{ResponseSteering: true}})
			exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
			auth := &cliproxyauth.Auth{ID: "A", Provider: "codex", Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL, "websockets": "true"}}
			req := core.Request{Model: "gpt-6-astra", Payload: []byte(`{"model":"gpt-6-astra","input":[],"instructions":"Initial settings"}`)}
			opts := core.Options{SourceFormat: sdktranslator.FromString("codex"), Metadata: map[string]any{core.ExecutionSessionMetadataKey: "duplex-test"}}
			result, err := exec.ExecuteStream(ctx, auth, req, opts)
			if err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for !seen["failed"] {
				select {
				case chunk, ok := <-result.Chunks:
					if !ok {
						t.Fatal("stream ended before all responses")
					}
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
					event := ojson.GetBytes(chunk.Payload, "type").String()
					id := ojson.GetBytes(chunk.Payload, "response.id").String()
					switch {
					case event == "response.created" && id == "r1":
						input <- core.WebsocketInput{Payload: steer}
					case event == "response.steer.accepted" && ojson.GetBytes(chunk.Payload, "steer.id").String() == "s1":
						if !bytes.Equal(chunk.Payload, accepted) {
							t.Fatal("accepted event changed")
						}
						seen["accepted"] = true
					case event == boundary && id == "r1":
						seen["boundary"] = true
					case event == "response.created" && id == "r2":
						input <- core.WebsocketInput{Payload: []byte(`{"type":"response.steer","previous_response_id":"r2","input":"Use tool result"}`)}
					case event == "response.steer.pending":
						if !bytes.Equal(chunk.Payload, pending) {
							t.Fatal("pending event changed")
						}
						seen["pending"] = true
						input <- core.WebsocketInput{Payload: []byte(`{"type":"response.create","previous_response_id":"r2","instructions":"New settings","input":[{"type":"function_call_output","call_id":"c1","output":"ok"}]}`)}
					case event == "response.completed" && id == "r3":
						if ojson.GetBytes(chunk.Payload, "response.output.0.content.0.text").String() != "STEER_OK" {
							t.Fatal("successor output missing or contaminated by preceding response")
						}
						seen["successor"] = true
						input <- core.WebsocketInput{Payload: []byte(`{"type":"response.steer","previous_response_id":"missing","input":"recover me"}`)}
					case event == "response.steer.failed":
						if !bytes.Equal(chunk.Payload, failed) {
							t.Fatal("failed input changed")
						}
						seen["failed"] = true
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			cancel()
			select {
			case <-serverDone:
			case <-time.After(3 * time.Second):
				t.Fatal("upstream did not close")
			}
			for range result.Chunks {
			}
			if connections.Load() != 1 {
				t.Fatalf("connections=%d", connections.Load())
			}
			ids := make(map[string]bool)
			for turn := range 3 {
				record := capture.await(t)
				if record.HomeSelection == nil || record.HomeSelection.Reused != (turn > 0) || record.HomeSelection.Model != "home-route" {
					t.Fatalf("turn %d accounting=%+v", turn, record.HomeSelection)
				}
				if ids[record.RequestID] {
					t.Fatal("duplex responses share an execution ID")
				}
				ids[record.RequestID] = true
			}
			for _, key := range []string{"accepted", "boundary", "pending", "successor", "failed"} {
				if !seen[key] {
					t.Fatalf("missing %s", key)
				}
			}
			select {
			case err := <-serverErrors:
				t.Fatal(err)
			default:
			}
		})
	}
}

func TestCodexDuplexSIWCSteerStripsConfigurationUpdates(t *testing.T) {
	captured := make(chan []byte, 1)
	serverDone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(serverDone)
		conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade websocket: %v", errUpgrade)
			return
		}
		defer func() { _ = conn.Close() }()
		// This deadline bounds test failures only.
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		_, first, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Errorf("read initial create: %v", errRead)
			return
		}
		if ojson.GetBytes(first, "type").String() != "response.create" {
			t.Errorf("initial create: %s", first)
		}
		if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"r1","output":[]}}`)); errWrite != nil {
			t.Errorf("write response.created: %v", errWrite)
			return
		}
		_, steer, errSteer := conn.ReadMessage()
		if errSteer != nil {
			t.Errorf("read steer: %v", errSteer)
			return
		}
		captured <- steer
		for _, event := range []string{
			`{"type":"response.steer.accepted","steer":{"id":"s1","previous_response_id":"r1"}}`,
			`{"type":"response.completed","response":{"id":"r1","output":[]}}`,
		} {
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(event)); errWrite != nil {
				t.Errorf("write event: %v", errWrite)
				return
			}
		}
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	input := make(chan core.WebsocketInput, 1)
	ctx = core.WithWebsocketInput(core.WithDownstreamWebsocket(ctx), input)
	exec := NewCodexWebsocketsExecutor(&config.Config{Codex: config.CodexConfig{ResponseSteering: true}})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	req := core.Request{
		Model:   "gpt-6-astra",
		Payload: []byte(`{"model":"gpt-6-astra","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],"instructions":"Initial settings"}`),
	}
	opts := core.Options{SourceFormat: sdktranslator.FromString("codex"), Metadata: map[string]any{core.ExecutionSessionMetadataKey: "duplex-siwc-steer"}}
	result, err := exec.ExecuteStream(ctx, codexSIWCAuthForUpdateTest(server.URL), req, opts)
	if err != nil {
		t.Fatal(err)
	}

	completed := false
	for !completed {
		select {
		case chunk, ok := <-result.Chunks:
			if !ok {
				t.Fatal("stream ended before response.completed")
			}
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
			event := ojson.GetBytes(chunk.Payload, "type").String()
			id := ojson.GetBytes(chunk.Payload, "response.id").String()
			if event == "response.created" && id == "r1" {
				input <- core.WebsocketInput{Payload: []byte(`{"type":"response.steer","previous_response_id":"r1","input":[{"type":"configuration_update","reasoning":{"effort":"high"}},{"role":"user","content":[{"type":"input_text","text":"STEER_OK"}]}]}`)}
			}
			completed = event == "response.completed" && id == "r1"
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	cancel()
	for range result.Chunks {
	}
	select {
	case <-serverDone:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream did not close")
	}

	select {
	case got := <-captured:
		if ojson.GetBytes(got, "type").String() != "response.steer" || ojson.GetBytes(got, "previous_response_id").String() != "r1" {
			t.Fatalf("steer routing changed: %s", got)
		}
		items := ojson.GetBytes(got, "input").Array()
		if len(items) != 1 || items[0].Get("role").String() != "user" || items[0].Get("content.0.text").String() != "STEER_OK" {
			t.Fatalf("steer input must contain only the user message: %s", got)
		}
		if ojson.GetBytes(got, "reasoning").Exists() {
			t.Fatalf("steer must not promote reasoning: %s", got)
		}
		if ojson.GetBytes(got, "store").Exists() || ojson.GetBytes(got, "stream").Exists() {
			t.Fatalf("steer must not inherit response.create defaults: %s", got)
		}
	default:
		t.Fatal("upstream steer was not captured")
	}
}

func TestCodexDuplexAppendInheritsContextAndInstructions(t *testing.T) {
	serverDone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(serverDone)
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))

		// 1. Read initial create
		_, first, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("read first create: %v", err)
			return
		}
		if ojson.GetBytes(first, "instructions").String() != "Initial system instructions" {
			t.Errorf("first instructions = %q", ojson.GetBytes(first, "instructions").String())
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp-1","output":[]}}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-1","output":[]}}`))

		// 2. Read subsequent append (which client sent omitting previous_response_id, model, and instructions)
		_, second, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("read second create (from append): %v", err)
			return
		}
		if got := ojson.GetBytes(second, "type").String(); got != "response.create" {
			t.Errorf("second type = %q, want response.create", got)
		}
		if got := ojson.GetBytes(second, "previous_response_id").String(); got != "resp-1" {
			t.Errorf("second previous_response_id = %q, want resp-1", got)
		}
		if got := ojson.GetBytes(second, "model").String(); got != "gpt-6-astra" {
			t.Errorf("second model = %q, want gpt-6-astra", got)
		}
		if got := ojson.GetBytes(second, "instructions").String(); got != "Initial system instructions" {
			t.Errorf("second instructions = %q, want 'Initial system instructions'", got)
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp-2","output":[]}}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-2","output":[]}}`))
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	input := make(chan core.WebsocketInput, 4)
	ctx = core.WithWebsocketInput(core.WithDownstreamWebsocket(ctx), input)

	exec := NewCodexWebsocketsExecutor(&config.Config{Codex: config.CodexConfig{ResponseSteering: true}})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	auth := &cliproxyauth.Auth{ID: "append-test-auth", Provider: "codex", Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL, "websockets": "true"}}
	req := core.Request{
		Model:   "gpt-6-astra",
		Payload: []byte(`{"model":"gpt-6-astra","input":[{"role":"user","content":"turn 1"}],"instructions":"Initial system instructions"}`),
	}
	opts := core.Options{SourceFormat: sdktranslator.FromString("codex"), Metadata: map[string]any{core.ExecutionSessionMetadataKey: "append-test"}}

	result, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}

	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		eventType := ojson.GetBytes(chunk.Payload, "type").String()
		eventID := ojson.GetBytes(chunk.Payload, "response.id").String()
		if eventType == "response.completed" && eventID == "resp-1" {
			// Client sends response.append omitting previous_response_id, model, instructions
			appendPayload := []byte(`{"type":"response.append","input":[{"role":"user","content":"turn 2"}]}`)
			input <- core.WebsocketInput{Payload: appendPayload}
		}
		if eventType == "response.completed" && eventID == "resp-2" {
			cancel()
			break
		}
	}

	select {
	case <-serverDone:
	case <-time.After(3 * time.Second):
		t.Fatal("server did not finish")
	}
}

func TestCodexDuplexStandaloneCreateDoesNotInheritParentID(t *testing.T) {
	serverDone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(serverDone)
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))

		// 1. Read first create
		_, _, err = conn.ReadMessage()
		if err != nil {
			t.Errorf("read first create: %v", err)
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp-1","output":[]}}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-1","output":[]}}`))

		// 2. Read second create (standalone / full history replacement without previous_response_id)
		_, second, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("read second create: %v", err)
			return
		}
		if got := ojson.GetBytes(second, "type").String(); got != "response.create" {
			t.Errorf("second type = %q, want response.create", got)
		}
		if ojson.GetBytes(second, "previous_response_id").Exists() {
			t.Errorf("standalone create must not gain previous_response_id: %s", second)
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp-2","output":[]}}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-2","output":[]}}`))
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	input := make(chan core.WebsocketInput, 4)
	ctx = core.WithWebsocketInput(core.WithDownstreamWebsocket(ctx), input)

	exec := NewCodexWebsocketsExecutor(&config.Config{Codex: config.CodexConfig{ResponseSteering: true}})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	auth := &cliproxyauth.Auth{ID: "standalone-create-test", Provider: "codex", Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL, "websockets": "true"}}
	req := core.Request{
		Model:   "gpt-6-astra",
		Payload: []byte(`{"model":"gpt-6-astra","input":[{"role":"user","content":"turn 1"}]}`),
	}
	opts := core.Options{SourceFormat: sdktranslator.FromString("codex"), Metadata: map[string]any{core.ExecutionSessionMetadataKey: "standalone-test"}}

	result, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}

	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		eventType := ojson.GetBytes(chunk.Payload, "type").String()
		eventID := ojson.GetBytes(chunk.Payload, "response.id").String()
		if eventType == "response.completed" && eventID == "resp-1" {
			// Client sends standalone response.create without previous_response_id
			standalonePayload := []byte(`{"type":"response.create","model":"gpt-6-astra","input":[{"role":"user","content":"turn 2 standalone"}]}`)
			input <- core.WebsocketInput{Payload: standalonePayload}
		}
		if eventType == "response.completed" && eventID == "resp-2" {
			cancel()
			break
		}
	}

	select {
	case <-serverDone:
	case <-time.After(3 * time.Second):
		t.Fatal("server did not finish")
	}
}

func TestCodexDuplexQueuedCreateDoesNotBlockSubsequentSteer(t *testing.T) {
	serverDone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(serverDone)
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))

		// 1. Read first create
		_, first, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("read first create: %v", err)
			return
		}
		if ojson.GetBytes(first, "type").String() != "response.create" {
			t.Errorf("expected response.create: %s", first)
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"r1","output":[]}}`))

		// Read first steer for r1
		_, steer1, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("read steer1: %v", err)
			return
		}
		if ojson.GetBytes(steer1, "type").String() != "response.steer" {
			t.Errorf("expected response.steer: %s", steer1)
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.steer.accepted","steer":{"id":"s1","previous_response_id":"r1"}}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.incomplete","response":{"id":"r1","output":[],"incomplete_details":{"reason":"steered"}}}`))

		// Emit automatic successor (sets automaticActive = true)
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"auto-1","previous_response_id":"r1","output":[]}}`))

		// Client will send next create (blocked by automaticActive) followed by steer for auto-1.
		// Upstream expects steering to arrive NEXT, proving create did not block the steer!
		_, steerFrame, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("read steer: %v", err)
			return
		}
		if got := ojson.GetBytes(steerFrame, "type").String(); got != "response.steer" {
			t.Errorf("expected response.steer to arrive before blocked create, got: %s", steerFrame)
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.steer.accepted","steer":{"id":"s2","previous_response_id":"auto-1"}}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"auto-1","output":[]}}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"auto-2","previous_response_id":"auto-1","output":[]}}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"auto-2","output":[]}}`))

		// Now that automatic successor is completed, the queued create is delivered to upstream
		_, nextCreate, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("read queued create: %v", err)
			return
		}
		if got := ojson.GetBytes(nextCreate, "type").String(); got != "response.create" {
			t.Errorf("queued create type = %q, want response.create", got)
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"r2","output":[]}}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"r2","output":[]}}`))
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	input := make(chan core.WebsocketInput, 8)
	ctx = core.WithWebsocketInput(core.WithDownstreamWebsocket(ctx), input)

	exec := NewCodexWebsocketsExecutor(&config.Config{Codex: config.CodexConfig{ResponseSteering: true}})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	auth := &cliproxyauth.Auth{ID: "steer-blocking-test", Provider: "codex", Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL, "websockets": "true"}}
	req := core.Request{
		Model:   "gpt-6-astra",
		Payload: []byte(`{"model":"gpt-6-astra","input":[{"role":"user","content":"start"}]}`),
	}
	opts := core.Options{SourceFormat: sdktranslator.FromString("codex"), Metadata: map[string]any{core.ExecutionSessionMetadataKey: "steer-block-test"}}

	result, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}

	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		eventType := ojson.GetBytes(chunk.Payload, "type").String()
		eventID := ojson.GetBytes(chunk.Payload, "response.id").String()
		if eventType == "response.created" && eventID == "r1" {
			input <- core.WebsocketInput{Payload: []byte(`{"type":"response.steer","previous_response_id":"r1","input":"steer 1"}`)}
		}
		if eventType == "response.created" && eventID == "auto-1" {
			// During automatic successor generation, send a create first, followed by steer:
			input <- core.WebsocketInput{Payload: []byte(`{"type":"response.create","model":"gpt-6-astra","previous_response_id":"auto-1","input":[{"role":"user","content":"queued next"}]}`)}
			input <- core.WebsocketInput{Payload: []byte(`{"type":"response.steer","previous_response_id":"auto-1","input":"steer 2 in flight"}`)}
		}
		if eventType == "response.completed" && eventID == "r2" {
			cancel()
			break
		}
	}

	select {
	case <-serverDone:
	case <-time.After(3 * time.Second):
		t.Fatal("server did not finish")
	}
}

func TestCodexDuplexNativeAliasContinuationUsesRealModel(t *testing.T) {
	frames := make(chan []byte, 3)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Error(errUpgrade)
			return
		}
		defer func() {
			if errClose := c.Close(); errClose != nil {
				t.Errorf("close upstream websocket: %v", errClose)
			}
		}()
		for i := 0; i < 3; i++ {
			_, frame, errRead := c.ReadMessage()
			if errRead != nil {
				return
			}
			frames <- frame
			for _, payload := range []string{`{"type":"response.created","response":{"id":"r1"}}`, `{"type":"response.completed","response":{"id":"r1","output":[]}}`} {
				if errWrite := c.WriteMessage(websocket.TextMessage, []byte(payload)); errWrite != nil {
					t.Error(errWrite)
					return
				}
			}
		}
		_, _, _ = c.ReadMessage()
	}))
	defer upstream.Close()
	cfg := &config.Config{CodexKey: []config.CodexKey{{APIKey: "test-key", BaseURL: upstream.URL, Models: []config.CodexModel{{Name: "real-model", IsCompat: false}}}}}
	cfg.Codex.ResponseSteering = true
	cfg.CodexResponseSteering = true
	exec := NewCodexWebsocketsExecutor(cfg)
	defer exec.CloseExecutionSession("native-alias-session")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	input := make(chan core.WebsocketInput, 1)
	ctx = core.WithWebsocketInput(core.WithDownstreamWebsocket(ctx), input)
	stream, errStream := exec.ExecuteStream(ctx, &cliproxyauth.Auth{ID: "native-alias-account", Provider: "codex", Attributes: map[string]string{"api_key": "test-key", "base_url": upstream.URL, "websockets": "true"}}, core.Request{Model: "real-model", Payload: []byte(`{"model":"client-alias","input":[]}`)}, core.Options{SourceFormat: sdktranslator.FromString("codex"), Metadata: map[string]any{core.ExecutionSessionMetadataKey: "native-alias-session"}})
	if errStream != nil {
		t.Fatal(errStream)
	}
	for turn := 0; turn < 3; turn++ {
		for {
			chunk, ok := <-stream.Chunks
			if !ok || chunk.Err != nil {
				t.Fatalf("turn %d stream closed or failed: %v", turn, chunk.Err)
			}
			if ojson.GetBytes(chunk.Payload, "type").String() == "response.completed" {
				break
			}
		}
		frame := <-frames
		if got := ojson.GetBytes(frame, "model").String(); got != "real-model" {
			t.Fatalf("turn %d model = %q, want real-model; frame=%s", turn, got, frame)
		}
		if turn == 0 {
			input <- core.WebsocketInput{Payload: []byte(`{"type":"response.create","model":"client-alias","previous_response_id":"r1","input":"follow up"}`)}
		} else if turn == 1 {
			input <- core.WebsocketInput{Payload: []byte(`{"type":"response.create","previous_response_id":"r1","input":"follow up again"}`)}
		}
	}
}

// codexDuplexTierStart opens the duplex stream of runCodexDuplexTierSession.
type codexDuplexTierStart func(ctx context.Context, exec *CodexWebsocketsExecutor, auth *cliproxyauth.Auth, req core.Request, opts core.Options) (*core.StreamResult, error)

// runCodexDuplexTierSession drives a duplex session against an upstream that
// answers each response.create or response.steer frame and records every frame
// it reads. With holdFirst the first response stays open until a steer
// arrives. onEvent sends client frames and reports when the session is done.
// A nil start calls the executor directly.
func runCodexDuplexTierSession(t *testing.T, cfg *config.Config, initial []byte, holdFirst bool, start codexDuplexTierStart, onEvent func(event, id string, input chan<- core.WebsocketInput) bool) [][]byte {
	t.Helper()
	frames := make(chan []byte, 8)
	serverDone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(serverDone)
		conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade websocket: %v", errUpgrade)
			return
		}
		defer func() { _ = conn.Close() }()
		// This deadline bounds test failures only.
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		created := 0
		for {
			_, frame, errRead := conn.ReadMessage()
			if errRead != nil {
				return
			}
			frames <- frame
			var events []string
			switch ojson.GetBytes(frame, "type").String() {
			case "response.create":
				created++
				id := fmt.Sprintf("r%d", created)
				events = append(events,
					`{"type":"response.created","response":{"id":"`+id+`","output":[]}}`,
					`{"type":"response.completed","response":{"id":"`+id+`","output":[]}}`)
				if holdFirst && created == 1 {
					// Steering needs an open response; completion follows the steer.
					events = events[:1]
				}
			case "response.steer":
				events = append(events,
					`{"type":"response.steer.accepted","steer":{"id":"s1","previous_response_id":"r1"}}`,
					`{"type":"response.completed","response":{"id":"r1","output":[]}}`)
			}
			for _, event := range events {
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(event)); errWrite != nil {
					t.Errorf("write event: %v", errWrite)
					return
				}
			}
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	input := make(chan core.WebsocketInput, 4)
	ctx = core.WithWebsocketInput(core.WithDownstreamWebsocket(ctx), input)
	exec := NewCodexWebsocketsExecutor(cfg)
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	auth := codexOAuthTestAuth(server.URL)
	auth.ID = "codex-duplex-tier"
	req := core.Request{Model: tierFixtureUltraModel, Payload: initial}
	opts := core.Options{SourceFormat: sdktranslator.FromString("codex"), Metadata: map[string]any{core.ExecutionSessionMetadataKey: "duplex-tier"}}
	if start == nil {
		start = func(ctx context.Context, exec *CodexWebsocketsExecutor, auth *cliproxyauth.Auth, req core.Request, opts core.Options) (*core.StreamResult, error) {
			return exec.ExecuteStream(ctx, auth, req, opts)
		}
	}
	result, err := start(ctx, exec, auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	for done := false; !done; {
		select {
		case chunk, ok := <-result.Chunks:
			if !ok {
				t.Fatal("stream ended before the session finished")
			}
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
			done = onEvent(ojson.GetBytes(chunk.Payload, "type").String(), ojson.GetBytes(chunk.Payload, "response.id").String(), input)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	cancel()
	for range result.Chunks {
	}
	select {
	case <-serverDone:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream did not close")
	}
	close(frames)
	var got [][]byte
	for frame := range frames {
		got = append(got, frame)
	}
	return got
}

func codexDuplexTierConfig(speed string, ignoreClientTier bool) *config.Config {
	cfg := codexSpeedTestConfig(speed, ignoreClientTier)
	cfg.Codex.ResponseSteering = true
	return cfg
}

// codexDuplexTierTurns runs a duplex session of two response.create turns that
// both carry clientTier (none when empty) and returns the upstream frames.
func codexDuplexTierTurns(t *testing.T, cfg *config.Config, clientTier string) [][]byte {
	t.Helper()
	tierField := ""
	if clientTier != "" {
		tierField = `"service_tier":"` + clientTier + `",`
	}
	initial := []byte(`{"model":"gpt-fixture-ultrafast",` + tierField + `"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"turn 1"}]}]}`)
	frames := runCodexDuplexTierSession(t, cfg, initial, false, nil, func(event, id string, input chan<- core.WebsocketInput) bool {
		if event != "response.completed" {
			return false
		}
		if id == "r1" {
			input <- core.WebsocketInput{Payload: []byte(`{"type":"response.create","model":"gpt-fixture-ultrafast","previous_response_id":"r1",` + tierField + `"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"turn 2"}]}]}`)}
			return false
		}
		return id == "r2"
	})
	if len(frames) != 2 {
		t.Fatalf("upstream frames = %d, want 2: %q", len(frames), frames)
	}
	for i, frame := range frames {
		if got := ojson.GetBytes(frame, "type").String(); got != "response.create" {
			t.Fatalf("frame %d type = %q, want response.create: %s", i, got, frame)
		}
	}
	return frames
}

// The first turn and the follow-up turn of a duplex session follow the profile:
// the client tier is removed under ignore-client-tier, kept without it, and a
// turn without a tier gets the profile speed.
func TestCodexDuplexProfileTierOnCreateTurns(t *testing.T) {
	useCodexServiceTierFixture(t)
	for _, tc := range []struct {
		name             string
		speed            string
		ignoreClientTier bool
		clientTier       string
		wantTier         string
	}{
		{name: "client tier removed under the flag", speed: config.CodexSpeedStandard, ignoreClientTier: true, clientTier: "priority"},
		{name: "client tier kept without the flag", speed: config.CodexSpeedStandard, clientTier: "priority", wantTier: "priority"},
		{name: "profile speed fills a missing tier", speed: config.CodexSpeedFast, wantTier: "priority"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := codexDuplexTierTurns(t, codexDuplexTierConfig(tc.speed, tc.ignoreClientTier), tc.clientTier)
			for _, frame := range frames {
				assertCapturedServiceTier(t, ojson.GetBytes(frame, "service_tier"), tc.wantTier)
			}
		})
	}
}

// response.steer frames lose the client tier only under ignore-client-tier and
// never get a tier from the profile speed. Payload rules run after the removal,
// so a configured tier still reaches the upstream steer frame.
func TestCodexDuplexSteerClientTier(t *testing.T) {
	useCodexServiceTierFixture(t)
	steerRule := []config.PayloadModelRule{{Name: "*", Match: []map[string]any{{"type": "response.steer"}}}}
	for _, tc := range []struct {
		name             string
		ignoreClientTier bool
		payload          config.PayloadConfig
		wantTier         string
	}{
		{name: "ignored", ignoreClientTier: true},
		{name: "respected", ignoreClientTier: false, wantTier: "ultrafast"},
		{name: "payload override wins over removal", ignoreClientTier: true, payload: config.PayloadConfig{Override: []config.PayloadRule{{Models: steerRule, Params: map[string]any{"service_tier": "flex"}}}}, wantTier: "flex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := codexDuplexTierConfig(config.CodexSpeedStandard, tc.ignoreClientTier)
			cfg.Payload = tc.payload
			initial := []byte(`{"model":"gpt-fixture-ultrafast","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
			frames := runCodexDuplexTierSession(t, cfg, initial, true, nil, func(event, id string, input chan<- core.WebsocketInput) bool {
				if event == "response.created" && id == "r1" {
					input <- core.WebsocketInput{Payload: []byte(`{"type":"response.steer","previous_response_id":"r1","service_tier":"ultrafast","input":[{"role":"user","content":[{"type":"input_text","text":"STEER_OK"}]}]}`)}
				}
				return event == "response.completed" && id == "r1"
			})
			if len(frames) != 2 || ojson.GetBytes(frames[1], "type").String() != "response.steer" {
				t.Fatalf("upstream frames = %q, want create then steer", frames)
			}
			if tier := ojson.GetBytes(frames[0], "service_tier"); tier.Exists() {
				t.Fatalf("create service_tier = %s, want none for speed standard", tier.Raw)
			}
			assertCapturedServiceTier(t, ojson.GetBytes(frames[1], "service_tier"), tc.wantTier)
		})
	}
}

// A duplex session started through the manager reads the key profile from its
// context on every frame and keeps that profile when the config changes
// mid-session. The executor config (standard, client tier respected) would keep
// the client's ultrafast everywhere.
func TestCodexDuplexKeyProfileThroughManager(t *testing.T) {
	useCodexServiceTierFixture(t)
	const clientKey = "sk-duplex-speed"
	managerConfig := func(speed string, ignoreClientTier bool) *config.Config {
		cfg := &config.Config{SDKConfig: config.SDKConfig{APIKeys: []string{clientKey}, DisableImageGeneration: config.DisableImageGenerationAll}}
		profile := &config.RoutingProfile{}
		profile.Providers.Codex.Speed = speed
		profile.Providers.Codex.IgnoreClientTier = ignoreClientTier
		cfg.Routing.KeyProfiles = map[string]*config.RoutingProfile{clientKey: profile}
		return cfg
	}
	// newManager returns a manager whose key profile is fast with ignore-client-tier.
	newManager := func() *cliproxyauth.Manager {
		m := cliproxyauth.NewManager(nil, nil, nil)
		m.SetConfig(managerConfig(config.CodexSpeedFast, true))
		return m
	}
	// throughManager runs the session for clientKey through m.
	throughManager := func(t *testing.T, m *cliproxyauth.Manager) codexDuplexTierStart {
		return func(ctx context.Context, exec *CodexWebsocketsExecutor, auth *cliproxyauth.Auth, req core.Request, opts core.Options) (*core.StreamResult, error) {
			m.RegisterExecutor(exec)
			auth.Status = cliproxyauth.StatusActive
			if _, errRegister := m.Register(context.Background(), auth); errRegister != nil {
				return nil, errRegister
			}
			registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: tierFixtureUltraModel}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
			ctx = context.WithValue(ctx, "gin", codexSpeedGinContext(clientKey).Value("gin"))
			return m.ExecuteStream(ctx, []string{"codex"}, req, opts)
		}
	}
	executorConfig := codexDuplexTierConfig(config.CodexSpeedStandard, false)
	initial := []byte(`{"model":"gpt-fixture-ultrafast","service_tier":"ultrafast","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"turn 1"}]}]}`)

	t.Run("follow-up turn keeps the starting profile", func(t *testing.T) {
		manager := newManager()
		frames := runCodexDuplexTierSession(t, executorConfig, initial, false, throughManager(t, manager), func(event, id string, input chan<- core.WebsocketInput) bool {
			if event != "response.completed" {
				return false
			}
			if id == "r1" {
				manager.SetConfig(managerConfig(config.CodexSpeedStandard, false))
				input <- core.WebsocketInput{Payload: []byte(`{"type":"response.create","model":"gpt-fixture-ultrafast","previous_response_id":"r1","service_tier":"ultrafast","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"turn 2"}]}]}`)}
				return false
			}
			return id == "r2"
		})
		if len(frames) != 2 {
			t.Fatalf("upstream frames = %d, want 2: %q", len(frames), frames)
		}
		for _, frame := range frames {
			assertCapturedServiceTier(t, ojson.GetBytes(frame, "service_tier"), "priority")
		}
	})

	t.Run("steer frame loses the client tier", func(t *testing.T) {
		frames := runCodexDuplexTierSession(t, executorConfig, initial, true, throughManager(t, newManager()), func(event, id string, input chan<- core.WebsocketInput) bool {
			if event == "response.created" && id == "r1" {
				input <- core.WebsocketInput{Payload: []byte(`{"type":"response.steer","previous_response_id":"r1","service_tier":"ultrafast","input":[{"role":"user","content":[{"type":"input_text","text":"STEER_OK"}]}]}`)}
			}
			return event == "response.completed" && id == "r1"
		})
		if len(frames) != 2 || ojson.GetBytes(frames[1], "type").String() != "response.steer" {
			t.Fatalf("upstream frames = %q, want create then steer", frames)
		}
		assertCapturedServiceTier(t, ojson.GetBytes(frames[0], "service_tier"), "priority")
		assertCapturedServiceTier(t, ojson.GetBytes(frames[1], "service_tier"), "")
	})
}
