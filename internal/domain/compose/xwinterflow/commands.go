package xwinterflow

import (
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	yaml "go.yaml.in/yaml/v3"

	"winterflow/internal/domain/model"
)

// Limits of x-winterflow.commands.
const (
	MaxCommands = 50
	MaxLabel    = 100
)

// CommandParam is one parameter of a declared command: a value the caller
// gives, put in place of {name} in the command's argv.
type CommandParam struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Default is used when the caller gives no value.
	Default string `json:"default,omitempty"`
	// Pattern is an RE2 expression the value must match whole.
	Pattern  string `json:"pattern,omitempty"`
	Required bool   `json:"required"`
	// Secret marks a value sent encrypted and kept out of the run's record.
	Secret bool `json:"secret,omitempty"`
}

// DeclaredCommand is one x-winterflow.commands entry: a command run inside
// the service's running container.
type DeclaredCommand struct {
	Name        string `json:"name"`
	Label       string `json:"label,omitempty"`
	Description string `json:"description,omitempty"`
	Service     string `json:"service"`
	User        string `json:"user,omitempty"`
	Workdir     string `json:"workdir,omitempty"`
	// Argv is the command line, with {name} placeholders for the
	// parameters; no shell is involved.
	Argv []string `json:"argv"`
	// TimeoutSeconds bounds a run (0: the server's default).
	TimeoutSeconds int  `json:"timeout_seconds,omitempty"`
	Confirm        bool `json:"confirm"`
	// Params are the parameters in declaration order.
	Params []CommandParam `json:"params"`
	// Env are environment variables set for a run, sorted by name; their
	// values may hold {name} placeholders.
	Env []CommandEnv `json:"env,omitempty"`
}

// CommandEnv is one environment variable of a declared command.
type CommandEnv struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// ResolvedCommand is a declared command with its parameters' values in.
type ResolvedCommand struct {
	Argv       []string      // what is executed
	RecordArgv []string      // plain values filled in, secret ones left as {name}
	Env        []ResolvedEnv // the env entries with their values
	UsesSecret bool          // a secret value is given
	SecretArgs bool          // a secret value is in Argv
}

// ResolvedEnv is an env entry with its value; Secret when the value uses a
// secret parameter.
type ResolvedEnv struct {
	Name   string
	Value  string
	Secret bool
}

// Limits of a run's argv and env, after the values are put in. The command
// package uses the same.
const (
	MaxArgvItems    = 256
	MaxArgvBytes    = 16 << 10
	MaxEnvEntries   = 50
	MaxEnvNameBytes = 128
	MaxEnvBytes     = 64 << 10 // names and values
)

// CheckEnvName checks a run's environment variable name: the app
// variables' rule, at most MaxEnvNameBytes, not reserved.
func CheckEnvName(name string) error {
	switch {
	case !nameRE.MatchString(name):
		return fmt.Errorf("%q is not upper-case letters, digits and _, starting with a letter", name)
	case len(name) > MaxEnvNameBytes:
		return fmt.Errorf("a name is at most %d bytes", MaxEnvNameBytes)
	case model.ReservedVariableName(name):
		return fmt.Errorf("%s is reserved", name)
	}
	return nil
}

// ReplacePlaceholders puts values in place of re's placeholders in one
// pass: a value is never split or expanded again, and a placeholder value
// has no answer for stays as typed. The result's bytes are checked against
// maxBytes before each piece is appended, so an oversized result is never
// built; ok is false when it would pass maxBytes. replaced counts the
// values put in.
func ReplacePlaceholders(args []string, re *regexp.Regexp, value func(name string) (string, bool), maxBytes int) (out []string, replaced int, ok bool) {
	out = make([]string, 0, len(args))
	total := 0
	for _, a := range args {
		var b strings.Builder
		last := 0
		for _, m := range re.FindAllStringSubmatchIndex(a, -1) {
			piece := a[m[0]:m[1]]
			v, found := value(a[m[2]:m[3]])
			if found {
				piece = v
			}
			if total+(m[0]-last)+len(piece) > maxBytes {
				return nil, replaced, false
			}
			b.WriteString(a[last:m[0]])
			b.WriteString(piece)
			total += (m[0] - last) + len(piece)
			last = m[1]
			if found {
				replaced++
			}
		}
		if total+len(a)-last > maxBytes {
			return nil, replaced, false
		}
		b.WriteString(a[last:])
		total += len(a) - last
		out = append(out, b.String())
	}
	return out, replaced, true
}

