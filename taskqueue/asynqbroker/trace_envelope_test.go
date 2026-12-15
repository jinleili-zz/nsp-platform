package asynqbroker

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/jinleili-zz/nsp-platform/logger"
	"github.com/jinleili-zz/nsp-platform/taskqueue"
	"github.com/jinleili-zz/nsp-platform/trace"
)

func TestWrapWithTrace_NoTraceInContext(t *testing.T) {
	payload := []byte(`{"task_id":"t1","resource_id":"r1"}`)
	ctx := context.Background()

	result := wrapWithTrace(ctx, payload, nil, nil)

	// Without trace, payload should be returned as-is.
	if string(result) != string(payload) {
		t.Errorf("expected original payload, got %s", result)
	}
}

func TestWrapWithTrace_WithReplyOnly(t *testing.T) {
	payload := []byte(`{"task":"reply"}`)

	result := wrapWithTrace(context.Background(), payload, &taskqueue.ReplySpec{Queue: "callback-q"}, nil)

	var env taskEnvelope
	if err := json.Unmarshal(result, &env); err != nil {
		t.Fatalf("failed to unmarshal envelope: %v", err)
	}
	if env.ReplyTo == nil {
		t.Fatal("expected reply envelope field")
	}

	var reply taskqueue.ReplySpec
	if err := json.Unmarshal(*env.ReplyTo, &reply); err != nil {
		t.Fatalf("failed to unmarshal reply: %v", err)
	}
	if reply.Queue != "callback-q" {
		t.Fatalf("unexpected reply queue: %s", reply.Queue)
	}
}

func TestWrapWithTrace_WithMetadataOnly(t *testing.T) {
	payload := []byte(`{"task":"meta"}`)
	metadata := map[string]string{"tenant": "acme"}

	result := wrapWithTrace(context.Background(), payload, nil, metadata)

	var env taskEnvelope
	if err := json.Unmarshal(result, &env); err != nil {
		t.Fatalf("failed to unmarshal envelope: %v", err)
	}
	if !reflect.DeepEqual(env.Meta, metadata) {
		t.Fatalf("unexpected metadata: %#v", env.Meta)
	}
}

func TestWrapWithTrace_WithNonJSONPayloadPreservesEnvelopeFields(t *testing.T) {
	payload := []byte("plain-text-payload")
	reply := &taskqueue.ReplySpec{Queue: "callback-q"}
	metadata := map[string]string{"tenant": "acme"}

	result := wrapWithTrace(context.Background(), payload, reply, metadata)
	if string(result) == string(payload) {
		t.Fatal("expected envelope payload, got raw payload")
	}

	decodedPayload, traceMeta, decodedReply, decodedMetadata := unwrapEnvelope(result)
	if string(decodedPayload) != string(payload) {
		t.Fatalf("unexpected payload after unwrap: %q", decodedPayload)
	}
	if traceMeta != nil {
		t.Fatalf("expected nil trace metadata, got %#v", traceMeta)
	}
	if decodedReply == nil || decodedReply.Queue != reply.Queue {
		t.Fatalf("unexpected reply after unwrap: %#v", decodedReply)
	}
	if !reflect.DeepEqual(decodedMetadata, metadata) {
		t.Fatalf("unexpected metadata after unwrap: %#v", decodedMetadata)
	}
}

func TestWrapWithTrace_WithTraceInContext(t *testing.T) {
	payload := []byte(`{"task_id":"t1","resource_id":"r1"}`)
	tc := &trace.TraceContext{
		TraceID:      "4bf92f3577b34da6a3ce929d0e0e4736",
		SpanId:       "00f067aa0ba902b7",
		ParentSpanId: "",
		InstanceId:   "test-instance",
		Sampled:      true,
	}
	ctx := trace.ContextWithTrace(context.Background(), tc)

	result := wrapWithTrace(ctx, payload, nil, nil)

	// Should be an envelope.
	var env taskEnvelope
	if err := json.Unmarshal(result, &env); err != nil {
		t.Fatalf("failed to unmarshal envelope: %v", err)
	}
	if env.Version != 1 {
		t.Errorf("expected Version=1, got %d", env.Version)
	}
	if env.TraceID != tc.TraceID {
		t.Errorf("expected TraceID=%s, got %s", tc.TraceID, env.TraceID)
	}
	if env.SpanID != tc.SpanId {
		t.Errorf("expected SpanID=%s, got %s", tc.SpanId, env.SpanID)
	}
	if !env.Sampled {
		t.Error("expected Sampled=true")
	}
	// Verify nested payload is intact.
	if string(env.Payload) != string(payload) {
		t.Errorf("expected original payload in envelope, got %s", env.Payload)
	}
}

