package store

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"gorm.io/gorm"
)

// manualPortPattern is the API port flag of a manual command as the launch
// rewrote it when this migration was written (deploy.replaceManualCommandPort):
// the flag after a line start or a blank, then its value after blanks or "=".
// It is a copy, frozen with the migration.
var manualPortPattern = regexp.MustCompile(`(?m)(^|[ \t])--port(?:[ \t]+|=)([^ \t\r\n;|&]+)`)

// manualPortVariable is the API port variable a manual command expands to the
// port the platform assigned.
const manualPortVariable = "${GPUWORKS_API_PORT}"

// migrateManualCommandPortVariable is migration 332. A manual command's API
// port used to be replaced by the port the platform assigned, whatever number
// it wrote; the deploy form seeded every single-node script with the
// preview's placeholder (--port 30000). A number a single-node manual command
// writes is now the port the deployment asks for (ADR 0020, revision of
// 2026-12-21), so each one stored before is rewritten as the variable: it
// expands to the assigned port, the argv the deployment always ran.
//
// It covers the single-node, non-PD deployments (the only ones that ask for a
// port) and the single-node, non-PD inference specs whose own manual command
// new deployments copy. A value that is not a number (a variable) is left as
// it is, so is every other key of the override document; a document that does
// not decode, a JSON argv and every other mode are untouched. Running it again
// changes nothing.
func migrateManualCommandPortVariable(db *gorm.DB) error {
	if db.Migrator().HasTable("deployments") {
		type row struct {
			ID        uint
			NNodes    int    `gorm:"column:n_nodes"`
			Placement string `gorm:"column:placement"`
			Overrides string `gorm:"column:container_overrides"`
		}
		var rows []row
		if err := db.Table("deployments").Select("id, n_nodes, placement, container_overrides").
			Where("container_overrides LIKE ?", "%manual%").Find(&rows).Error; err != nil {
			return err
		}
		for _, r := range rows {
			if r.NNodes > 1 || placementStatesPD(r.Placement) {
				continue
			}
			rewritten, changed := manualOverridesWithPortVariable(r.Overrides)
			if !changed {
				continue
			}
			if err := db.Table("deployments").Where("id = ?", r.ID).Update("container_overrides", rewritten).Error; err != nil {
				return err
			}
		}
	}
	if db.Migrator().HasTable("inference_specs") && db.Migrator().HasColumn("inference_specs", "manual_command") {
		type row struct {
			ID            uint
			ManualCommand string `gorm:"column:manual_command"`
			MultiNode     string `gorm:"column:multi_node"`
			PDMode        string `gorm:"column:pd_mode"`
		}
		var rows []row
		specs := db.Table("inference_specs").Select("id, manual_command, multi_node, pd_mode").
			Where("manual_command <> ''")
		// A marketplace original must match the signed file. A private copy
		// must match its recorded config digest. Rewriting either in place
		// would make deployment verification reject it after the upgrade.
		if db.Migrator().HasTable("community_releases") {
			specs = specs.Where("source <> ?", CommunitySpecSource).
				Where("id NOT IN (SELECT private_id FROM private_origins)")
		}
		if err := specs.Find(&rows).Error; err != nil {
			return err
		}
		for _, r := range rows {
			if strings.TrimSpace(r.PDMode) != "" || !singleNodeShape(r.MultiNode) || strings.HasPrefix(strings.TrimSpace(r.ManualCommand), "[") {
				continue
			}
			rewritten, changed := manualScriptWithPortVariable(r.ManualCommand)
			if !changed {
				continue
			}
			if err := db.Table("inference_specs").Where("id = ?", r.ID).Update("manual_command", rewritten).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// placementStatesPD reports whether a stored placement document is a PD one.
func placementStatesPD(placement string) bool {
	if !strings.Contains(placement, `"pd"`) {
		return false
	}
	var document map[string]json.RawMessage
	if json.Unmarshal([]byte(placement), &document) != nil {
		return false
	}
	pd, ok := document["pd"]
	return ok && strings.TrimSpace(string(pd)) != "null"
}

// singleNodeShape reports whether a spec's multi-node shape is absent or
// spans one node.
func singleNodeShape(shape string) bool {
	shape = strings.TrimSpace(shape)
	if shape == "" || shape == "null" {
		return true
	}
	var decoded struct {
		Nodes int `json:"nodes"`
	}
	if json.Unmarshal([]byte(shape), &decoded) != nil {
		return false
	}
	return decoded.Nodes <= 1
}

// manualOverridesWithPortVariable rewrites the manual script of a container
// override document, keeping every other key as it was read.
func manualOverridesWithPortVariable(overrides string) (string, bool) {
	var document map[string]json.RawMessage
	if json.Unmarshal([]byte(overrides), &document) != nil {
		return overrides, false
	}
	var mode, script string
	if json.Unmarshal(document["command_mode"], &mode) != nil || mode != "manual" {
		return overrides, false
	}
	if json.Unmarshal(document["cmd_display"], &script) != nil || strings.HasPrefix(strings.TrimSpace(script), "[") {
		return overrides, false
	}
	rewritten, changed := manualScriptWithPortVariable(script)
	if !changed {
		return overrides, false
	}
	encoded, err := json.Marshal(rewritten)
	if err != nil {
		return overrides, false
	}
	document["cmd_display"] = encoded
	out, err := json.Marshal(document)
	if err != nil {
		return overrides, false
	}
	return string(out), true
}

// manualScriptWithPortVariable writes every number a script gives the API
// port flag as the API port variable.
func manualScriptWithPortVariable(script string) (string, bool) {
	changed := false
	out := manualPortPattern.ReplaceAllStringFunc(script, func(match string) string {
		parts := manualPortPattern.FindStringSubmatch(match)
		if _, err := strconv.Atoi(strings.Trim(parts[2], `"'`)); err != nil {
			return match
		}
		changed = true
		return parts[1] + "--port " + manualPortVariable
	})
	return out, changed
}
