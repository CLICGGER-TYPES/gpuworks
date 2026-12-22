package slurmcluster

import (
	"cmp"
	"errors"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/slurmboot"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster/slurmmodel"
)

// What a new entry takes for the fields its request leaves empty.
const (
	DefaultRunAs                 = slurmboot.DefaultRunAs
	DefaultInstallDir            = slurmboot.DefaultInstallDir
	DefaultScriptDir             = slurmboot.DefaultScriptDir
	DefaultIdleReturnSeconds     = slurmmodel.DefaultIdleReturnSeconds
	DefaultPendingTimeoutSeconds = slurmmodel.DefaultPendingTimeoutSeconds
)

// DefaultIntervalSeconds is the health check interval the setup writes when
// the cluster has none of its own.
const DefaultIntervalSeconds = slurmboot.DefaultIntervalSeconds

// Bounds of the settings an entry hands its agents.
const (
	IdleReturnMinSeconds     = 1
	IdleReturnMaxSeconds     = 24 * 60 * 60
	PendingTimeoutMinSeconds = 30
	PendingTimeoutMaxSeconds = 24 * 60 * 60
)

// CreateStore is the store as Create uses it.
type CreateStore interface {
	// HasProvider says whether the cloud account exists.
	HasProvider(id uint) (bool, error)
	// CreateSlurmCluster stores the entry with a fresh enrollment token, or
	// answers slurmmodel.ErrNameTaken or ErrSourceTaken.
	CreateSlurmCluster(c slurmmodel.Cluster) (slurmmodel.Cluster, error)
}

// NewEntry is the entry asked for. Empty and nil fields take the defaults;
// ProviderID and ProviderClusterID name the cloud account's cluster the entry
// is made from, both or neither.
type NewEntry struct {
	Name, ServerURL                          string
	RunAs, AccountUser                       string
	InstallDir, ScriptDir                    string
	SbatchArgs                               string
	IdleReturnSeconds, PendingTimeoutSeconds *int
	ProviderID                               *uint
	ProviderClusterID                        string
}

// Create makes an entry and returns it as stored. It is KindInvalid for a
// setting that cannot be used and KindConflict when another entry has the
// name or was made from the same cloud cluster; a refused one stores nothing.
func Create(st CreateStore, req NewEntry) (Cluster, error) {
	c := Cluster{
		Name:                  strings.TrimSpace(req.Name),
		ServerURL:             strings.TrimRight(strings.TrimSpace(req.ServerURL), "/"),
		RunAs:                 cmp.Or(strings.TrimSpace(req.RunAs), DefaultRunAs),
		AccountUser:           strings.TrimSpace(req.AccountUser),
		InstallDir:            cmp.Or(strings.TrimSpace(req.InstallDir), DefaultInstallDir),
		ScriptDir:             cmp.Or(strings.TrimSpace(req.ScriptDir), DefaultScriptDir),
		SbatchArgs:            strings.TrimSpace(req.SbatchArgs),
		IdleReturnSeconds:     DefaultIdleReturnSeconds,
		PendingTimeoutSeconds: DefaultPendingTimeoutSeconds,
	}
	if req.IdleReturnSeconds != nil {
		c.IdleReturnSeconds = *req.IdleReturnSeconds
	}
	if req.PendingTimeoutSeconds != nil {
		c.PendingTimeoutSeconds = *req.PendingTimeoutSeconds
	}
	source := strings.TrimSpace(req.ProviderClusterID)
	if (req.ProviderID == nil) != (source == "") {
		return Cluster{}, invalid("provider_cluster_id", "give provider_id and provider_cluster_id together")
	}
	if req.ProviderID != nil {
		c.ProviderID, c.ProviderClusterID = req.ProviderID, source
		found, err := st.HasProvider(*c.ProviderID)
		if err != nil {
			return Cluster{}, internal(err)
		}
		if !found {
			return Cluster{}, invalid("provider_id", "no such cloud account")
		}
	}
	if err := validate(c); err != nil {
		return Cluster{}, err
	}
	created, err := st.CreateSlurmCluster(c)
	switch {
	case errors.Is(err, slurmmodel.ErrNameTaken):
		return Cluster{}, nameTaken(c.Name)
	case errors.Is(err, slurmmodel.ErrSourceTaken):
		return Cluster{}, conflict(messages.ErrorSlurmClusterSourceTaken, err.Error(), map[string]any{"cluster": c.ProviderClusterID})
	case err != nil:
		return Cluster{}, internal(err)
	}
	return created, nil
}

