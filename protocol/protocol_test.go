package agentproto

import (
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestProtocolVersion_Parse_accepts_supported_versions(t *testing.T) {
	for raw, want := range map[string]ProtocolVersion{
		"agent/1": AgentV1, "agent/2": AgentV2, "agent/3": AgentV3,
	} {
		if got, err := ParseProtocolVersion(raw); err != nil || got != want {
			t.Errorf("ParseProtocolVersion(%q) = %q, %v, want %q", raw, got, err, want)
		}
	}
}

func TestDecodeRequest_rejects_malformed_or_extra_json(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr error
	}{
		{
			name:    "unknown field",
			body:    `{"protocol":"agent/1","agent_version":"v1","extra":true}`,
			wantErr: ErrUnknownField,
		},
		{
			name:    "trailing JSON value",
			body:    `{"protocol":"agent/1","agent_version":"v1"} {}`,
			wantErr: ErrInvalidJSON,
		},
		{
			name:    "unsupported protocol",
			body:    `{"protocol":"agent/4","agent_version":"v1"}`,
			wantErr: ErrUnsupportedProtocol,
		},
		{
			name:    "omitted protocol",
			body:    `{"agent_version":"v1"}`,
			wantErr: ErrUnsupportedProtocol,
		},
		{
			name:    "null protocol",
			body:    `{"protocol":null,"agent_version":"v1"}`,
			wantErr: ErrUnsupportedProtocol,
		},
		{
			name:    "blank protocol",
			body:    `{"protocol":"","agent_version":"v1"}`,
			wantErr: ErrUnsupportedProtocol,
		},
		{
			name:    "malformed JSON",
			body:    `{"protocol":"agent/1",`,
			wantErr: ErrInvalidJSON,
		},
		{
			name: "request larger than one mebibyte",
			body: `{"protocol":"agent/1","agent_version":"` +
				strings.Repeat("x", MaxRequestBytes) + `"}`,
			wantErr: ErrRequestTooLarge,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Given
			body := strings.NewReader(test.body)

			// When
			_, err := DecodeRequest[PollRequest](body)

			// Then
			if !errors.Is(err, test.wantErr) {
				t.Fatalf(
					"DecodeRequest() error = %v, want %v",
					err,
					test.wantErr,
				)
			}
		})
	}
}

func TestDecodeRequest_rejects_omitted_protocol_for_every_request(t *testing.T) {
	checkMissingProtocol(t, DecodeRequest[PairRequest])
	checkMissingProtocol(t, DecodeRequest[PollRequest])
	checkMissingProtocol(t, DecodeRequest[StartRequest])
	checkMissingProtocol(t, DecodeRequest[HeartbeatRequest])
	checkMissingProtocol(t, DecodeRequest[LogBatchRequest])
	checkMissingProtocol(t, DecodeLogBatch)
	checkMissingProtocol(t, DecodeRequest[ResultRequest])
	checkMissingProtocol(t, DecodeRequest[CancelledRequest])
}

func checkMissingProtocol[T Request](t *testing.T, decode func(io.Reader) (T, error)) {
	t.Helper()
	checkDecodeError(t, decode, `{}`, ErrUnsupportedProtocol)
}

func checkDecodeError[T Request](t *testing.T, decode func(io.Reader) (T, error), raw string, want error) {
	t.Helper()
	if request, err := decode(strings.NewReader(raw)); !errors.Is(err, want) {
		t.Errorf("decode %T = %v, want %v", request, err, want)
	}
}

func TestDecodeRequest_decodes_agent_v1_payload(t *testing.T) {
	// Given
	body := strings.NewReader(`{"protocol":"agent/1","agent_version":"v1"}`)

	// When
	request, err := DecodeRequest[PollRequest](body)

	// Then
	if err != nil {
		t.Fatalf("DecodeRequest(): %v", err)
	}
	if request.Protocol != AgentV1 || request.AgentVersion != "v1" {
		t.Fatalf("request = %#v, want agent/1 and v1", request)
	}
}

