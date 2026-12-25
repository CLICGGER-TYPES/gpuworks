package writers

import "net/http"

func inATest(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
}
