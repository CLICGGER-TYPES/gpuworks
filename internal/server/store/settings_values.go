package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// InvalidSettingError is the error for a setting whose value is not one JSON
// value of the type key holds (SETTING_JSON_INVALID, naming the setting).
// cause, when not nil, is why the value was refused.
func InvalidSettingError(key SettingKey, cause error) error {
	text := fmt.Sprintf("setting %q is not valid JSON", key)
	if cause != nil {
		text = fmt.Sprintf("setting %q holds no valid value: %v", key, cause)
	}
	return messages.WrapProductError(messages.ErrorSettingJSONInvalid, text, map[string]any{"setting": string(key)}, cause)
}

// IsInvalidSetting reports whether err is InvalidSettingError's.
func IsInvalidSetting(err error) bool {
	var productErr *messages.ProductError
	return errors.As(err, &productErr) && productErr.Code() == messages.ErrorSettingJSONInvalid
}

// CheckSettingValue says whether raw may be stored under key: it must be one
// JSON value, and a key the store reads must hold the type its reader
// decodes, checked by that same decoder so the write and the read cannot
// disagree. The keys the API decodes itself (deployment, the community
// catalog) are checked there.
func CheckSettingValue(key SettingKey, raw string) error {
	if !json.Valid([]byte(raw)) {
		return InvalidSettingError(key, nil)
	}
	var err error
	switch key {
	case SettingOrphanCleanup:
		_, err = decodeOrphanCleanup(raw)
	case SettingOfficialCatalogs:
		_, err = decodeOfficialCatalogState(raw)
	case SettingUsageReportLastDay:
		_, err = decodeUsageReportLastDay(raw)
	case SettingMCPEnabled:
		err = decodeJSONBoolean(raw)
	case SettingStoragePolicy:
		_, err = decodeStoragePolicy(raw)
	case SettingContainerResources:
		_, err = decodeContainerResourcePolicy(raw)
	case SettingBenchmarkQueue:
		_, err = decodeBenchmarkQueuePolicy(raw)
	case SettingControlPlane:
		_, err = decodeControlPlaneIdentity(raw)
	case SettingTerminalPolicy:
		_, err = decodeTerminalSettings(raw)
	case SettingSecurityPolicy:
		_, err = decodeSecurityPolicy(raw)
	case SettingAccessAddress:
		_, err = decodeAccessAddress(raw)
	case SettingAuthPolicy:
		_, err = auth.DecodePolicySetting(raw)
	case SettingSessionPolicy:
		_, err = auth.DecodeSessionPolicySetting(raw)
	}
	if err != nil {
		return InvalidSettingError(key, err)
	}
	return nil
}

// isJSONNull reports a stored or sent null: encoding/json decodes it into
// any type without an error, so a typed reader would take it for the zero
// value although it is not the type the key holds.
func isJSONNull(raw string) bool {
	return strings.TrimSpace(raw) == "null"
}

// decodeOrphanCleanup reads the orphan_cleanup switch: a JSON boolean.
func decodeOrphanCleanup(raw string) (bool, error) {
	var enabled bool
	if isJSONNull(raw) || json.Unmarshal([]byte(strings.TrimSpace(raw)), &enabled) != nil {
		return false, errors.New("orphan_cleanup must be a JSON boolean")
	}
	return enabled, nil
}

// decodeJSONBoolean accepts a JSON boolean, the type of mcp.enabled (its
// reader compares the stored text with "true").
func decodeJSONBoolean(raw string) error {
	var b bool
	if isJSONNull(raw) || json.Unmarshal([]byte(raw), &b) != nil {
		return errors.New("the value must be a JSON boolean")
	}
	return nil
}

// decodeUsageReportLastDay reads the last reported day: a JSON string.
func decodeUsageReportLastDay(raw string) (string, error) {
	var day string
	if isJSONNull(raw) || json.Unmarshal([]byte(raw), &day) != nil {
		return "", errors.New("usage_report_last_day must be a JSON string")
	}
	return day, nil
}