func TestDecodeRequest_decodes_agent_v2_interpreters(t *testing.T) {
	// Given
	body := strings.NewReader(
		`{"protocol":"agent/2","agent_version":"v0.2.0","supported_interpreters":["bash","python3"]}`,
	)

	// When
	request, err := DecodeRequest[PollRequest](body)

	// Then
	if err != nil {
		t.Fatalf("DecodeRequest(): %v", err)
	}
	want := []Interpreter{InterpreterBash, InterpreterPython3}
	if !slices.Equal(request.SupportedInterpreters, want) {
		t.Fatalf(
			"supported interpreters = %q, want %q",
			request.SupportedInterpreters,
			want,
		)
	}
}

func TestPollRequest_marshal_uses_versioned_shape(t *testing.T) {
	for version, want := range map[ProtocolVersion]string{AgentV1: "", AgentV2: "[]", AgentV3: "[]"} {
		request := PollRequest{ProtocolEnvelope: ProtocolEnvelope{Protocol: version}}
		encoded, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &fields); err != nil {
			t.Fatal(err)
		}
		if got := string(fields["supported_interpreters"]); got != want {
			t.Errorf("%s supported_interpreters = %q, want %q", version, got, want)
		}
	}
}

func TestDecodeRequest_rejects_invalid_interpreter_capabilities(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr error
	}{
		{
			name:    "unknown interpreter",
			body:    `{"protocol":"agent/2","agent_version":"v0.2.0","supported_interpreters":["/bin/bash"]}`,
			wantErr: ErrInvalidInterpreter,
		},
		{
			name:    "duplicate interpreter",
			body:    `{"protocol":"agent/2","agent_version":"v0.2.0","supported_interpreters":["bash","bash"]}`,
			wantErr: ErrDuplicateInterpreter,
		},
		{
			name:    "v1 capability field",
			body:    `{"protocol":"agent/1","agent_version":"v0.1.0","supported_interpreters":["bash"]}`,
			wantErr: ErrUnknownField,
		},
		{
			name:    "v1 empty capability field",
			body:    `{"protocol":"agent/1","agent_version":"v0.1.0","supported_interpreters":[]}`,
			wantErr: ErrUnknownField,
		},
		{
			name:    "v2 omitted capability field",
			body:    `{"protocol":"agent/2","agent_version":"v0.2.0"}`,
			wantErr: ErrInvalidJSON,
		},
		{
			name:    "v2 null capability field",
			body:    `{"protocol":"agent/2","agent_version":"v0.2.0","supported_interpreters":null}`,
			wantErr: ErrInvalidJSON,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeRequest[PollRequest](strings.NewReader(test.body))
			if !errors.Is(err, test.wantErr) {
				t.Fatalf(
					"DecodeRequest() error = %v, want %v",
					err,
					test.wantErr,
				)
			}
		})
	}
}

func TestDecodeLogBatch_enforces_batch_and_line_limits(t *testing.T) {
	type wrappedBatch struct{ LogBatchRequest }
	tests := []struct {
		name    string
		body    string
		wantErr error
	}{
		{
			name:    "unknown event field",
			body:    `{"protocol":"agent/1","claim_token":"","events":[{"sequence":1,"line":"ok","extra":true}]}`,
			wantErr: ErrUnknownField,
		},
		{
			name:    "more than one hundred events",
			body:    logBatchBody(101, "ok"),
			wantErr: ErrLogEventLimit,
		},
		{
			name:    "line larger than sixteen kibibytes",
			body:    logBatchBody(1, strings.Repeat("x", MaxLogLineBytes+1)),
			wantErr: ErrLogLineTooLarge,
		},
		{
			name:    "line with invalid UTF-8",
			body:    logBatchBody(1, string([]byte{0xff})),
			wantErr: ErrInvalidJSON,
		},
		{
			name:    "batch larger than 256 kibibytes",
			body:    logBatchBody(17, strings.Repeat("x", MaxLogLineBytes)),
			wantErr: ErrLogBatchTooLarge,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			checkDecodeError(t, DecodeLogBatch, test.body, test.wantErr)
			checkDecodeError(t, DecodeRequest[LogBatchRequest], test.body, test.wantErr)
			checkDecodeError(t, DecodeRequest[*LogBatchRequest], test.body, test.wantErr)
			checkDecodeError(t, DecodeRequest[wrappedBatch], test.body, test.wantErr)
		})
	}
}

