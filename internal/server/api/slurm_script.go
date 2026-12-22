package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster"
)

// slurmClusterSetup answers the commands an administrator runs on the
// cluster for an entry, and where the scripts they fetch are.
func (a *apiHandlers) slurmClusterSetup(w http.ResponseWriter, r *http.Request) {
	setup, err := slurmcluster.SetupOf(a.d.Store.SlurmClusterRepo(), chi.URLParam(r, "uuid"))
	if err != nil {
		writeSlurmErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto.SlurmSetup{
		SetupCommand: setup.Setup, CheckCommand: setup.Check, RemoveCommand: setup.Remove, UninstallAgentsCommand: setup.UninstallAgents,
		SetupURL: setup.ScriptURL, CheckScriptURL: setup.CheckScriptURL, DefaultIntervalSeconds: slurmcluster.DefaultIntervalSeconds,
	})
}

// slurmSetupByToken serves the setup script by the entry's token, which is
// what lets `curl <url> | sudo sh` fetch it without a login, or, for the
// platform's own run on a cloud cluster's manager node, by a one-time code
// (?once=) that works once.
func (a *apiHandlers) slurmSetupByToken(w http.ResponseWriter, r *http.Request) {
	query, repo := r.URL.Query(), a.d.Store.SlurmClusterRepo()
	if code := query.Get("once"); code != "" {
		script, err := a.slurm.SetupScriptByCode(repo, code)
		writeSlurmScript(w, script, err)
		return
	}
	script, err := a.slurm.SetupScriptByToken(repo, query.Get("token"), query.Get(slurmcluster.CheckQuery) != "")
	writeSlurmScript(w, script, err)
}

func (a *apiHandlers) slurmCheckByToken(w http.ResponseWriter, r *http.Request) {
	script, err := slurmcluster.CheckScriptByToken(a.d.Store.SlurmClusterRepo(), r.URL.Query().Get("token"))
	writeSlurmScript(w, script, err)
}

// slurmClusterScript answers the setup script the platform serves the entry's
// controller, as text for an administrator to read before running it, the
// way the Kubernetes manifest is shown: without the enrollment token
// (slurmcluster.ReadableSetupScript).
func (a *apiHandlers) slurmClusterScript(w http.ResponseWriter, r *http.Request) {
	script, err := slurmcluster.ReadableSetupScript(a.d.Store.SlurmClusterRepo(), chi.URLParam(r, "uuid"))
	writeSlurmScript(w, script, err)
}

// writeSlurmScript answers a script, or why there is none.
func writeSlurmScript(w http.ResponseWriter, script string, err error) {
	if err != nil {
		writeSlurmErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(script))
}
