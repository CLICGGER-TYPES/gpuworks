package commandlog

import (
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// quotedItem is one quoted string of a list value (['k-one', "k-two"]).
var quotedItem = regexp.MustCompile(`'([^'\n]*)'|"([^"\n]*)"`)

// SecretValues returns the values the redaction of this package would remove
// from a launch: those of variables and flags named as credentials, those
// written in a script, a JSON document or a URL, and tokens recognisable by
// their shape. The names and shapes are the ones the Redact functions use.
// NewMasker decides which of them can be replaced in text.
func SecretValues(env map[string]string, scripts []string, argvs ...[]string) []string {
	var c secretCollector
	for name, value := range env {
		if sensitiveName(name) {
			c.values = append(c.values, value)
			continue
		}
		c.addText(value)
	}
	for _, script := range scripts {
		c.addText(script)
	}
	for _, argv := range argvs {
		c.addArgv(argv)
	}
	slices.Sort(c.values)
	return slices.Compact(c.values)
}

type secretCollector struct{ values []string }

// addArgv reads argv as RedactLaunchArgv does: a credential flag takes every
// word up to the next flag.
func (c *secretCollector) addArgv(argv []string) {
	for i := 0; i < len(argv); i++ {
		if i > 0 && shellCommandFlag.MatchString(argv[i-1]) && !strings.HasPrefix(argv[i], "-") {
			c.addText(argv[i]) // a script, also when it begins with NAME=value
			continue
		}
		word := strings.TrimPrefix(argv[i], "--env=")
		// A name with a blank or shell syntax in it is the start of a script
		// or command line that is one word: its values are read one by one.
		if name, value, ok := strings.Cut(word, "="); ok && !strings.ContainsAny(name, shellSyntax) && sensitiveName(strings.TrimLeft(name, "-")) {
			c.values = append(c.values, value)
			continue
		}
		if !strings.HasPrefix(word, "-") || !sensitiveName(strings.TrimLeft(word, "-")) {
			c.addText(word)
			continue
		}
		// A key may start with "-"; a word that starts with "--" is a flag.
		for first := true; i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "--") && (first || !strings.HasPrefix(argv[i+1], "-")); first = false {
			i++
			c.values = append(c.values, argv[i])
		}
	}
}

// shellSyntax are characters no variable or flag name holds: a word with one
// before its first "=" is a script or a command line, not NAME=value.
const shellSyntax = " \t\r\n;&|()<>{}$`'\""

// shellCommandFlag is the flag a shell takes its script after: -c, -lc, -euc.
var shellCommandFlag = regexp.MustCompile(`^-[a-z]{0,5}c$`)

// addText collects from a script, a command line or a printed configuration.
func (c *secretCollector) addText(text string) {
	if plainWord(text) {
		return
	}
	if trimmed := strings.TrimSpace(text); strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var document any
		if json.Unmarshal([]byte(trimmed), &document) == nil {
			c.addStructured(document, false)
			return
		}
	}
	for _, pattern := range []*regexp.Regexp{quotedKeyValue, namedListValue} {
		for _, groups := range pattern.FindAllStringSubmatch(text, -1) {
			if !sensitiveName(strings.Join(groups[2:len(groups)-1], "")) {
				continue
			}
			for _, item := range quotedItem.FindAllStringSubmatch(groups[len(groups)-1], -1) {
				c.values = append(c.values, item[1]+item[2])
			}
		}
	}
	c.values = append(c.values, knownTokenShape.FindAllString(text, -1)...)
	for _, pattern := range []*regexp.Regexp{sensitiveFlag, sensitiveEnv, sensitiveURL, authHeader} {
		for _, at := range pattern.FindAllStringSubmatchIndex(text, -1) {
			c.addShellValue(text[at[3]:at[1]]) // what follows the first group, the name
		}
	}
	for _, at := range urlUserinfo.FindAllStringSubmatchIndex(text, -1) {
		userinfo := text[at[3] : at[1]-1]
		if _, password, ok := strings.Cut(userinfo, ":"); ok {
			userinfo = password
		}
		c.addShellValue(userinfo)
	}
}

// addShellValue takes a value as a script, a command line or a URL writes it.
func (c *secretCollector) addShellValue(value string) {
	quoted := strings.HasPrefix(value, "'") || strings.HasPrefix(value, `"`)
	value = strings.Trim(value, `'"`)
	if shellReference.MatchString(value) {
		return // the variable's name, not its value
	}
	c.values = append(c.values, value)
	if end := strings.IndexAny(value, ";&|)"); end > 0 && !quoted {
		c.values = append(c.values, strings.TrimRight(value[:end], `'"`))
	}
	if decoded, err := url.PathUnescape(value); err == nil && decoded != value {
		c.values = append(c.values, decoded)
	}
}

// shellReference is a value a shell computes: $NAME, ${NAME}, $(command).
var shellReference = regexp.MustCompile("^(?:\\$[A-Za-z_{(]|`)")

func (c *secretCollector) addStructured(value any, sensitive bool) {
	switch typed := value.(type) {
	case map[string]any:
		for name, child := range typed {
			c.addStructured(child, sensitive || sensitiveName(name))
		}
	case []any:
		for _, child := range typed {
			c.addStructured(child, sensitive)
		}
	case string:
		if sensitive {
			c.values = append(c.values, typed)
			return
		}
		c.addText(typed)
	}
}
