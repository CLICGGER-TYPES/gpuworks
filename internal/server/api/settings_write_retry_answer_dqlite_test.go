//go:build linux && dqlite

package api

// settingsWriteExhaustedBody is the answer to a settings write whose every
// attempt lost its connection, in a build with the cluster runtime: the
// business write gate answers a connection lost on a statement whose COMMIT
// was not sent as CLUSTER_LEADER_CHANGING (store/cluster_answer_dqlite.go,
// ADR 0147 decision 3 A), and writeErr, with no route placing the answer,
// does not let that refusal stand (decision 3 B): 500
// CLUSTER_WRITE_OUTCOME_UNKNOWN with the refusal's code.
const settingsWriteExhaustedBody = "{\"code\":\"CLUSTER_WRITE_OUTCOME_UNKNOWN\",\"error\":\"the request may have taken effect before the cluster refused it (CLUSTER_LEADER_CHANGING); read the result back before doing it again\",\"params\":{\"refused_code\":\"CLUSTER_LEADER_CHANGING\"}}\n"
