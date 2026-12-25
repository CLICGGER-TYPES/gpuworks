package selfinstall

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// DropInOwner is implemented by whoever writes systemd drop-ins for the
// server's unit: an InstallHook that calls WriteDropIn, or the cluster
// commands for a member's unit. DropIns names, without ".conf", every
// drop-in it writes or has ever written there, including names a later
// release no longer writes, so a newer binary still recognises what an
// older one left. WriteDropIn refuses a name its writer does not declare.
//
// Uninstall removes a drop-in in the unit's own directory
// (<unit dir>/<unit>.service.d/) whose name is declared and whose content
// stays within CheckDropInContent, edited or not, as install and upgrade
// overwrite it; every other .conf for the unit refuses the uninstall
// (docs/adr/0113-uninstall-removes-product-drop-ins.md).
type DropInOwner interface {
	DropIns() []string
}

// ErrDropInContent reports drop-in content outside the closed set the
// product writes (CheckDropInContent).
var ErrDropInContent = errors.New("drop-in content is outside what the product writes")

// ErrServiceOverrides reports systemd drop-ins that may change what a unit
// runs, so uninstall cannot establish from the unit alone that it is this
// installation's (CheckUninstallServiceOverrides).
var ErrServiceOverrides = errors.New("cannot establish service ownership with systemd overrides")

// legacyServeEnv are the settings units older than server.yaml passed to
// `serve` with Environment=. serve no longer reads them and refuses to start
// without --config while one is set (cli's refusePreServerYAMLEnv), so a
// product drop-in may not set them: on the unit install writes they would
// only look like a setting.
var legacyServeEnv = []string{"GPUWORKS_DATA_DIR", "GPUWORKS_ADDR", "GPUWORKS_TRUSTED_PROXIES"}

