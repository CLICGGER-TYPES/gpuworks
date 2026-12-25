//go:build !linux || !dqlite

package api

// settingsWriteExhaustedBody is the answer to a settings write whose every
// attempt lost its connection, in a build without the cluster runtime: the
// store leaves a single server's database errors as they are
// (store/cluster_answer_other.go), so the last driver error is a plain 500.
const settingsWriteExhaustedBody = "{\"code\":\"INTERNAL_ERROR\",\"error\":\"driver: bad connection\"}\n"
