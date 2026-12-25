//go:build linux && fixturetag

package writers

import "net/http"

func tagged(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "2") // counted
}