func TestDecodeRequest_optional_log_batch(t *testing.T) {
	type optional struct {
		ProtocolEnvelope
		*LogBatchRequest `json:"batch"`
	}
	type Wrapper struct{ LogBatchRequest }
	type nested struct {
		ProtocolEnvelope
		*Wrapper `json:"batch"`
	}
	for _, raw := range []string{`{"protocol":"agent/1"}`, `{"protocol":"agent/1","batch":null}`} {
		got, err := DecodeRequest[optional](strings.NewReader(raw))
		if err != nil || got.LogBatchRequest != nil {
			t.Fatalf("absent batch: %v", err)
		}
		outer, err := DecodeRequest[nested](strings.NewReader(raw))
		if err != nil || outer.Wrapper != nil {
			t.Fatalf("absent wrapper: %v", err)
		}
	}
	const prefix = `{"protocol":"agent/1","batch":`
	got, err := DecodeRequest[optional](strings.NewReader(prefix + logBatchBody(1, "ok") + `}`))
	if err != nil || got.LogBatchRequest == nil || len(got.Events) != 1 {
		t.Fatalf("populated batch: %v", err)
	}
	oversize := prefix + logBatchBody(MaxLogEvents+1, "ok") + `}`
	checkDecodeError(t, DecodeRequest[optional], oversize, ErrLogEventLimit)
	checkDecodeError(t, DecodeRequest[nested], oversize, ErrLogEventLimit)
}

func TestDecodeLogBatch_accepts_exact_limits(t *testing.T) {
	raw := logBatchBody(MaxLogEvents, "")
	raw = strings.Replace(raw, `"line":""`, `"line":"`+strings.Repeat("x", MaxLogLineBytes)+`"`, 1)
	raw += strings.Repeat(" ", MaxLogBatchBytes-len(raw))
	for _, decode := range []func(io.Reader) (LogBatchRequest, error){DecodeLogBatch, DecodeRequest[LogBatchRequest]} {
		batch, err := decode(strings.NewReader(raw))
		if err != nil || len(batch.Events) != MaxLogEvents || len(batch.Events[0].Line) != MaxLogLineBytes {
			t.Fatalf("batch at limits: %d events, %v", len(batch.Events), err)
		}
	}
}

func TestDecodeLogBatch_accepts_valid_UTF8_line(t *testing.T) {
	// Given
	line := "deployment complete ✓"
	body := strings.NewReader(logBatchBody(1, line))

	// When
	batch, err := DecodeLogBatch(body)

	// Then
	if err != nil {
		t.Fatalf("DecodeLogBatch(): %v", err)
	}
	if len(batch.Events) != 1 || batch.Events[0].Line != line {
		t.Fatalf("batch events = %#v, want one valid UTF-8 line", batch.Events)
	}
}

func TestLimits_are_fixed(t *testing.T) {
	// Given
	// When
	// Then
	if MaxRequestBytes != 1<<20 || MaxLogEvents != 100 ||
		MaxLogBatchBytes != 256<<10 || MaxLogLineBytes != 16<<10 ||
		PollInterval != 25*time.Second || HeartbeatInterval != 10*time.Second ||
		PreStartClaimTimeout != 60*time.Second || LostThreshold != 45*time.Second ||
		CancelAcknowledgementTimeout != 30*time.Second {
		t.Fatal("agent protocol limits changed")
	}
}

func logBatchBody(count int, line string) string {
	events := make([]string, count)
	for index := range events {
		events[index] = `{"sequence":` + strconv.Itoa(
			index+1,
		) + `,"line":"` + line + `"}`
	}
	return `{"protocol":"agent/1","claim_token":"","events":[` + strings.Join(
		events,
		",",
	) + `]}`
}
