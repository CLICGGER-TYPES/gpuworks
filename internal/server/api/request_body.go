package api

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"reflect"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

// The management API reads JSON request bodies one way
// (docs/reference/api-conventions.md, "请求体"): a body is one JSON value
// within the endpoint's size limit, and a key the request type does not
// declare - at any depth, case-insensitively as encoding/json matches keys -
// is refused with the key's path rather than ignored. A value of the wrong
// JSON type is refused with its path too. Fields typed any, map[string]any
// or json.RawMessage stay open: what is inside them is the endpoint's to
// judge.
const defaultJSONBodyLimit = 1 << 20

// jsonBody says how one endpoint reads its body. The zero value is the
// common case: required, at most defaultJSONBodyLimit bytes.
type jsonBody struct {
	// Limit is the body's size limit in bytes; zero is defaultJSONBodyLimit.
	Limit int64
	// Optional lets an empty body through, leaving dest as it was.
	Optional bool
	// Invalid writes the endpoint's own answer to a body that is not one
	// JSON value (or is too large); nil writes writeJSONBodyError's. A key
	// or a value the request type refuses is normally answered by field
	// (writeJSONFieldError).
	Invalid func(http.ResponseWriter, error)
	// RedactFields uses the same invalid-body answer for field errors when
	// even the key could contain sensitive input. Validation stays strict.
	RedactFields bool
	// FromAgent marks a body an agent sends (enrollment, reports) rather
	// than a management client: keys the server does not know are ignored,
	// since an agent newer than the server may send fields this server
	// predates. A value of the wrong type is still refused by field.
	FromAgent bool
}

// decodeJSONBody reads a required management write body of at most 1 MiB
// into dest, strictly. It writes the response and returns false when the
// body is refused.
func decodeJSONBody(w http.ResponseWriter, r *http.Request, dest any) bool {
	return decodeJSONBodyAs(w, r, dest, jsonBody{})
}

// decodeJSONBodyAs is decodeJSONBody with the endpoint's own rule.
func decodeJSONBodyAs(w http.ResponseWriter, r *http.Request, dest any, rule jsonBody) bool {
	noteRequestType(r, dest)
	raw, ok := readJSONBody(w, r, rule)
	if !ok {
		return false
	}
	if raw == nil {
		return true // an optional body left empty
	}
	return decodeJSONBytes(w, raw, dest, rule)
}

// rawRequestBody is the rule for a body a handler reads as bytes and hands
// on whole (a setting's value, a JSON-RPC message): up to 1 MiB, empty
// allowed, and a body it cannot read is 400 BAD_REQUEST.
var rawRequestBody = jsonBody{Limit: 1 << 20, Optional: true, Invalid: func(w http.ResponseWriter, err error) {
	writeErr(w, http.StatusBadRequest, err)
}}

// readJSONBody reads the body within rule's limit. It answers nil for an
// empty optional body, and writes the response and returns false when the
// body is too large, unreadable, or empty but required.
func readJSONBody(w http.ResponseWriter, r *http.Request, rule jsonBody) ([]byte, bool) {
	limit := rule.Limit
	if limit <= 0 {
		limit = defaultJSONBodyLimit
	}
	var raw []byte
	if r.Body != nil {
		var err error
		if raw, err = io.ReadAll(http.MaxBytesReader(w, r.Body, limit)); err != nil {
			rule.invalid(w, err)
			return nil, false
		}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		if rule.Optional {
			return nil, true
		}
		rule.invalid(w, io.EOF)
		return nil, false
	}
	return raw, true
}

// decodeJSONBytes decodes a body readJSONBody read into dest by rule,
// writing the response and returning false when it is refused.
func decodeJSONBytes(w http.ResponseWriter, raw []byte, dest any, rule jsonBody) bool {
	field, refused, err := decodeJSONBodyBytes(raw, dest, !rule.FromAgent)
	switch {
	case refused && rule.RedactFields:
		rule.invalid(w, errors.New("invalid request field"))
		return false
	case refused:
		writeJSONFieldError(w, field)
		return false
	case err != nil:
		rule.invalid(w, err)
		return false
	}
	return true
}

// decodeJSONBodyBytes decodes raw into dest by the request body rules, for a
// handler that holds the body's bytes itself (a body it also reads another
// way, as the image import does its YAML form). refused is a key or value
// refused by its path (field); err is a body that is not one JSON value.
// strict refuses undeclared and duplicated keys; without it (an agent's
// body) they are read as encoding/json reads them. The rules themselves are
// the request field reader's (dto), which the deployment use cases share for container_overrides.
func decodeJSONBodyBytes(raw []byte, dest any, strict bool) (field dto.RequestFieldError, refused bool, err error) {
	return dto.DecodeRequest(raw, dest, strict)
}

// duplicateJSONField finds a key stated twice in one object of raw, read
// against t, and answers the path of its second statement (dto.DuplicateRequestField).
func duplicateJSONField(raw []byte, t reflect.Type) (string, bool) {
	return dto.DuplicateRequestField(raw, t)
}

func (rule jsonBody) invalid(w http.ResponseWriter, err error) {
	if rule.Invalid != nil {
		rule.Invalid(w, err)
		return
	}
	writeJSONBodyError(w, err)
}

// writeJSONBodyError answers a body that is not one JSON value within its
// size limit: 413 when it is too large, 400 otherwise.
func writeJSONBodyError(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	var oversized *http.MaxBytesError
	if errors.As(err, &oversized) {
		status = http.StatusRequestEntityTooLarge
	}
	writeProductError(w, status, ErrorFieldInvalid, "request body must contain one valid JSON object within the size limit", map[string]any{"field": "body", "detail": "request body must contain one valid JSON object within the size limit"})
}

// writeJSONFieldError answers a key or value the request type refuses, by
// its path (dto.RequestFieldError).
func writeJSONFieldError(w http.ResponseWriter, field dto.RequestFieldError) {
	writeProductError(w, http.StatusBadRequest, field.Code(), field.Message(), field.Params())
}
