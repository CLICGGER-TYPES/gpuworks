package slurmcluster

import (
	"net/url"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/slurmboot"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster/slurmmodel"
)

// The scripts an administrator runs on an entry's Slurm controller, and the
// commands that fetch them (slurmboot renders both). The commands and the
// setup script carry the entry's enrollment token, so who is shown them is
// the caller's to decide; ReadableSetupScript is the one text without it.

// CheckQuery is the query parameter that says a setup script is fetched to
// check only (slurmboot.CheckQuery).
const CheckQuery = slurmboot.CheckQuery

// RedactedToken stands for the enrollment token in the script an
// administrator reads.
const RedactedToken = "REDACTED-ENROLLMENT-TOKEN"

// EntryStore reads one entry, or answers slurmmodel.ErrNotFound.
type EntryStore interface {
	SlurmClusterByUUID(uuid string) (slurmmodel.Cluster, error)
}

// TokenStore reads the entry an enrollment token belongs to, revoked or not,
// or answers slurmmodel.ErrTokenUnknown.
type TokenStore interface {
	SlurmClusterByAnyToken(token string) (slurmmodel.Cluster, error)
}

// CodeStore reads the entry a one-time code was issued for, or answers
// slurmmodel.ErrNotFound.
type CodeStore interface {
	SlurmClusterByID(id uint) (slurmmodel.Cluster, error)
}

// scriptParams are the script parameters of an entry.
func scriptParams(c Cluster) slurmboot.Params {
	return slurmboot.Params{ServerURL: c.ServerURL, Token: c.Token, RunAs: c.RunAs, InstallDir: c.InstallDir, ScriptDir: c.ScriptDir}
}

// Commands are what an administrator runs as root on the entry's Slurm
// controller. Setup and Check are empty for a revoked entry, which takes no
// new nodes; taking the health check out again must stay possible.
type Commands struct {
	Setup, Check, Remove, UninstallAgents string
}

// CommandsOf are the commands of the entry c.
func CommandsOf(c Cluster) Commands {
	out := Commands{Remove: slurmboot.RemoveCommand(c.ServerURL, c.Token), UninstallAgents: slurmboot.UninstallAgentsCommand(c.ServerURL, c.Token)}
	if c.RevokedAt == nil {
		out.Setup = slurmboot.SetupCommand(c.ServerURL, c.Token)
		out.Check = slurmboot.CheckCommand(c.ServerURL, c.Token)
	}
	return out
}

// Setup is an entry's commands and where the scripts they fetch are; a
// revoked entry has no URLs.
type Setup struct {
	Commands
	ScriptURL, CheckScriptURL string
}

// SetupOf is the setup of the entry uuid, KindNotFound when there is none.
func SetupOf(st EntryStore, uuid string) (Setup, error) {
	c, err := st.SlurmClusterByUUID(uuid)
	if err != nil {
		return Setup{}, lookup(err)
	}
	out := Setup{Commands: CommandsOf(c)}
	if c.RevokedAt == nil {
		out.ScriptURL, out.CheckScriptURL = scriptURL(c, "setup.sh"), scriptURL(c, "check.sh")
	}
	return out, nil
}

// scriptURL is where a script of the entry is served.
func scriptURL(c Cluster, name string) string {
	return strings.TrimRight(c.ServerURL, "/") + "/slurm/" + name + "?token=" + url.QueryEscape(c.Token)
}

// SetupScriptByToken is the setup script for whoever holds the entry's
// enrollment token, which is the script's own secret. A revoked entry still
// has it: the script that takes the health check out again must stay
// reachable. The fetch counts as the setup having run, whatever the script
// then is, unless checkOnly.
func (m *Memory) SetupScriptByToken(st TokenStore, token string, checkOnly bool) (string, error) {
	c, err := st.SlurmClusterByAnyToken(token)
	if err != nil {
		return "", lookup(err)
	}
	if !checkOnly {
		m.SetupRan(c.ID)
	}
	return render(c, slurmboot.SetupScript)
}

// SetupScriptByCode is the setup script for the platform's own run on a cloud
// cluster's manager node, by the one-time code it was given (IssueSetupCode).
// The code is spent whatever comes of it, and the fetch does not count as the
// setup having run: the run says so itself.
func (m *Memory) SetupScriptByCode(st CodeStore, code string) (string, error) {
	id, ok := m.TakeSetupCode(code)
	if !ok {
		return "", lookup(slurmmodel.ErrTokenUnknown)
	}
	c, err := st.SlurmClusterByID(id)
	if err != nil {
		return "", lookup(err)
	}
	return render(c, slurmboot.SetupScript)
}

// CheckScriptByToken is the health check program, for the same holder as
// SetupScriptByToken; it carries no token.
func CheckScriptByToken(st TokenStore, token string) (string, error) {
	c, err := st.SlurmClusterByAnyToken(token)
	if err != nil {
		return "", lookup(err)
	}
	return render(c, slurmboot.CheckScript)
}

// ReadableSetupScript is the setup script of the entry uuid for an
// administrator to read before running it: as it is served, except that
// RedactedToken stands where the enrollment token is. The commands that carry
// the token are the ones to copy; a text that is read, scrolled and pasted
// around is no place for it.
func ReadableSetupScript(st EntryStore, uuid string) (string, error) {
	c, err := st.SlurmClusterByUUID(uuid)
	if err != nil {
		return "", lookup(err)
	}
	c.Token = RedactedToken
	return render(c, slurmboot.SetupScript)
}

// render is a script of the entry c, KindInternal when its stored settings
// are not ones a script can carry.
func render(c Cluster, script func(slurmboot.Params) string) (string, error) {
	params := scriptParams(c)
	if err := params.Validate(); err != nil {
		return "", internal(err)
	}
	return script(params), nil
}