// EditStore is the store as Edit uses it.
type EditStore interface {
	EntryStore
	// UpdateSlurmCluster writes the editable settings onto the entry with c's
	// UUID, or answers slurmmodel.ErrNotFound or ErrNameTaken.
	UpdateSlurmCluster(c slurmmodel.Cluster) (slurmmodel.Cluster, error)
}

// Changes are the settings an edit sends; nil leaves one as it is. The server
// URL, the agents' account and the two directories cannot be edited: the
// scripts on the nodes name them.
type Changes struct {
	Name, AccountUser, SbatchArgs            *string
	IdleReturnSeconds, PendingTimeoutSeconds *int
}

// Edit changes the settings of the entry uuid and returns it as stored, with
// the JSON names of the settings that changed, sorted. It is KindNotFound
// when there is no such entry, KindInvalid when the entry as it would be has
// a setting that cannot be used, and KindConflict when another entry has the
// name; a refused edit stores nothing.
func Edit(st EditStore, uuid string, req Changes) (Cluster, []string, error) {
	old, err := st.SlurmClusterByUUID(uuid)
	if err != nil {
		return Cluster{}, nil, lookup(err)
	}
	c := old
	text := func(dst *string, v *string) {
		if v != nil {
			*dst = strings.TrimSpace(*v)
		}
	}
	text(&c.Name, req.Name)
	text(&c.AccountUser, req.AccountUser)
	text(&c.SbatchArgs, req.SbatchArgs)
	if req.IdleReturnSeconds != nil {
		c.IdleReturnSeconds = *req.IdleReturnSeconds
	}
	if req.PendingTimeoutSeconds != nil {
		c.PendingTimeoutSeconds = *req.PendingTimeoutSeconds
	}
	if err := validate(c); err != nil {
		return Cluster{}, nil, err
	}
	updated, err := st.UpdateSlurmCluster(c)
	switch {
	case errors.Is(err, slurmmodel.ErrNameTaken):
		return Cluster{}, nil, nameTaken(c.Name)
	case err != nil:
		return Cluster{}, nil, lookup(err)
	}
	return updated, changedFields(old, updated), nil
}

func nameTaken(name string) error {
	return conflict(messages.ErrorSlurmClusterNameTaken, "another Slurm cluster is named "+name, map[string]any{"name": name})
}

// changedFields names, by their JSON names and sorted, the editable settings
// that differ between two versions of an entry.
func changedFields(a, b Cluster) []string {
	out := []string{}
	add := func(name string, differ bool) {
		if differ {
			out = append(out, name)
		}
	}
	add("name", a.Name != b.Name)
	add("account_user", a.AccountUser != b.AccountUser)
	add("sbatch_args", a.SbatchArgs != b.SbatchArgs)
	add("idle_return_seconds", a.IdleReturnSeconds != b.IdleReturnSeconds)
	add("pending_timeout_seconds", a.PendingTimeoutSeconds != b.PendingTimeoutSeconds)
	sort.Strings(out)
	return out
}

// paramFields maps a script parameter to the request field it came from.
var paramFields = map[string]string{
	"ServerURL": "server_url", "RunAs": "run_as", "InstallDir": "install_dir", "ScriptDir": "script_dir", "Token": "token",
}

var accountPattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// validate checks an entry's settings, creating or editing it. The token is
// not judged: a new entry has none yet.
func validate(c Cluster) error {
	if c.Name == "" || len(c.Name) > 128 {
		return invalid("name", "must be 1 to 128 bytes")
	}
	probe := scriptParams(c)
	probe.Token = "x"
	if err := probe.Validate(); err != nil {
		var field *slurmboot.FieldError
		if errors.As(err, &field) {
			return invalid(paramFields[field.Field], field.Reason)
		}
		return invalid("server_url", err.Error())
	}
	if c.AccountUser != "" && !accountPattern.MatchString(c.AccountUser) {
		return invalid("account_user", "must be a login name: lower case letters, digits, _ and -, starting with a letter or _")
	}
	if len(c.SbatchArgs) > 512 || strings.IndexFunc(c.SbatchArgs, unicode.IsControl) >= 0 {
		return invalid("sbatch_args", "must be at most 512 characters on one line")
	}
	if c.IdleReturnSeconds < IdleReturnMinSeconds || c.IdleReturnSeconds > IdleReturnMaxSeconds {
		return invalid("idle_return_seconds", "must be between 1 and 86400")
	}
	if c.PendingTimeoutSeconds < PendingTimeoutMinSeconds || c.PendingTimeoutSeconds > PendingTimeoutMaxSeconds {
		return invalid("pending_timeout_seconds", "must be between 30 and 86400")
	}
	return nil
}
