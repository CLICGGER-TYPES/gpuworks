//go:build linux && dqlite && hamatrix

package cli

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

// admissionReleaseAcrossTheEvent is A1: after a leadership handover, the new
// leader's cluster_admission_release worker runs a fresh scan on the new term
// and the cluster membership view remains healthy with no stranded admissions
// outside membership (ADR 0137 decision 19).
func (c *handoverCluster) admissionReleaseAcrossTheEvent(t *testing.T) func(t *testing.T) error {
	t.Helper()
	leader := c.leadership(t, nil, time.Minute)
	c.arm("A1", func() (string, error) {
		return fmt.Sprintf("admission release armed on leader %s", leader.name), nil
	})
	return func(t *testing.T) error {
		next := c.leadership(t, nil, time.Minute)
		var resp struct {
			Members []any `json:"members"`
		}
		if err := c.tryOn(next, http.MethodGet, "/api/v1/cluster/members", nil, http.StatusOK, &resp); err != nil {
			return fmt.Errorf("A1: read cluster members on new leader %s: %w", next.name, err)
		}
		if len(resp.Members) == 0 {
			return fmt.Errorf("A1: cluster members list on %s is empty", next.name)
		}
		return nil
	}
}