// envName is the variable names an Environment= word of a product drop-in
// may set: no escape, quote or specifier a systemd version could read
// differently.
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// CheckDropInContent refuses drop-in content outside the closed set the
// product writes for the server's unit: the [Service] section header,
// ExecStartPre=, KillMode=, and Environment= whose words are each
// NAME=value with NAME none of GPUWORKS_DATA_DIR, GPUWORKS_ADDR and
// GPUWORKS_TRUSTED_PROXIES. Everything else is refused, User=, Group=,
// EnvironmentFile=, other sections and lines it cannot parse included, so
// nothing it accepts can change what the unit runs, as which account, or
// on which data.
//
// It reads the content as systemd does: comment lines ("#", ";") and blank
// lines dropped, blanks allowed around "=", a line ending in a backslash
// joined with the next by a blank, keys compared whole (ExecStartPre= is
// not ExecStart=). systemd versions differ on a comment line inside a
// continuation: recent ones skip it and the continuation goes on, older
// ones take it as part of the value, so a comment line without a trailing
// backslash ends the assignment there. The content is read both ways, and
// either reading refusing a line refuses it. The error names the first line
// refused.
//
// Where systemd 255 ends a line differently from a plain split on "\n",
// the content is refused rather than read: a NUL byte or a carriage return
// not followed by a line feed (systemd ends the line there, so what follows
// would be an assignment of its own), a line ending in two or more
// backslashes (systemd reads an even number as escaped backslashes, not a
// continuation), and a backslash followed by blanks at the end of a line
// (systemd continues only a line whose last character is the backslash).
// The product writes none of these.
//
// WriteDropIn calls it before writing; uninstall before it treats a
// declared drop-in as the product's
// (docs/adr/0113-uninstall-removes-product-drop-ins.md).
func CheckDropInContent(content string) error {
	if n := strings.IndexByte(content, 0); n >= 0 {
		return fmt.Errorf("%w: line %d holds a NUL byte, which systemd reads as the end of the line", ErrDropInContent, lineOf(content, n))
	}
	content = strings.ReplaceAll(content, "\r\n", "\n")
	if n := strings.IndexByte(content, '\r'); n >= 0 {
		return fmt.Errorf("%w: line %d holds a carriage return without a line feed, which systemd reads as the end of the line", ErrDropInContent, lineOf(content, n))
	}
	for n, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if t := strings.TrimRight(raw, " \t"); t != raw && strings.HasSuffix(t, `\`) {
			return fmt.Errorf("%w: line %d %q has blanks after a trailing backslash, which systemd does not read as a continuation", ErrDropInContent, n+1, line)
		}
		if strings.HasSuffix(line, `\\`) {
			return fmt.Errorf("%w: line %d %q ends in more than one backslash, which systemd reads as escaped backslashes rather than a continuation", ErrDropInContent, n+1, line)
		}
	}
	for _, skipComments := range []bool{true, false} {
		if err := checkDropInLines(dropInLines(content, skipComments)); err != nil {
			return err
		}
	}
	return nil
}

// lineOf is the number of the line of content that byte offset n is on.
func lineOf(content string, n int) int {
	return strings.Count(content[:n], "\n") + 1
}

// dropInLine is one line of a drop-in as a reading sees it, with the
// number of the physical line it starts on.
type dropInLine struct {
	num  int
	text string
}

// dropInLines is content's logical lines, trimmed, without comments and
// blank lines: physical lines joined at a trailing backslash by a blank.
// skipComments is whether a comment line inside a continuation is skipped
// (recent systemd) or taken as part of the value (older systemd).
func dropInLines(content string, skipComments bool) []dropInLine {
	var out []dropInLine
	var cur *dropInLine
	for n, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" && cur == nil {
			continue
		}
		comment := strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";")
		if comment && (cur == nil || skipComments) {
			continue
		}
		body, more := strings.CutSuffix(line, `\`)
		if cur == nil {
			cur = &dropInLine{num: n + 1, text: body}
		} else {
			cur.text += " " + body
		}
		if !more {
			out = append(out, dropInLine{num: cur.num, text: strings.TrimSpace(cur.text)})
			cur = nil
		}
	}
	if cur != nil {
		out = append(out, dropInLine{num: cur.num, text: strings.TrimSpace(cur.text)})
	}
	return out
}

// checkDropInLines refuses the first line outside the allowlist.
func checkDropInLines(lines []dropInLine) error {
	inService := false
	for _, line := range lines {
		refuse := func(why string) error {
			return fmt.Errorf("%w: line %d %q %s", ErrDropInContent, line.num, line.text, why)
		}
		if strings.HasPrefix(line.text, "[") {
			if line.text != "[Service]" {
				return refuse("is not the [Service] section")
			}
			inService = true
			continue
		}
		key, value, ok := strings.Cut(line.text, "=")
		if !ok {
			return refuse("is not an assignment")
		}
		if !inService {
			return refuse("is outside the [Service] section")
		}
		switch key = strings.TrimSpace(key); key {
		case "ExecStartPre", "KillMode":
		case "TimeoutStopSec":
			if !dropInStopTimeout(strings.TrimSpace(value)) {
				return refuse("is not one to four digits of whole seconds followed by \"s\", the stop bound a product drop-in writes")
			}
		case "Environment":
			if err := checkDropInEnvironment(strings.TrimSpace(value)); err != nil {
				return refuse(err.Error())
			}
		default:
			return refuse("sets " + key + "=, which a product drop-in does not")
		}
	}
	return nil
}

// dropInStopTimeout reports whether value is a stop bound as
// StopTimeoutDropIn writes it: a positive whole number of seconds, one to
// four digits without a leading zero, followed by "s". Zero, which systemd
// reads as no limit, and a bound long enough to amount to none are refused,
// as is every other way systemd could read a time span.
func dropInStopTimeout(value string) bool {
	digits, ok := strings.CutSuffix(value, "s")
	if !ok || len(digits) < 1 || len(digits) > 4 || digits[0] == '0' {
		return false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// checkDropInEnvironment refuses an Environment= value that is not one or
// more NAME=value words, split as systemd splits them, or that sets one of
// legacyServeEnv. An empty value, which resets the unit's environment, is
// refused too.
func checkDropInEnvironment(value string) error {
	words, err := environmentWords(value)
	if err != nil {
		return err
	}
	if len(words) == 0 {
		return errors.New("resets the environment")
	}
	for _, word := range words {
		name, _, ok := strings.Cut(word, "=")
		if !ok || !envName.MatchString(name) {
			return fmt.Errorf("holds %q, which is not NAME=value", word)
		}
		if slices.Contains(legacyServeEnv, name) {
			return fmt.Errorf("sets %s, which only units written before server.yaml passed to serve", name)
		}
	}
	return nil
}

// environmentWords splits an Environment= value into words as systemd
// does: blanks separate words, and single or double quotes keep blanks in
// one. A backslash, whose reading depends on escape rules this does not
// reproduce, and an unclosed quote are refused. Of the specifiers only %n
// is allowed: the enterprise license drop-in names the unit's copy
// directory with it, and systemd expands it to the unit's name, which
// holds no blank, quote or "=", so it cannot change how the value splits
// into words; envName keeps it out of a variable's name. Any other "%"
// (%% included) is refused.
func environmentWords(value string) ([]string, error) {
	if strings.Contains(value, `\`) {
		return nil, errors.New("holds a backslash, which a product drop-in does not")
	}
	for rest := value; ; {
		n := strings.IndexByte(rest, '%')
		if n < 0 {
			break
		}
		if !strings.HasPrefix(rest[n:], "%n") {
			return nil, errors.New("holds a specifier other than %n, which a product drop-in does not")
		}
		rest = rest[n+2:]
	}
	var words []string
	var word strings.Builder
	inWord := false
	var quote rune
	for _, r := range value {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote, inWord = r, true
		case r == ' ' || r == '\t':
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, errors.New("has an unclosed quote")
	}
	if inWord {
		words = append(words, word.String())
	}
	return words, nil
}

// systemdSearchPaths are the directories systemd looks for a system unit's
// drop-ins in, in its own order (systemd.unit(5)).
var systemdSearchPaths = []string{
	"/etc/systemd/system.control", "/run/systemd/system.control",
	"/run/systemd/transient", "/run/systemd/generator.early",
	"/etc/systemd/system", "/etc/systemd/system.attached",
	"/run/systemd/system", "/run/systemd/system.attached",
	"/run/systemd/generator", "/usr/local/lib/systemd/system",
	"/usr/lib/systemd/system", "/lib/systemd/system", "/run/systemd/generator.late",
}

// unitDropInDir is the unit's own drop-in directory, the one directory the
// product writes into: <unit file's directory>/<unit>.d, cleaned.
func unitDropInDir(unitPath string) string {
	return filepath.Clean(unitPath + ".d")
}

// unitDropIns is what systemd would read beside the unit at unitPath:
// product, the drop-ins in the unit's own directory that carry one of the
// names in names and whose content CheckDropInContent accepts, and refused,
// every other .conf in any search path or prefix directory, each a path
// with the reason when it is a declared name. Files whose names begin with
// "." are skipped, as systemd skips them.
func unitDropIns(unitPath string, names []string, searchDirs []string) (product, refused []string, err error) {
	if len(searchDirs) == 0 {
		searchDirs = systemdSearchPaths
	}
	own := unitDropInDir(unitPath)
	roots := append([]string{filepath.Dir(unitPath)}, searchDirs...)
	unit := filepath.Base(unitPath)
	suffix := filepath.Ext(unit)
	dirNames := []string{unit + ".d", strings.TrimPrefix(suffix, ".") + ".d"}
	prefix := strings.TrimSuffix(unit, suffix)
	for n := strings.LastIndex(prefix, "-"); n >= 0; n = strings.LastIndex(prefix, "-") {
		dirNames = append(dirNames, prefix[:n+1]+suffix+".d")
		prefix = prefix[:n]
	}
	seen := map[string]bool{}
	for _, root := range roots {
		for _, name := range dirNames {
			dir := filepath.Clean(filepath.Join(root, name))
			if seen[dir] {
				// The unit's own directory is also in the default search
				// list; it is read once.
				continue
			}
			seen[dir] = true
			info, err := os.Lstat(dir)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, nil, err
			}
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return nil, nil, fmt.Errorf("cannot inspect systemd override directory %s; inspect it before uninstalling", dir)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				return nil, nil, err
			}
			for _, entry := range entries {
				file := entry.Name()
				if !strings.HasSuffix(file, ".conf") || strings.HasPrefix(file, ".") {
					continue
				}
				path := filepath.Join(dir, file)
				if dir != own || !slices.Contains(names, strings.TrimSuffix(file, ".conf")) {
					refused = append(refused, path)
					continue
				}
				if err := checkProductDropIn(path); err != nil {
					refused = append(refused, fmt.Sprintf("%s (%v)", path, err))
					continue
				}
				product = append(product, path)
			}
		}
	}
	return product, refused, nil
}

// checkProductDropIn is nil when path is a regular file whose content
// CheckDropInContent accepts.
func checkProductDropIn(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return CheckDropInContent(string(content))
}
