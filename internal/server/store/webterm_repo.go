package store

import "gpuworks.ai/gpuworks/internal/server/webterm"

// WebTermRepo adapts *Store's terminal policy and audit table to webterm.Sessions
// without leaking GORM entities into webterm.
type WebTermRepo struct {
	st *Store
}

// WebTermRepo returns the store-backed session repository for webterm.
func (s *Store) WebTermRepo() *WebTermRepo {
	return &WebTermRepo{st: s}
}

func (r *WebTermRepo) TerminalSettings() webterm.Settings {
	cfg := r.st.TerminalSettings()
	return webterm.Settings{
		Enabled:        cfg.Enabled,
		IdleTimeoutMin: cfg.IdleTimeoutMin,
		GraceSec:       cfg.GraceSec,
		MaxPerNode:     cfg.MaxPerNode,
		MaxGlobal:      cfg.MaxGlobal,
	}
}

func (r *WebTermRepo) CreateTerminalSession(rec *webterm.SessionRecord) (*webterm.SessionRecord, error) {
	created, err := r.st.CreateTerminalSession(&TerminalSession{
		UserID:   rec.UserID,
		Username: rec.Username,
		NodeUUID: rec.NodeUUID,
		Target:   rec.Target,
		Ref:      rec.Ref,
		ClientIP: rec.ClientIP,
	})
	if err != nil {
		return nil, err
	}
	out := *rec
	out.ID = created.ID
	return &out, nil
}

func (r *WebTermRepo) CloseTerminalSession(id uint, bytesIn, bytesOut int64, reason string) error {
	return r.st.CloseTerminalSession(id, bytesIn, bytesOut, reason)
}
