package api

import (
	"fmt"
	"net/url"
	"strconv"
)

func monitorSignalBound(q url.Values, name, alias string, fallback int64) (int64, error) {
	value, supplied := fallback, false
	for _, key := range []string{name, alias} {
		for _, raw := range q[key] {
			parsed, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || parsed <= 0 {
				return 0, fmt.Errorf("%s (alias %s) is positive Unix milliseconds", name, alias)
			}
			if supplied && parsed != value {
				return 0, fmt.Errorf("%s and %s must name the same Unix milliseconds", name, alias)
			}
			value, supplied = parsed, true
		}
	}
	if value <= 0 {
		return 0, fmt.Errorf("%s (alias %s) is required as positive Unix milliseconds", name, alias)
	}
	return value, nil
}
