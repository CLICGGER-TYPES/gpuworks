package deploy

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// launchConfigKeys are the keys something reads from quick_params: the
// parameter dictionary's rows, of every engine, and the fields of the stored
// configuration (LaunchConfig), which has a few the dictionary does not
// publish (cpu_cores). Any other key is decoded into nothing: no flag, no
// stored value, no reader.
var launchConfigKeys = sync.OnceValue(func() map[string]struct{} {
	keys := map[string]struct{}{}
	for _, definition := range parameterDefinitions {
		keys[definition.Key] = struct{}{}
	}
	config := reflect.TypeFor[LaunchConfig]()
	for i := range config.NumField() {
		if name, _, _ := strings.Cut(config.Field(i).Tag.Get("json"), ","); name != "" && name != "-" {
			keys[name] = struct{}{}
		}
	}
	// Only the server may opt a new launch into automatic defaults.
	delete(keys, AutoTimeoutFlagsKey)
	return keys
})

// refuseUnknownQuickParams refuses a request's quick_params key nothing reads
// (launchConfigKeys): REQUEST_FIELD_UNKNOWN with the key's path in the
// request body, root being where the body holds the deployment, the first by
// name when there are several (ADR 0114 decision 2). Before, the key was
// dropped without a word: a misspelt key, or an engine flag the dictionary
// does not carry, left the deployment running without it (GWKS-1102). A flag
// the dictionary does not carry is written in extra_args.
//
// A key the dictionary has for another engine only is not refused here: it
// is a known key, and validation is where its value on this engine is judged.
func refuseUnknownQuickParams(raw map[string]any, root string) error {
	known := launchConfigKeys()
	for _, key := range slices.Sorted(maps.Keys(raw)) {
		if _, ok := known[key]; ok {
			continue
		}
		field := root + "quick_params." + key
		return messages.NewProductError(messages.ErrorRequestFieldUnknown,
			fmt.Sprintf("request body field %s is not part of this request", field),
			map[string]any{"field": field})
	}
	return nil
}
