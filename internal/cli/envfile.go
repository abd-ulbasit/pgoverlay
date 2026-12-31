package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

// maxEnvLine bounds one line of an environment file, well above any key or
// token that fits in an environment variable.
const maxEnvLine = 1 << 20

var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// readEnvFile parses the environment file at path, warning on warn when other
// users of the machine can read it.
func readEnvFile(path string, warn io.Writer) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open restore env file: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("check restore env file %s: %w", path, err)
	}
	// only a warning: a mounted secret is often group readable on purpose
	if info.Mode().IsRegular() && info.Mode().Perm()&0o044 != 0 {
		fmt.Fprintf(warn, "warning: %s is readable by group or others; it holds credentials, so consider chmod 600\n", path)
	}
	env, err := parseEnvFile(f)
	if err != nil {
		return nil, fmt.Errorf("restore env file %s: %w", path, err)
	}
	return env, nil
}

// parseEnvFile reads NAME=value lines the way `docker run --env-file` does,
// except that what docker would skip or take literally by surprise is an
// error. The file holds credentials, so no error quotes a line, a name or a
// value: a mistyped line can be the secret itself.
func parseEnvFile(r io.Reader) (map[string]string, error) {
	env := map[string]string{}
	seen := map[string]int{}
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, maxEnvLine)
	n := 0
	for sc.Scan() {
		n++
		// ScanLines has already removed a trailing CR
		line := sc.Text()
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		bad := func(why string) (map[string]string, error) {
			return nil, fmt.Errorf("line %d: %s", n, why)
		}
		if f := strings.Fields(trimmed); f[0] == "export" && len(f) > 1 {
			return bad("remove \"export\": this is not a shell script, write NAME=value")
		}
		name, value, ok := strings.Cut(line, "=")
		switch {
		case !ok:
			return bad("no = in the line, write NAME=value")
		case !envNameRe.MatchString(name):
			return bad("the name before = must be letters, digits and underscores, not starting with a digit, with no spaces")
		case seen[name] != 0:
			return bad(fmt.Sprintf("the name is already given on line %d", seen[name]))
		case value != "" && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0]:
			return bad("the value is in quotes, which would become part of it: remove them")
		}
		env[name], seen[name] = value, n
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, fmt.Errorf("line %d: longer than %d bytes", n+1, maxEnvLine)
		}
		return nil, fmt.Errorf("read line %d: %w", n+1, err)
	}
	if len(env) == 0 {
		return nil, errors.New("no variables in the file")
	}
	return env, nil
}
