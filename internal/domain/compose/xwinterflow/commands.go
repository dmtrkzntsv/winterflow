package xwinterflow

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	yaml "go.yaml.in/yaml/v3"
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
}

var (
	commandNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)
	paramNameRE   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	placeholderRE = regexp.MustCompile(`\{([a-z][a-z0-9_]{0,63})\}`)
	commandKeys   = map[string]bool{
		"label": true, "description": true, "service": true, "user": true, "workdir": true,
		"argv": true, "timeout": true, "confirm": true, "parameters": true,
	}
	paramKeys = map[string]bool{"required": true, "pattern": true, "description": true, "default": true}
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
	used := map[string]bool{}
	for _, a := range c.Argv {
		for _, m := range placeholderRE.FindAllStringSubmatch(a, -1) {
			if !slices.ContainsFunc(c.Params, func(p CommandParam) bool { return p.Name == m[1] }) {
				return DeclaredCommand{}, invalid(field+".argv", "{%s} is not a declared parameter", m[1])
			}
			used[m[1]] = true
		}
	}
	for _, p := range c.Params {
		if !used[p.Name] {
			return DeclaredCommand{}, invalid(field+".parameters."+p.Name, "argv does not use {%s}", p.Name)
		}
		// A default ResolveArgv would refuse makes the command fail on
		// every run without a value.
		if strings.HasPrefix(p.Default, "-") && slices.Contains(c.Argv, "{"+p.Name+"}") {
			return DeclaredCommand{}, invalid(field+".parameters."+p.Name+".default", "may not start with - where {%s} is a whole argument", p.Name)
		}
	}
	return c, nil
}

func (c *DeclaredCommand) readParams(m *yaml.Node, field string) error {
	if m.Tag == "!!null" {
		return nil
	}
	if m.Kind != yaml.MappingNode {
		return invalid(field, "must be a mapping of name: {required, pattern, description, default}")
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
			}
			if err := def.Decode(&raw); err != nil {
				return invalid(pf, "%s", yamlError(err))
			}
			p.Required, p.Pattern, p.Description, p.Default = raw.Required, raw.Pattern, raw.Description, raw.Default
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
			return nil, fmt.Errorf("%w: %s is not a parameter of %s", ErrInvalid, name, c.Name)
		}
	}
	resolved := make(map[string]string, len(c.Params))
	for _, p := range c.Params {
		v := values[p.Name]
		if v == "" { // a value given empty is no value
			v = p.Default
		}
		if p.Required && v == "" {
			return nil, fmt.Errorf("%w: %s is required", ErrInvalid, p.Name)
		}
		if strings.ContainsRune(v, 0) {
			return nil, fmt.Errorf("%w: %s holds a NUL byte", ErrInvalid, p.Name)
		}
		if v != "" && !p.matches(v) { // an optional parameter left empty substitutes ""
			return nil, fmt.Errorf("%w: %s does not match %s", ErrInvalid, p.Name, p.Pattern)
		}
		resolved[p.Name] = v
	}
	out := make([]string, len(c.Argv))
	for i, a := range c.Argv {
		if m := placeholderRE.FindStringSubmatch(a); m != nil && m[0] == a && strings.HasPrefix(resolved[m[1]], "-") {
			return nil, fmt.Errorf("%w: %s may not start with -", ErrInvalid, m[1])
		}
		out[i] = placeholderRE.ReplaceAllStringFunc(a, func(ph string) string {
			return resolved[ph[1:len(ph)-1]]
		})
	}
	return out, nil
}