func TestWrapWithTrace_SampledFalse(t *testing.T) {
	payload := []byte(`{"task_id":"t1"}`)
	tc := &trace.TraceContext{
		TraceID: "4bf92f3577b34da6a3ce929d0e0e4736",
		SpanId:  "00f067aa0ba902b7",
		Sampled: false,
	}
	ctx := trace.ContextWithTrace(context.Background(), tc)

	result := wrapWithTrace(ctx, payload, nil, nil)

	var env taskEnvelope
	if err := json.Unmarshal(result, &env); err != nil {
		t.Fatalf("failed to unmarshal envelope: %v", err)
	}
	if env.Sampled {
		t.Error("expected Sampled=false")
	}
}

func TestUnwrapEnvelope_ValidEnvelope(t *testing.T) {
	original := []byte(`{"task_id":"t1","resource_id":"r1"}`)
	envelope, _ := json.Marshal(taskEnvelope{
		Version: 1,
		TraceID: "4bf92f3577b34da6a3ce929d0e0e4736",
		SpanID:  "00f067aa0ba902b7",
		Sampled: true,
		Payload: original,
	})

	payload, traceMeta, reply, businessMeta := unwrapEnvelope(envelope)

	if string(payload) != string(original) {
		t.Errorf("expected original payload, got %s", payload)
	}
	if traceMeta == nil {
		t.Fatal("expected non-nil metadata")
	}
	if traceMeta["trace_id"] != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Errorf("unexpected trace_id: %s", traceMeta["trace_id"])
	}
	if traceMeta["span_id"] != "00f067aa0ba902b7" {
		t.Errorf("unexpected span_id: %s", traceMeta["span_id"])
	}
	if traceMeta["sampled"] != "1" {
		t.Errorf("expected sampled=1, got %s", traceMeta["sampled"])
	}
	if reply != nil {
		t.Fatalf("expected nil reply, got %#v", reply)
	}
	if len(businessMeta) != 0 {
		t.Fatalf("expected empty business metadata, got %#v", businessMeta)
	}
}

func TestUnwrapEnvelope_SampledFalse(t *testing.T) {
	original := []byte(`{"task_id":"t1"}`)
	envelope, _ := json.Marshal(taskEnvelope{
		Version: 1,
		TraceID: "4bf92f3577b34da6a3ce929d0e0e4736",
		SpanID:  "00f067aa0ba902b7",
		Sampled: false,
		Payload: original,
	})

	_, traceMeta, _, _ := unwrapEnvelope(envelope)

	if traceMeta["sampled"] != "0" {
		t.Errorf("expected sampled=0, got %s", traceMeta["sampled"])
	}
}

func TestUnwrapEnvelope_WithReplyAndMetadata(t *testing.T) {
	original := []byte(`{"task":"roundtrip"}`)
	replyJSON := json.RawMessage(`{"queue":"callback-q"}`)
	envelope, _ := json.Marshal(taskEnvelope{
		Version: 1,
		ReplyTo: &replyJSON,
		Meta: map[string]string{
			"tenant": "acme",
			"region": "cn",
		},
		Payload: original,
	})

	payload, traceMeta, reply, businessMeta := unwrapEnvelope(envelope)

	if string(payload) != string(original) {
		t.Fatalf("unexpected payload: %s", payload)
	}
	if traceMeta != nil {
		t.Fatalf("expected nil trace metadata, got %#v", traceMeta)
	}
	if reply == nil || reply.Queue != "callback-q" {
		t.Fatalf("unexpected reply: %#v", reply)
	}
	if !reflect.DeepEqual(businessMeta, map[string]string{"tenant": "acme", "region": "cn"}) {
		t.Fatalf("unexpected business metadata: %#v", businessMeta)
	}
}

func TestUnwrapEnvelope_LegacyPayload(t *testing.T) {
	// Legacy payload without envelope wrapping.
	legacy := []byte(`{"task_id":"t1","resource_id":"r1","task_params":"{}"}`)

	payload, traceMeta, reply, businessMeta := unwrapEnvelope(legacy)

	if string(payload) != string(legacy) {
		t.Errorf("expected legacy payload returned as-is, got %s", payload)
	}
	if traceMeta != nil {
		t.Errorf("expected nil trace metadata for legacy payload, got %v", traceMeta)
	}
	if reply != nil {
		t.Errorf("expected nil reply for legacy payload, got %#v", reply)
	}
	if len(businessMeta) != 0 {
		t.Errorf("expected empty business metadata for legacy payload, got %#v", businessMeta)
	}
}

