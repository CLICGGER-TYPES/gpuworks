package modelconfig

import (
	"reflect"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

var (
	configKeys = yamlKeys(reflect.TypeOf(Config{}))
	towerKeys  = yamlKeys(reflect.TypeOf(TowerConfig{}))
)

// UnmarshalYAML reads a declaration that states more of config.json than this
// build uses. The names belong to the model's author, not to the catalog, so
// a declaration written for a newer build carries keys this one does not
// know; they are left out and listed by UnknownKeys, also when the document
// around the declaration is decoded with KnownFields. A known key with a
// value of the wrong type is still an error.
func (c *Config) UnmarshalYAML(node *yaml.Node) error {
	type plain Config
	var decoded plain
	if err := node.Decode(&decoded); err != nil {
		return err
	}
	*c = Config(decoded)
	c.unknown = unknownKeys(node, configKeys, "")
	for _, nested := range []struct {
		key    string
		config *Config
	}{{"text_config", c.TextConfig}, {"thinker_config", c.ThinkerConfig}} {
		if nested.config == nil {
			continue
		}
		for _, key := range nested.config.unknown {
			c.unknown = append(c.unknown, nested.key+"."+key)
		}
	}
	for _, key := range []string{"vision_config", "audio_config"} {
		c.unknown = append(c.unknown, unknownKeys(mappingValue(node, key), towerKeys, key+".")...)
	}
	sort.Strings(c.unknown)
	return nil
}

// UnknownKeys lists the keys of a YAML declaration this build has no use for,
// nested ones as "vision_config.key". They record how the declaration was
// read and are never written back or stored.
func (c *Config) UnknownKeys() []string {
	if c == nil {
		return nil
	}
	return c.unknown
}

func yamlKeys(t reflect.Type) map[string]struct{} {
	keys := make(map[string]struct{}, t.NumField())
	for i := range t.NumField() {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ","); name != "" && name != "-" {
			keys[name] = struct{}{}
		}
	}
	return keys
}

func unknownKeys(node *yaml.Node, known map[string]struct{}, prefix string) []string {
	node = resolveAlias(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	var unknown []string
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i]
		if _, ok := known[key.Value]; !ok && key.Tag != "!!merge" {
			unknown = append(unknown, prefix+key.Value)
		}
	}
	return unknown
}

func mappingValue(node *yaml.Node, key string) *yaml.Node {
	node = resolveAlias(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

func resolveAlias(node *yaml.Node) *yaml.Node {
	if node != nil && node.Kind == yaml.AliasNode {
		return node.Alias
	}
	return node
}
