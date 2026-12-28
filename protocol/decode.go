package agentproto

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"unicode/utf8"
)

type wireProtocolEnvelope struct {
	Protocol json.RawMessage `json:"protocol"`
}

type validatedMessage interface {
	validateMessage() error
}

type logBatchMessage interface{ logBatchRequest() }

func DecodeRequest[T Request](body io.Reader) (T, error) {
	var zero T
	// Embedded log requests inherit the same byte limit as the batch itself.
	if _, ok := any(zero).(logBatchMessage); ok {
		batch, err := decodeMessage[T](body, MaxLogBatchBytes, ErrLogBatchTooLarge)
		if err != nil {
			return zero, err
		}
		switch b := any(batch).(type) {
		case LogBatchRequest:
			err = validateLogEvents(b.Events)
		case *LogBatchRequest:
			err = validateLogEvents(b.Events)
		default:
			err = validateEmbeddedLogBatch(reflect.ValueOf(batch))
		}
		if err != nil {
			return zero, err
		}
		return batch, nil
	}
	return decodeMessage[T](body, MaxRequestBytes, ErrRequestTooLarge)
}

func DecodeLogBatch(body io.Reader) (LogBatchRequest, error) {
	return DecodeRequest[LogBatchRequest](body)
}

// A promoted method can panic when an intermediate embedded pointer is nil.
// Follow only the embedded batches, skipping absent optional values.
func validateEmbeddedLogBatch(value reflect.Value) error {
	value = reflect.Indirect(value)
	if !value.IsValid() {
		return nil
	}
	if value.Type() == reflect.TypeFor[LogBatchRequest]() {
		// Read the public field even when the batch is an unexported alias.
		return validateLogEvents(value.FieldByName("Events").Interface().([]LogEvent))
	}
	for i := range value.NumField() {
		field := value.Type().Field(i)
		if field.Anonymous && field.Type.Implements(reflect.TypeFor[logBatchMessage]()) {
			if err := validateEmbeddedLogBatch(value.Field(i)); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateLogEvents(events []LogEvent) error {
	if len(events) > MaxLogEvents {
		return protocolError(
			"events",
			ReasonLimit,
			ErrLogEventLimit,
		)
	}
	for _, event := range events {
		if len(event.Line) > MaxLogLineBytes {
			return protocolError(
				"events.line",
				ReasonLimit,
				ErrLogLineTooLarge,
			)
		}
	}
	return nil
}

func decodeMessage[T Request](
	body io.Reader,
	maxBytes int,
	limitError error,
) (T, error) {
	var request T
	payload, err := io.ReadAll(io.LimitReader(body, int64(maxBytes)+1))
	if err != nil {
		return request, protocolError("request", ReasonInvalid, ErrInvalidJSON)
	}
	if len(payload) > maxBytes {
		return request, protocolError("request", ReasonLimit, limitError)
	}
	if !utf8.Valid(payload) {
		return request, protocolError("request", ReasonInvalid, ErrInvalidJSON)
	}
	duplicate, err := hasDuplicateJSONMember(payload)
	if err != nil {
		return request, protocolError("request", ReasonInvalid, ErrInvalidJSON)
	}
	if duplicate {
		return request, protocolError(
			"request",
			ReasonDuplicate,
			ErrInvalidJSON,
		)
	}
	wireProtocol, err := decodeWireProtocol(payload)
	if err != nil {
		return request, err
	}

	decoder := jsonDecoder(payload)
	if err := decoder.Decode(&request); err != nil {
		return request, decodeError(err)
	}
	if request.protocolVersion() != wireProtocol {
		return request, protocolError(
			"protocol",
			ReasonInvalid,
			ErrUnsupportedProtocol,
		)
	}
	if validated, ok := any(request).(validatedMessage); ok {
		if err := validated.validateMessage(); err != nil {
			return request, err
		}
	}
	return request, nil
}

func decodeWireProtocol(payload []byte) (ProtocolVersion, error) {
	var envelope wireProtocolEnvelope
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return "", protocolError("request", ReasonInvalid, ErrInvalidJSON)
	}
	if len(envelope.Protocol) == 0 {
		return "", protocolError(
			"protocol",
			ReasonInvalid,
			ErrUnsupportedProtocol,
		)
	}

	var protocol ProtocolVersion
	if err := protocol.UnmarshalJSON(envelope.Protocol); err != nil {
		return "", err
	}
	return protocol, nil
}

func jsonDecoder(payload []byte) *json.Decoder {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	return decoder
}

func decodeError(err error) error {
	if errors.Is(err, ErrUnsupportedProtocol) ||
		errors.Is(err, ErrInvalidResultState) ||
		errors.Is(err, ErrInvalidInterpreter) ||
		errors.Is(err, ErrInvalidCapability) ||
		errors.Is(err, ErrUnknownField) ||
		errors.Is(err, ErrInvalidJSON) {
		return err
	}
	if strings.HasPrefix(err.Error(), "json: unknown field ") {
		return protocolError("request", ReasonUnknown, ErrUnknownField)
	}
	return protocolError("request", ReasonInvalid, ErrInvalidJSON)
}