func TestUnwrapEnvelope_RawJSONWithVersionField(t *testing.T) {
	raw := []byte(`{"_v":1,"name":"foo"}`)

	payload, traceMeta, reply, businessMeta := unwrapEnvelope(raw)

	if string(payload) != string(raw) {
		t.Fatalf("expected raw payload returned as-is, got %s", payload)
	}
	if traceMeta != nil {
		t.Fatalf("expected nil trace metadata for raw payload, got %#v", traceMeta)
	}
	if reply != nil {
		t.Fatalf("expected nil reply for raw payload, got %#v", reply)
	}
	if len(businessMeta) != 0 {
		t.Fatalf("expected empty business metadata for raw payload, got %#v", businessMeta)
	}
}

func TestUnwrapEnvelope_InvalidJSON(t *testing.T) {
	garbage := []byte(`not json at all`)

	payload, traceMeta, reply, businessMeta := unwrapEnvelope(garbage)

	if string(payload) != string(garbage) {
		t.Errorf("expected garbage returned as-is, got %s", payload)
	}
	if traceMeta != nil {
		t.Errorf("expected nil trace metadata for garbage, got %v", traceMeta)
	}
	if reply != nil {
		t.Errorf("expected nil reply for garbage, got %#v", reply)
	}
	if len(businessMeta) != 0 {
		t.Errorf("expected empty business metadata for garbage, got %#v", businessMeta)
	}
}

func TestUnwrapEnvelope_WrongVersion(t *testing.T) {
	data, _ := json.Marshal(map[string]interface{}{
		"_v":      99,
		"payload": "some data",
	})

	payload, traceMeta, reply, businessMeta := unwrapEnvelope(data)

	if string(payload) != string(data) {
		t.Errorf("expected original data returned for wrong version, got %s", payload)
	}
	if traceMeta != nil {
		t.Errorf("expected nil trace metadata for wrong version, got %v", traceMeta)
	}
	if reply != nil {
		t.Errorf("expected nil reply for wrong version, got %#v", reply)
	}
	if len(businessMeta) != 0 {
		t.Errorf("expected empty business metadata for wrong version, got %#v", businessMeta)
	}
}

func TestRoundTrip_WrapAndUnwrap(t *testing.T) {
	original := []byte(`{"task_id":"t1","resource_id":"r1","task_params":"{\"key\":\"value\"}"}`)
	tc := &trace.TraceContext{
		TraceID:      "4bf92f3577b34da6a3ce929d0e0e4736",
		SpanId:       "00f067aa0ba902b7",
		ParentSpanId: "1111111111111111",
		InstanceId:   "test-instance",
		Sampled:      true,
	}
	ctx := trace.ContextWithTrace(context.Background(), tc)

	replySpec := &taskqueue.ReplySpec{Queue: "callback-q"}
	metadata := map[string]string{"tenant": "acme"}
	wrapped := wrapWithTrace(ctx, original, replySpec, metadata)
	payload, traceMeta, reply, businessMeta := unwrapEnvelope(wrapped)

	if string(payload) != string(original) {
		t.Errorf("round-trip payload mismatch: got %s", payload)
	}
	if traceMeta["trace_id"] != tc.TraceID {
		t.Errorf("round-trip trace_id mismatch: got %s", traceMeta["trace_id"])
	}
	if traceMeta["span_id"] != tc.SpanId {
		t.Errorf("round-trip span_id mismatch: got %s", traceMeta["span_id"])
	}
	if reply == nil || reply.Queue != replySpec.Queue {
		t.Fatalf("round-trip reply mismatch: %#v", reply)
	}
	if !reflect.DeepEqual(businessMeta, metadata) {
		t.Fatalf("round-trip metadata mismatch: %#v", businessMeta)
	}
}

func TestInjectTraceFromMetadata_NilMetadata(t *testing.T) {
	ctx := context.Background()
	result := injectTraceFromMetadata(ctx, nil)

	// Should be the same ctx, no trace.
	if tc, ok := trace.TraceFromContext(result); ok && tc != nil {
		t.Error("expected no trace in ctx with nil metadata")
	}
}

