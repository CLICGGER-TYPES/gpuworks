package api

import (
	"errors"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

func productError(code, fallback string, params map[string]any) error {
	return messages.NewProductError(code, fallback, params)
}

func wrapProductError(code, fallback string, params map[string]any, cause error) error {
	return messages.WrapProductError(code, fallback, params, cause)
}

func writeProductError(w http.ResponseWriter, status int, code, fallback string, params map[string]any) {
	writeErr(w, status, productError(code, fallback, params))
}

// writeUnavailable refuses a request a service it needs is not configured or
// not running for on this server, before the handler did anything: nothing
// ran, and someone has to act, so it is not sent again by itself. A refusal
// before work, with its code and params (ADR 0147 decision 2); on a route
// that is neither a read route nor ledger-complete it stays a 503 only as a
// registered (route, code) pair (refusalsBeforeWork).
func writeUnavailable(w http.ResponseWriter, code, fallback string, params map[string]any) {
	writeErr(w, http.StatusServiceUnavailable, messages.Persistent(code, params, fallback))
}

// answerRefusal answers refusal as it is and notes its code for the access log
// and the audit event. It is for a handler that knows that nothing ran.
func answerRefusal(w http.ResponseWriter, refusal *messages.Refusal) {
	noteProductError(w, refusal.Code(), refusal.Params())
	messages.WriteRefusal(w, refusal)
}

// containsProductCode reports whether err is, or wraps, the product error code.
func containsProductCode(err error, code string) bool {
	var product *messages.ProductError
	return err != nil && errors.As(err, &product) && product.Code() == code
}

// unavailable is a plain error a handler refuses with before it did
// anything, as a refusal before work (writeUnavailable) with the code a 503
// without one of its own has always had: SERVICE_UNAVAILABLE.
func unavailable(err error) *messages.Refusal {
	return messages.Persistent(messages.ErrorServiceUnavailable, nil, err.Error())
}
