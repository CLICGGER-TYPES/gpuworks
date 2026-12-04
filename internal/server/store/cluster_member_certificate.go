package store

import (
	"context"
	"crypto/x509"
	"errors"
)

// PresentedDatabaseCertificate is the member certificate this member's
// database process presents to a connection now. A renewal is installed in a
// file that process may reread or may take only at its next start
// (docs/adr/0119); this observation tells which. It errs on a store without
// a replicated database.
func (s *Store) PresentedDatabaseCertificate(ctx context.Context) (*x509.Certificate, error) {
	if s == nil || s.presentedDatabaseCertificate == nil {
		return nil, errors.New("no replicated database process to observe")
	}
	return s.presentedDatabaseCertificate(ctx)
}