func TestInjectTraceFromMetadata_EmptyTraceID(t *testing.T) {
	ctx := context.Background()
	metadata := map[string]string{
		"trace_id": "",
		"span_id":  "abc",
	}
	result := injectTraceFromMetadata(ctx, metadata)

	if tc, ok := trace.TraceFromContext(result); ok && tc != nil {
		t.Error("expected no trace in ctx with empty trace_id")
	}
}

func TestInjectTraceFromMetadata_Valid(t *testing.T) {
	ctx := context.Background()
	metadata := map[string]string{
		"trace_id": "4bf92f3577b34da6a3ce929d0e0e4736",
		"span_id":  "00f067aa0ba902b7",
		"sampled":  "1",
	}

	result := injectTraceFromMetadata(ctx, metadata)

	// Verify trace.TraceContext is set.
	tc, ok := trace.TraceFromContext(result)
	if !ok || tc == nil {
		t.Fatal("expected TraceContext in ctx")
	}
	if tc.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Errorf("expected TraceID=%s, got %s", "4bf92f3577b34da6a3ce929d0e0e4736", tc.TraceID)
	}
	if tc.ParentSpanId != "00f067aa0ba902b7" {
		t.Errorf("expected ParentSpanId=%s, got %s", "00f067aa0ba902b7", tc.ParentSpanId)
	}
	// Consumer generates its own SpanId.
	if tc.SpanId == "" {
		t.Error("expected non-empty SpanId")
	}
	if tc.SpanId == "00f067aa0ba902b7" {
		t.Error("consumer SpanId should differ from publisher's SpanId")
	}
	if !tc.Sampled {
		t.Error("expected Sampled=true")
	}

	// Verify logger context keys are also set.
	if tid := logger.TraceIDFromContext(result); tid != tc.TraceID {
		t.Errorf("logger TraceID mismatch: expected %s, got %s", tc.TraceID, tid)
	}
	if sid := logger.SpanIDFromContext(result); sid != tc.SpanId {
		t.Errorf("logger SpanID mismatch: expected %s, got %s", tc.SpanId, sid)
	}
}

func TestInjectTraceFromMetadata_SampledFalse(t *testing.T) {
	ctx := context.Background()
	metadata := map[string]string{
		"trace_id": "4bf92f3577b34da6a3ce929d0e0e4736",
		"span_id":  "00f067aa0ba902b7",
		"sampled":  "0",
	}

	result := injectTraceFromMetadata(ctx, metadata)

	tc, ok := trace.TraceFromContext(result)
	if !ok || tc == nil {
		t.Fatal("expected TraceContext in ctx")
	}
	if tc.Sampled {
		t.Error("expected Sampled=false when metadata sampled=0")
	}
}

func TestInjectTraceFromMetadata_SampledMissing(t *testing.T) {
	ctx := context.Background()
	metadata := map[string]string{
		"trace_id": "4bf92f3577b34da6a3ce929d0e0e4736",
		"span_id":  "00f067aa0ba902b7",
		// "sampled" is absent — should default to true.
	}

	result := injectTraceFromMetadata(ctx, metadata)

	tc, ok := trace.TraceFromContext(result)
	if !ok || tc == nil {
		t.Fatal("expected TraceContext in ctx")
	}
	if !tc.Sampled {
		t.Error("expected Sampled=true when sampled key is missing (default)")
	}
}

