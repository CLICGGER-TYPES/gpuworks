//go:build linux && dqlite

package materials

import (
	"errors"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// Veto is a verdict about this member's material that a replication
// cycle carries until it is enforced. A repair never erases it. It is
// enforced either when the cycle commits a new publication, by invalidating
// eligibility at that moment (every proof begun against the old publication
// is closed, later proofs are not), or, when the cycle commits none, by the
// cycle's result closing its pass.
type Veto struct {
	err   error
	cause materialmodel.AdmissionCloseCause
	// enforced is set once the verdict closed the member at a publication.
	enforced bool
}

// with adds another verdict; the first one found names the close.
func (v Veto) with(err error, cause materialmodel.AdmissionCloseCause) Veto {
	if v.err == nil {
		return Veto{err: err, cause: cause}
	}
	return Veto{err: errors.Join(v.err, err), cause: v.cause}
}

// enforceAtPublication closes the member on the verdict, if there is one,
// when a new publication of its manifest has just committed. The pass will
// not report the verdict, so it is logged here.
func (s *Service) EnforceAtPublication(v *Veto) {
	if v.err == nil || v.enforced {
		return
	}
	v.enforced = true
	if s.Host.Log != nil {
		s.Host.Log.Warn("cluster material republished after a verdict; proofs made before the publication are closed",
			"err", v.err, "caller", string(v.cause))
	}
	s.invalidateOutcome(v.cause, PassOutcomeOf(v.err).Verdict())
}

// result is the cycle's result: its own error once the verdict was enforced
// at a publication, otherwise the verdict joined to it, so that its pass
// closes on the verdict. Without a verdict the error keeps its identity.
func (v Veto) result(err error) error {
	if v.enforced {
		return err
	}
	return StartupResult(v.err, err)
}
