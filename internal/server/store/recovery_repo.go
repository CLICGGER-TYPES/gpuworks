package store

import (
	"errors"
	"time"

	"gpuworks.ai/gpuworks/internal/server/recovery/recmodel"
)

var errNilRecoveryStore = errors.New("recovery store is nil")

// RecoveryRepo adapts *Store's node recovery and SSH credential operations to
// recmodel value projections without leaking GORM entities into recovery.
type RecoveryRepo struct {
	st *Store
}

// RecoveryRepo returns the store-backed repository for out-of-band recovery.
func (s *Store) RecoveryRepo() *RecoveryRepo {
	if s == nil {
		return nil
	}
	return &RecoveryRepo{st: s}
}

func (r *RecoveryRepo) NodesNeedingRecovery() ([]recmodel.Node, error) {
	if r == nil || r.st == nil {
		return nil, errNilRecoveryStore
	}
	rows, err := r.st.NodesNeedingRecovery()
	if err != nil {
		return nil, err
	}
	out := make([]recmodel.Node, len(rows))
	for i := range rows {
		out[i] = nodeToRecModel(&rows[i])
	}
	return out, nil
}

func (r *RecoveryRepo) NodeByUUID(uuid string) (*recmodel.Node, error) {
	if r == nil || r.st == nil {
		return nil, errNilRecoveryStore
	}
	n, err := r.st.NodeByUUID(uuid)
	if err != nil {
		return nil, err
	}
	out := nodeToRecModel(n)
	return &out, nil
}

func (r *RecoveryRepo) ClearNodeRecovery(uuid string) error {
	if r == nil || r.st == nil {
		return errNilRecoveryStore
	}
	return r.st.ClearNodeRecovery(uuid)
}

func (r *RecoveryRepo) ClaimNodeRecoveryRound(uuid string, attempts int, lastProbeAt *time.Time, now time.Time) (bool, error) {
	if r == nil || r.st == nil {
		return false, errNilRecoveryStore
	}
	return r.st.ClaimNodeRecoveryRound(uuid, attempts, lastProbeAt, now)
}

func (r *RecoveryRepo) SetNodeRecoveryPhase(uuid, phase string, attempts int, lastProbeAt *time.Time, failure recmodel.RecoveryError) error {
	if r == nil || r.st == nil {
		return errNilRecoveryStore
	}
	return r.st.SetNodeRecoveryPhase(uuid, phase, attempts, lastProbeAt, RecoveryError{Code: failure.Code, Message: failure.Message})
}

func (r *RecoveryRepo) GetNodeSSHCredential(uuid string) (recmodel.SSHCredential, recmodel.SSHSecrets, error) {
	if r == nil || r.st == nil {
		return recmodel.SSHCredential{}, recmodel.SSHSecrets{}, errNilRecoveryStore
	}
	cred, secrets, err := r.st.GetNodeSSHCredential(uuid)
	if err != nil {
		return recmodel.SSHCredential{}, recmodel.SSHSecrets{}, err
	}
	return recmodel.SSHCredential{Host: cred.Host, Port: cred.Port, User: cred.User},
		recmodel.SSHSecrets{Password: secrets.Password, PrivateKeyPEM: secrets.PrivateKeyPEM}, nil
}

func (r *RecoveryRepo) SetNodeSSHCredential(uuid, host string, port int, user string, secrets recmodel.SSHSecrets) error {
	if r == nil || r.st == nil {
		return errNilRecoveryStore
	}
	_, err := r.st.SetNodeSSHCredential(uuid, host, port, user, NodeSSHSecrets{Password: secrets.Password, PrivateKeyPEM: secrets.PrivateKeyPEM})
	return err
}

func (r *RecoveryRepo) SetNodeServerDialAddress(uuid, address string) error {
	if r == nil || r.st == nil {
		return errNilRecoveryStore
	}
	return r.st.SetNodeServerDialAddress(uuid, address)
}

func (r *RecoveryRepo) ProviderInstanceForNode(nodeID uint) (*recmodel.ProviderInstance, error) {
	if r == nil || r.st == nil {
		return nil, errNilRecoveryStore
	}
	linked, err := r.st.ProviderInstanceForNode(nodeID)
	if errors.Is(err, ErrNotFound) {
		return nil, recmodel.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &recmodel.ProviderInstance{ProviderID: linked.ProviderID, ExternalID: linked.ExternalID}, nil
}

func (r *RecoveryRepo) PlatformSSHKey() (recmodel.PlatformSSHKey, string, error) {
	if r == nil || r.st == nil {
		return recmodel.PlatformSSHKey{}, "", errNilRecoveryStore
	}
	row, pem, err := r.st.PlatformSSHKey()
	if err != nil {
		return recmodel.PlatformSSHKey{}, "", err
	}
	return recmodel.PlatformSSHKey{PublicKey: row.PublicKey, Fingerprint: row.Fingerprint}, pem, nil
}

func (r *RecoveryRepo) IsStaleSchedulingGeneration(err error) bool {
	if r == nil || r.st == nil {
		return false
	}
	return errors.Is(err, ErrStaleSchedulingGeneration)
}

func nodeToRecModel(n *Node) recmodel.Node {
	return recmodel.Node{
		ID:                  n.ID,
		UUID:                n.UUID,
		State:               n.State,
		ServerURL:           n.ServerURL,
		Token:               n.Token,
		ConnectMode:         n.ConnectMode,
		ServerDialListen:    n.ServerDialListen,
		ServerDialAddress:   n.ServerDialAddress,
		InstallDir:          n.InstallDir,
		RuntimeDriver:       n.RuntimeDriver,
		RuntimePreference:   n.RuntimePreference,
		RuntimeFallbackFrom: n.RuntimeFallbackFrom,
		RecoveryPhase:       n.RecoveryPhase,
		RecoveryAttempts:    n.RecoveryAttempts,
		LastRecoveryError:   n.LastRecoveryError,
		HasSSHCredential:    n.HasSSHCredential,
		LastSeenAt:          n.LastSeenAt,
		LastProbeAt:         n.LastProbeAt,
	}
}