func TestUnwrapEnvelope_NullAndEmptyPayload(t *testing.T) {
	tc := &trace.TraceContext{
		TraceID: "4bf92f3577b34da6a3ce929d0e0e4736",
		SpanId:  "00f067aa0ba902b7",
		Sampled: true,
	}
	traceCtx := trace.ContextWithTrace(context.Background(), tc)

	tests := []struct {
		name      string
		ctx       context.Context
		payload   []byte
		reply     *taskqueue.ReplySpec
		metadata  map[string]string
		wantNil   bool
		wantEmpty bool
	}{
		{
			name:     "nil payload with reply and metadata",
			ctx:      context.Background(),
			payload:  nil,
			reply:    &taskqueue.ReplySpec{Queue: "reply"},
			metadata: map[string]string{"id": "1"},
			wantNil:  true,
		},
		{
			name:    "nil payload with trace only",
			ctx:     traceCtx,
			payload: nil,
			wantNil: true,
		},
		{
			name:      "empty payload with reply and metadata",
			ctx:       context.Background(),
			payload:   []byte{},
			reply:     &taskqueue.ReplySpec{Queue: "reply"},
			metadata:  map[string]string{"id": "1"},
			wantEmpty: true,
		},
		{
			name:    "normal payload with reply only",
			ctx:     context.Background(),
			payload: []byte(`{"a":1}`),
			reply:   &taskqueue.ReplySpec{Queue: "reply"},
		},
		{
			name:     "normal payload with metadata only",
			ctx:      context.Background(),
			payload:  []byte(`{"a":1}`),
			metadata: map[string]string{"tenant": "acme"},
		},
		{
			name:    "normal payload with trace only",
			ctx:     traceCtx,
			payload: []byte(`{"a":1}`),
		},
		{
			name:     "non-json payload with reply and metadata",
			ctx:      context.Background(),
			payload:  []byte("plain-text"),
			reply:    &taskqueue.ReplySpec{Queue: "reply"},
			metadata: map[string]string{"id": "1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wrapped := wrapWithTrace(tt.ctx, tt.payload, tt.reply, tt.metadata)
			payload, traceMeta, reply, meta := unwrapEnvelope(wrapped)

			if tt.wantNil && payload != nil {
				t.Fatalf("expected nil payload, got %q", payload)
			}
			if tt.wantEmpty && (payload == nil || len(payload) != 0) {
				t.Fatalf("expected non-nil empty payload, got %#v", payload)
			}
			if !tt.wantNil && !tt.wantEmpty && string(payload) != string(tt.payload) {
				t.Fatalf("payload = %q, want %q", payload, tt.payload)
			}
			if tt.reply == nil && reply != nil {
				t.Fatalf("expected nil reply, got %#v", reply)
			}
			if tt.reply != nil && (reply == nil || reply.Queue != tt.reply.Queue) {
				t.Fatalf("reply = %#v, want %#v", reply, tt.reply)
			}
			if len(tt.metadata) == 0 && len(meta) != 0 {
				t.Fatalf("expected empty metadata, got %#v", meta)
			}
			for k, v := range tt.metadata {
				if meta[k] != v {
					t.Fatalf("metadata[%q] = %q, want %q", k, meta[k], v)
				}
			}
			if tt.ctx == traceCtx {
				if traceMeta["trace_id"] != tc.TraceID || traceMeta["span_id"] != tc.SpanId {
					t.Fatalf("unexpected trace metadata: %#v", traceMeta)
				}
			} else if traceMeta != nil {
				t.Fatalf("expected nil trace metadata, got %#v", traceMeta)
			}
		})
	}
}

func TestUnwrapEnvelope_ExplicitNullPayload(t *testing.T) {
	raw := []byte(`{"_v":1,"_smpl":false,"_rto":{"Queue":"reply"},"_meta":{"id":"1"},"payload":null}`)
	payload, traceMeta, reply, meta := unwrapEnvelope(raw)
	if payload != nil {
		t.Fatalf("expected nil payload for explicit null, got %q", payload)
	}
	if traceMeta != nil {
		t.Fatalf("expected nil trace metadata, got %#v", traceMeta)
	}
	if reply == nil || reply.Queue != "reply" {
		t.Fatalf("unexpected reply: %#v", reply)
	}
	if meta["id"] != "1" {
		t.Fatalf("unexpected metadata: %#v", meta)
	}
}

func TestUnwrapEnvelope_MissingOrInvalidRequiredFieldsStayLegacy(t *testing.T) {
	cases := map[string][]byte{
		"missing payload":     []byte(`{"_v":1,"_smpl":true,"_rto":{"Queue":"reply"},"_meta":{"id":"1"}}`),
		"missing sampled":     []byte(`{"_v":1,"_rto":{"Queue":"reply"},"payload":null}`),
		"null version":        []byte(`{"_v":null,"_smpl":true,"payload":null}`),
		"null sampled":        []byte(`{"_v":1,"_smpl":null,"payload":null}`),
		"unsupported version": []byte(`{"_v":2,"_smpl":true,"payload":null}`),
		"invalid base64":      []byte(`{"_v":1,"_smpl":true,"payload":"!!!not-base64!!!"}`),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			payload, traceMeta, reply, meta := unwrapEnvelope(raw)
			if string(payload) != string(raw) {
				t.Fatalf("expected legacy passthrough, got %q", payload)
			}
			if traceMeta != nil || reply != nil || len(meta) != 0 {
				t.Fatalf("expected empty envelope fields, got trace=%v reply=%v meta=%v", traceMeta, reply, meta)
			}
		})
	}
}

