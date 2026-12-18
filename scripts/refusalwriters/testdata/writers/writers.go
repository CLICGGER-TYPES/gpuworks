// Package writers is the refusal writers' fixture: each line that sets a
// refusal header on a response ends in "// counted".
package writers

import (
	"net/http"
	"strconv"
)

// refusalHeader is set through a constant, as proto.RefusalHeader is.
const refusalHeader = "X-Gpuworks-Refusal"

func direct(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1") // counted
	w.Header().Set("Cache-Control", "no-store")
}

func throughAVariable(w http.ResponseWriter, seconds int) {
	h := w.Header()
	h.Add("retry-after", strconv.Itoa(seconds)) // counted
	h.Set(refusalHeader, "stopping")            // counted
	h.Del("Retry-After")
}

func inALiteral(w http.ResponseWriter) {
	answer := func() {
		w.Header().Set(refusalHeader, "not_ready") // counted
	}
	answer()
}

// The request's headers and a response a client reads are not counted.
func notAResponse(req *http.Request, resp *http.Response) string {
	req.Header.Set("Retry-After", "1")
	h := req.Header
	h.Set("Retry-After", "1")
	return resp.Header.Get("Retry-After")
}

// A name that is not a constant is not resolved.
func notAConstant(w http.ResponseWriter, name string) {
	w.Header().Set(name, "1")
}