// NeedsEnvFeature reports a command an agent without exec_env would run
// wrongly: one with env or a secret parameter.
func (c DeclaredCommand) NeedsEnvFeature() bool {
	return len(c.Env) > 0 || slices.ContainsFunc(c.Params, func(p CommandParam) bool { return p.Secret })
}

// Resolve checks the values against the parameters and puts them in: each
// {name}, inside its one argument or env value, is replaced by the value
// given, else the parameter's default, else "". params holds the plain
// values, secrets the secret ones, decrypted. No error quotes a value.
func (c DeclaredCommand) Resolve(params, secrets map[string]string) (ResolvedCommand, error) {
	param := func(name string) (CommandParam, bool) {
		i := slices.IndexFunc(c.Params, func(p CommandParam) bool { return p.Name == name })
		if i < 0 {
			return CommandParam{}, false
		}
		return c.Params[i], true
	}
	for _, name := range slices.Sorted(maps.Keys(params)) {
		p, ok := param(name)
		if !ok {
			return ResolvedCommand{}, fmt.Errorf("%w: %s is not a parameter of %s", ErrParams, name, c.Name)
		}
		if p.Secret {
			return ResolvedCommand{}, fmt.Errorf("%w: %s is a secret parameter; reload the app's commands and try again", ErrParams, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(secrets)) {
		p, ok := param(name)
		if !ok {
			return ResolvedCommand{}, fmt.Errorf("%w: %s is not a parameter of %s", ErrParams, name, c.Name)
		}
		if !p.Secret {
			return ResolvedCommand{}, fmt.Errorf("%w: %s is not a secret parameter; reload the app's commands and try again", ErrParams, name)
		}
	}
	var res ResolvedCommand
	resolved := make(map[string]string, len(c.Params))
	for _, p := range c.Params {
		v := params[p.Name]
		if p.Secret {
			v = secrets[p.Name]
		}
		if v == "" { // a value given empty is no value
			v = p.Default
		}
		if p.Required && v == "" {
			return ResolvedCommand{}, fmt.Errorf("%w: %s is required", ErrParams, p.Name)
		}
		if strings.ContainsRune(v, 0) {
			return ResolvedCommand{}, fmt.Errorf("%w: %s holds a NUL byte", ErrParams, p.Name)
		}
		if v != "" && !p.matches(v) { // an optional parameter left empty puts in ""
			return ResolvedCommand{}, fmt.Errorf("%w: %s does not match %s", ErrParams, p.Name, p.Pattern)
		}
		if p.Secret && v != "" {
			res.UsesSecret = true
		}
		resolved[p.Name] = v
	}
	if len(c.Argv) > MaxArgvItems {
		return ResolvedCommand{}, fmt.Errorf("%w: the command has %d arguments, at most %d allowed", ErrParams, len(c.Argv), MaxArgvItems)
	}
	declared := 0
	for _, a := range c.Argv {
		if m := placeholderRE.FindStringSubmatch(a); m != nil && m[0] == a && strings.HasPrefix(resolved[m[1]], "-") {
			return ResolvedCommand{}, fmt.Errorf("%w: %s may not start with -", ErrParams, m[1])
		}
		declared += len(a)
	}
	isSecret := func(name string) bool {
		p, _ := param(name)
		return p.Secret
	}
	argv, _, ok := ReplacePlaceholders(c.Argv, placeholderRE, func(name string) (string, bool) {
		v := resolved[name]
		if isSecret(name) && v != "" {
			res.SecretArgs = true
		}
		return v, true
	}, MaxArgvBytes)
	if !ok {
		return ResolvedCommand{}, fmt.Errorf("%w: the command line is over %d bytes with these values", ErrParams, MaxArgvBytes)
	}
	// The record differs from argv only where a secret's {name} stays.
	record, _, _ := ReplacePlaceholders(c.Argv, placeholderRE, func(name string) (string, bool) {
		return resolved[name], !isSecret(name)
	}, declared+MaxArgvBytes)
	res.Argv, res.RecordArgv = argv, record
	total := 0
	for _, e := range c.Env {
		secret := false
		v, _, ok := ReplacePlaceholders([]string{e.Value}, placeholderRE, func(name string) (string, bool) {
			secret = secret || isSecret(name)
			return resolved[name], true
		}, MaxEnvBytes-total-len(e.Name))
		if !ok {
			return ResolvedCommand{}, fmt.Errorf("%w: the command's env is over %d bytes with these values", ErrParams, MaxEnvBytes)
		}
		total += len(e.Name) + len(v[0])
		res.Env = append(res.Env, ResolvedEnv{Name: e.Name, Value: v[0], Secret: secret})
	}
	return res, nil
}

var (
	commandNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)
	paramNameRE   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	placeholderRE = regexp.MustCompile(`\{([a-z][a-z0-9_]{0,63})\}`)
	commandKeys   = map[string]bool{
		"label": true, "description": true, "service": true, "user": true, "workdir": true,
		"argv": true, "timeout": true, "confirm": true, "parameters": true, "env": true,
	}
	paramKeys = map[string]bool{"required": true, "pattern": true, "description": true, "default": true, "secret": true}
)

// Command is the declared command name.
func (s Spec) Command(name string) (DeclaredCommand, bool) {
	i := slices.IndexFunc(s.Commands, func(c DeclaredCommand) bool { return c.Name == name })
	if i < 0 {
		return DeclaredCommand{}, false
	}
	return s.Commands[i], true
}

// readCommands merges one file's x-winterflow.commands into s: a later
// file's command replaces an earlier one of the same name. services are
// the compose files' services.
func (s *Spec) readCommands(m *yaml.Node, services map[string][]string) error {
	if m.Tag == "!!null" {
		return nil
	}
	if m.Kind != yaml.MappingNode {
		return invalid("x-winterflow.commands", "must be a mapping of name: {service, argv, ...}")
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		name, def := m.Content[i].Value, m.Content[i+1]
		c, err := readCommand(name, def, services)
		if err != nil {
			return err
		}
		if j := slices.IndexFunc(s.Commands, func(o DeclaredCommand) bool { return o.Name == name }); j >= 0 {
			s.Commands[j] = c
		} else {
			s.Commands = append(s.Commands, c)
		}
	}
	if len(s.Commands) > MaxCommands {
		return invalid("x-winterflow.commands", "at most %d commands", MaxCommands)
	}
	slices.SortFunc(s.Commands, func(a, b DeclaredCommand) int { return strings.Compare(a.Name, b.Name) })
	return nil
}

func readCommand(name string, def *yaml.Node, services map[string][]string) (DeclaredCommand, error) {
	field := "x-winterflow.commands." + name
	if !commandNameRE.MatchString(name) {
		return DeclaredCommand{}, invalid(field, "a name is lower-case letters, digits and -, starting with a letter, at most 64")
	}
	if err := checkKeys(def, commandKeys, field); err != nil {
		return DeclaredCommand{}, err
	}
	var raw struct {
		Label       string `yaml:"label"`
		Description string `yaml:"description"`
		Service     string `yaml:"service"`
		User        string `yaml:"user"`
		Workdir     string `yaml:"workdir"`
		Timeout     string `yaml:"timeout"`
		Confirm     bool   `yaml:"confirm"`
	}
	if err := def.Decode(&raw); err != nil {
		return DeclaredCommand{}, invalid(field, "%s", yamlError(err))
	}
	c := DeclaredCommand{
		Name: name, Label: raw.Label, Description: raw.Description, Service: raw.Service,
		User: raw.User, Workdir: raw.Workdir, Confirm: raw.Confirm, Params: []CommandParam{},
	}
	if len(c.Label) > MaxLabel {
		return DeclaredCommand{}, invalid(field+".label", "at most %d bytes", MaxLabel)
	}
	if len(c.Description) > MaxDescription {
		return DeclaredCommand{}, invalid(field+".description", "at most %d bytes", MaxDescription)
	}
	if c.Service == "" {
		return DeclaredCommand{}, invalid(field+".service", "names the service the command runs in")
	}
	if _, ok := services[c.Service]; !ok {
		return DeclaredCommand{}, invalid(field+".service", "%q is not a service of this compose file", c.Service)
	}
	if raw.Timeout != "" {
		d, err := time.ParseDuration(raw.Timeout)
		if err != nil || d < time.Second {
			return DeclaredCommand{}, invalid(field+".timeout", "%q is not a duration of at least 1s, like 2m", raw.Timeout)
		}
		// Capped so it fits a 32-bit int; the agent clamps to its ceiling.
		c.TimeoutSeconds = int(min(d/time.Second, math.MaxInt32))
	}
	argv := value(def, "argv")
	if argv == nil || argv.Kind != yaml.SequenceNode || len(argv.Content) == 0 {
		return DeclaredCommand{}, invalid(field+".argv", "must be a non-empty list of strings")
	}
	for _, a := range argv.Content {
		if a.Kind != yaml.ScalarNode || a.Tag == "!!null" {
			return DeclaredCommand{}, invalid(field+".argv", "must be a non-empty list of strings")
		}
		c.Argv = append(c.Argv, a.Value)
	}
	if params := value(def, "parameters"); params != nil {
		if err := c.readParams(params, field+".parameters"); err != nil {
			return DeclaredCommand{}, err
		}
	}
	if env := value(def, "env"); env != nil {
		if err := c.readEnv(env, field+".env"); err != nil {
			return DeclaredCommand{}, err
		}
	}
	used := map[string]bool{}
	use := func(s, f string) error {
		for _, m := range placeholderRE.FindAllStringSubmatch(s, -1) {
			if !slices.ContainsFunc(c.Params, func(p CommandParam) bool { return p.Name == m[1] }) {
				return invalid(f, "{%s} is not a declared parameter", m[1])
			}
			used[m[1]] = true
		}
		return nil
	}
	for _, a := range c.Argv {
		if err := use(a, field+".argv"); err != nil {
			return DeclaredCommand{}, err
		}
	}
	for _, e := range c.Env {
		if err := use(e.Value, field+".env."+e.Name); err != nil {
			return DeclaredCommand{}, err
		}
	}
	for _, p := range c.Params {
		if !used[p.Name] {
			return DeclaredCommand{}, invalid(field+".parameters."+p.Name, "neither argv nor env uses {%s}", p.Name)
		}
		// A default ResolveArgv would refuse makes the command fail on
		// every run without a value.
		if strings.HasPrefix(p.Default, "-") && slices.Contains(c.Argv, "{"+p.Name+"}") {
			return DeclaredCommand{}, invalid(field+".parameters."+p.Name+".default", "may not start with - where {%s} is a whole argument", p.Name)
		}
	}
	return c, nil
}

// readEnv reads a command's env: NAME: value, sorted by name.
func (c *DeclaredCommand) readEnv(m *yaml.Node, field string) error {
	if m.Tag == "!!null" {
		return nil
	}
	if m.Kind != yaml.MappingNode {
		return invalid(field, "must be a mapping of NAME: value")
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		name, v := m.Content[i].Value, m.Content[i+1]
		ef := field + "." + name
		if err := CheckEnvName(name); err != nil {
			return invalid(ef, "%v", err)
		}
		if slices.ContainsFunc(c.Env, func(e CommandEnv) bool { return e.Name == name }) {
			return invalid(ef, "is declared twice")
		}
		if v.Kind != yaml.ScalarNode || v.Tag == "!!null" {
			return invalid(ef, "must be a string")
		}
		if strings.ContainsRune(v.Value, 0) {
			return invalid(ef, "holds a NUL byte")
		}
		c.Env = append(c.Env, CommandEnv{Name: name, Value: v.Value})
	}
	if len(c.Env) > MaxEnvEntries {
		return invalid(field, "at most %d entries", MaxEnvEntries)
	}
	slices.SortFunc(c.Env, func(a, b CommandEnv) int { return strings.Compare(a.Name, b.Name) })
	return nil
}

func (c *DeclaredCommand) readParams(m *yaml.Node, field string) error {
	if m.Tag == "!!null" {
		return nil
	}
	if m.Kind != yaml.MappingNode {
		return invalid(field, "must be a mapping of name: {required, pattern, description, default, secret}")
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		name, def := m.Content[i].Value, m.Content[i+1]
		pf := field + "." + name
		if !paramNameRE.MatchString(name) {
			return invalid(pf, "a name is lower-case letters, digits and _, starting with a letter, at most 64")
		}
		if slices.ContainsFunc(c.Params, func(p CommandParam) bool { return p.Name == name }) {
			return invalid(pf, "is declared twice")
		}
		p := CommandParam{Name: name}
		if def.Tag != "!!null" {
			if err := checkKeys(def, paramKeys, pf); err != nil {
				return err
			}
			var raw struct {
				Required    bool   `yaml:"required"`
				Pattern     string `yaml:"pattern"`
				Description string `yaml:"description"`
				Default     string `yaml:"default"`
				Secret      bool   `yaml:"secret"`
			}
			if err := def.Decode(&raw); err != nil {
				return invalid(pf, "%s", yamlError(err))
			}
			p.Required, p.Pattern, p.Description, p.Default = raw.Required, raw.Pattern, raw.Description, raw.Default
			p.Secret = raw.Secret
		}
		if p.Secret && p.Default != "" {
			return invalid(pf+".default", "a secret parameter has no default")
		}
		if len(p.Pattern) > MaxPattern {
			return invalid(pf+".pattern", "at most %d bytes", MaxPattern)
		}
		if _, err := compilePattern(p.Pattern); err != nil {
			return invalid(pf+".pattern", "%v", err)
		}
		if len(p.Description) > MaxDescription {
			return invalid(pf+".description", "at most %d bytes", MaxDescription)
		}
		if strings.ContainsRune(p.Default, 0) {
			return invalid(pf+".default", "holds a NUL byte")
		}
		if p.Default != "" && !p.matches(p.Default) {
			return invalid(pf+".default", "%q does not match %s", p.Default, p.Pattern)
		}
		c.Params = append(c.Params, p)
	}
	return nil
}

// matches reports whether v satisfies p's pattern ("" matches anything).
func (p CommandParam) matches(v string) bool {
	return matches(DeclaredVariable{Pattern: p.Pattern}, v)
}

// ResolveArgv checks values against the parameters and returns the argv to
// run: each {name} replaced, inside its one argument, by the value given,
// else the parameter's default, else "". A value never splits an argument
// and is not expanded again.
func (c DeclaredCommand) ResolveArgv(values map[string]string) ([]string, error) {
	for name := range values {
		if !slices.ContainsFunc(c.Params, func(p CommandParam) bool { return p.Name == name }) {
			return nil, fmt.Errorf("%w: %s is not a parameter of %s", ErrParams, name, c.Name)
		}
	}
	resolved := make(map[string]string, len(c.Params))
	for _, p := range c.Params {
		v := values[p.Name]
		if v == "" { // a value given empty is no value
			v = p.Default
		}
		if p.Required && v == "" {
			return nil, fmt.Errorf("%w: %s is required", ErrParams, p.Name)
		}
		if strings.ContainsRune(v, 0) {
			return nil, fmt.Errorf("%w: %s holds a NUL byte", ErrParams, p.Name)
		}
		if v != "" && !p.matches(v) { // an optional parameter left empty substitutes ""
			return nil, fmt.Errorf("%w: %s does not match %s", ErrParams, p.Name, p.Pattern)
		}
		resolved[p.Name] = v
	}
	out := make([]string, len(c.Argv))
	for i, a := range c.Argv {
		if m := placeholderRE.FindStringSubmatch(a); m != nil && m[0] == a && strings.HasPrefix(resolved[m[1]], "-") {
			return nil, fmt.Errorf("%w: %s may not start with -", ErrParams, m[1])
		}
		out[i] = placeholderRE.ReplaceAllStringFunc(a, func(ph string) string {
			return resolved[ph[1:len(ph)-1]]
		})
	}
	return out, nil
}