func TestConsumerAndInspectorSeeSameUnwrappedPayload(t *testing.T) {
	_, opt := newMiniredis(t)
	broker := NewBroker(opt)
	t.Cleanup(func() { _ = broker.Close() })
	inspector := newInspectorForTest(t, opt)

	type observed struct {
		payload []byte
		reply   *taskqueue.ReplySpec
		meta    map[string]string
		traceID string
	}
	seen := make(chan observed, 2)

	consumer := NewConsumer(opt, ConsumerConfig{
		Concurrency: 1,
		Queues:      map[string]int{"q": 1},
		Logger:      noopAsynqLogger{},
	})
	consumer.Handle("job", func(ctx context.Context, task *taskqueue.Task) error {
		got := observed{payload: task.Payload, reply: task.Reply, meta: task.Metadata}
		if tc, ok := trace.TraceFromContext(ctx); ok && tc != nil {
			got.traceID = tc.TraceID
		}
		seen <- got
		return nil
	})

	traceCtx := trace.ContextWithTrace(context.Background(), &trace.TraceContext{
		TraceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		SpanId:  "bbbbbbbbbbbbbbbb",
		Sampled: true,
	})

	payloads := [][]byte{nil, {}}
	for _, payload := range payloads {
		info, err := broker.Publish(traceCtx, &taskqueue.Task{
			Type:     "job",
			Payload:  payload,
			Queue:    "q",
			Reply:    &taskqueue.ReplySpec{Queue: "reply-q"},
			Metadata: map[string]string{"tenant": "acme"},
		})
		if err != nil {
			t.Fatalf("Publish() error = %v", err)
		}

		detail := waitForTaskState(t, inspector, "q", info.BrokerTaskID, taskqueue.TaskStatePending)
		if payload == nil && detail.Payload != nil {
			t.Fatalf("Inspector payload = %q, want nil", detail.Payload)
		}
		if payload != nil && (detail.Payload == nil || len(detail.Payload) != 0) {
			t.Fatalf("Inspector payload = %#v, want non-nil empty", detail.Payload)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan error, 1)
	go func() { started <- consumer.Start(ctx) }()
	t.Cleanup(func() {
		_ = consumer.Stop()
		cancel()
		<-started
	})

	gotByPayload := make(map[bool]observed, 2)
	for range payloads {
		select {
		case got := <-seen:
			gotByPayload[got.payload == nil] = got
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for consumed task")
		}
	}

	for _, payload := range payloads {
		got, ok := gotByPayload[payload == nil]
		if !ok {
			t.Fatalf("missing consumed task for nil=%v", payload == nil)
		}
		if payload == nil && got.payload != nil {
			t.Fatalf("Consumer payload = %q, want nil", got.payload)
		}
		if payload != nil && (got.payload == nil || len(got.payload) != 0) {
			t.Fatalf("Consumer payload = %#v, want non-nil empty", got.payload)
		}
		if got.reply == nil || got.reply.Queue != "reply-q" || got.meta["tenant"] != "acme" {
			t.Fatalf("Consumer reply/meta mismatch: %#v / %#v", got.reply, got.meta)
		}
		if got.traceID != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
			t.Fatalf("Consumer trace_id = %q", got.traceID)
		}
	}
}

func TestRawObjectsResemblingEnvelopes(t *testing.T) {
	for _, raw := range []string{
		`{"_v":1,"_smpl":false,"payload":null,"result":"important"}`,
		`{"_v":1,"_smpl":false,"payload":null}`,
		`{"_v":1,"_smpl":false,"_meta":{"k":"v"},"payload":null,"result":"important"}`,
	} {
		payload, traceMeta, reply, meta := unwrapEnvelope([]byte(raw))
		if string(payload) != raw || traceMeta != nil || reply != nil || len(meta) != 0 {
			t.Fatalf("legacy object was decoded as an envelope: %s", raw)
		}
	}
	for _, raw := range []string{
		`{"_v":1,"_smpl":false,"_meta":{"k":"v"},"payload":null}`,
		`{"_v":1,"_smpl":true,"_rto":{"Queue":"reply"},"payload":"YWJj"}`,
	} {
		wire := wrapWithTrace(context.Background(), []byte(raw), nil, nil)
		payload, traceMeta, reply, meta := unwrapEnvelope(wire)
		if string(payload) != raw || traceMeta != nil || reply != nil || len(meta) != 0 {
			t.Fatalf("raw object did not survive publish: %s", raw)
		}
	}
}
