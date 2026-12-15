package xwinterflow

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"winterflow/internal/domain/model"
)

const nextcloud = `
services:
  app:
    image: nextcloud:30
  db:
    image: postgres:16
x-winterflow:
  commands:
    add-user:
      label: Add user
      description: Creates a Nextcloud account.
      service: app
      user: www-data
      argv: [php, occ, user:add, "--display-name={display}", "{username}"]
      timeout: 2m
      confirm: false
      parameters:
        username: { required: true, pattern: '^[a-z0-9_-]{1,32}$' }
        display: { description: Full name, default: "" }
    backup-db:
      service: db
      workdir: /tmp
      confirm: true
      argv: [pg_dumpall]
`

func TestParseCommands(t *testing.T) {
	s := parse(t, ModeApp, nextcloud)
	want := []DeclaredCommand{
		{
			Name:           "add-user",
			Label:          "Add user",
			Description:    "Creates a Nextcloud account.",
			Service:        "app",
			User:           "www-data",
			Argv:           []string{"php", "occ", "user:add", "--display-name={display}", "{username}"},
			TimeoutSeconds: 120,
			Params: []CommandParam{
				{Name: "username", Required: true, Pattern: "^[a-z0-9_-]{1,32}$"},
				{Name: "display", Description: "Full name"},
			},
		},
		{Name: "backup-db", Service: "db", Workdir: "/tmp", Confirm: true, Argv: []string{"pg_dumpall"}, Params: []CommandParam{}},
	}
	if !reflect.DeepEqual(s.Commands, want) {
		t.Fatalf("commands = %+v\nwant %+v", s.Commands, want)
	}
	c, ok := s.Command("backup-db")
	if !ok || c.Service != "db" {
		t.Fatalf("Command(backup-db) = %+v, %v", c, ok)
	}
	if _, ok := s.Command("nope"); ok {
		t.Fatal("an undeclared command was found")
	}
}

func TestParseCommandsLaterFileWins(t *testing.T) {
	over := `
x-winterflow:
  commands:
    backup-db: { service: app, argv: [echo, hi] }
    a-first: { service: db, argv: [true] }
`
	s := parse(t, ModeApp, nextcloud, over)
	var names []string
	for _, c := range s.Commands {
		names = append(names, c.Name)
	}
	if strings.Join(names, ",") != "a-first,add-user,backup-db" {
		t.Fatalf("names = %v (want sorted)", names)
	}
	if c, _ := s.Command("backup-db"); c.Service != "app" || c.Confirm {
		t.Fatalf("a later file's command did not replace the earlier one: %+v", c)
	}
}

func TestParseCommandsErrors(t *testing.T) {
	head := "services:\n  app:\n    image: x\nx-winterflow:\n  commands:\n"
	many := head
	for i := range 51 {
		many += fmt.Sprintf("    c%d: { service: app, argv: [true] }\n", i)
	}
	cases := []struct {
		name, body, field string
	}{
		{"not a mapping", "    - a\n", "x-winterflow.commands"},
		{"bad name", "    Add: { service: app, argv: [true] }\n", "x-winterflow.commands.Add"},
		{"name too long", "    a" + strings.Repeat("b", 64) + ": { service: app, argv: [true] }\n", "x-winterflow.commands.a" + strings.Repeat("b", 64)},
		{"unknown key", "    a: { service: app, argv: [true], shell: true }\n", "x-winterflow.commands.a.shell"},
		{"command not a mapping", "    a: [true]\n", "x-winterflow.commands.a"},
		{"no service", "    a: { argv: [true] }\n", "x-winterflow.commands.a.service"},
		{"unknown service", "    a: { service: web, argv: [true] }\n", "x-winterflow.commands.a.service"},
		{"no argv", "    a: { service: app }\n", "x-winterflow.commands.a.argv"},
		{"empty argv", "    a: { service: app, argv: [] }\n", "x-winterflow.commands.a.argv"},
		{"argv a string", "    a: { service: app, argv: echo hi }\n", "x-winterflow.commands.a.argv"},
		{"argv not strings", "    a: { service: app, argv: [echo, [hi]] }\n", "x-winterflow.commands.a.argv"},
		{"bad timeout", "    a: { service: app, argv: [true], timeout: soon }\n", "x-winterflow.commands.a.timeout"},
		{"short timeout", "    a: { service: app, argv: [true], timeout: 500ms }\n", "x-winterflow.commands.a.timeout"},
		{"bare number timeout", "    a: { service: app, argv: [true], timeout: 30 }\n", "x-winterflow.commands.a.timeout"},
		{"long label", "    a: { service: app, argv: [true], label: " + strings.Repeat("x", 101) + " }\n", "x-winterflow.commands.a.label"},
		{"long description", "    a: { service: app, argv: [true], description: " + strings.Repeat("x", 1001) + " }\n", "x-winterflow.commands.a.description"},
		{"confirm not bool", "    a: { service: app, argv: [true], confirm: maybe }\n", "x-winterflow.commands.a"},
		{"parameters not a mapping", "    a: { service: app, argv: [true], parameters: [x] }\n", "x-winterflow.commands.a.parameters"},
		{"bad parameter name", "    a: { service: app, argv: [\"{X}\"], parameters: { X: {} } }\n", "x-winterflow.commands.a.parameters.X"},
		{"unknown parameter key", "    a: { service: app, argv: [\"{x}\"], parameters: { x: { secret: true } } }\n", "x-winterflow.commands.a.parameters.x.secret"},
		{"bad pattern", "    a: { service: app, argv: [\"{x}\"], parameters: { x: { pattern: '(' } } }\n", "x-winterflow.commands.a.parameters.x.pattern"},
		{"long parameter description", "    a: { service: app, argv: [\"{x}\"], parameters: { x: { description: " + strings.Repeat("x", 1001) + " } } }\n", "x-winterflow.commands.a.parameters.x.description"},
		{"default fails pattern", "    a: { service: app, argv: [\"{x}\"], parameters: { x: { pattern: '[0-9]+', default: abc } } }\n", "x-winterflow.commands.a.parameters.x.default"},
		{"default with a dash", "    a: { service: app, argv: [\"{x}\"], parameters: { x: { default: -v } } }\n", "x-winterflow.commands.a.parameters.x.default"},
		{"default with a NUL", "    a: { service: app, argv: [\"{x}\"], parameters: { x: { default: \"a\\0b\" } } }\n", "x-winterflow.commands.a.parameters.x.default"},
		{"undeclared placeholder", "    a: { service: app, argv: [echo, \"{x}\"] }\n", "x-winterflow.commands.a.argv"},
		{"unused parameter", "    a: { service: app, argv: [echo], parameters: { x: {} } }\n", "x-winterflow.commands.a.parameters.x"},
		{"too many", strings.TrimPrefix(many, head), "x-winterflow.commands"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []Mode{ModeApp, ModeTemplate} {
				_, err := Parse(mode, []byte(head+tc.body))
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("mode %d: err = %v, want ErrInvalid", mode, err)
				}
				if !strings.Contains(err.Error(), tc.field+":") {
					t.Fatalf("mode %d: err = %v, want it to name %s", mode, err, tc.field)
				}
			}
		})
	}
}

func TestParseBothModes(t *testing.T) {
	for _, mode := range []Mode{ModeApp, ModeTemplate} {
		s := parse(t, mode, nextcloud)
		if len(s.Commands) != 2 || !s.Declared {
			t.Fatalf("mode %d: commands = %+v", mode, s.Commands)
		}
	}
}

func TestParseWithoutCommands(t *testing.T) {
	if s := parse(t, ModeApp, notes); s.Commands != nil {
		t.Fatalf("commands = %+v, want nil", s.Commands)
	}
	if s := parse(t, ModeApp, "services:\n  app:\n    image: x\n"); s.Commands != nil {
		t.Fatalf("commands = %+v, want nil", s.Commands)
	}
}

func TestResolveArgvValues(t *testing.T) {
	c := DeclaredCommand{Argv: []string{"occ", "user:add", "--display-name={display}", "{username}"},
		Params: []CommandParam{{Name: "username", Required: true, Pattern: "^[a-z0-9_-]{1,32}$"}, {Name: "display"}}}
	got, err := c.ResolveArgv(map[string]string{"username": "ann", "display": "Ann B"})
	if err != nil || !reflect.DeepEqual(got, []string{"occ", "user:add", "--display-name=Ann B", "ann"}) {
		t.Fatalf("got %q, %v", got, err)
	}
	// An optional parameter without a value or default is "".
	got, err = c.ResolveArgv(map[string]string{"username": "ann"})
	if err != nil || !reflect.DeepEqual(got, []string{"occ", "user:add", "--display-name=", "ann"}) {
		t.Fatalf("got %q, %v", got, err)
	}
	// A dash inside a larger argument is fine; the value is not split.
	got, err = c.ResolveArgv(map[string]string{"username": "ann", "display": "-x {username} y"})
	if err != nil || !reflect.DeepEqual(got, []string{"occ", "user:add", "--display-name=-x {username} y", "ann"}) {
		t.Fatalf("got %q, %v", got, err)
	}
	if c.Argv[3] != "{username}" {
		t.Fatal("ResolveArgv changed the command's own argv")
	}
	for name, values := range map[string]map[string]string{
		"leading dash":   {"username": "--admin"},
		"missing":        {},
		"unknown":        {"username": "ann", "x": "1"},
		"pattern":        {"username": "Ann"},
		"pattern whole":  {"username": "ann ann"},
		"nul":            {"username": "ann", "display": "a\x00b"},
		"required empty": {"username": ""},
	} {
		_, err := c.ResolveArgv(values)
		if !errors.Is(err, ErrParams) || !errors.Is(err, model.ErrRejected) || errors.Is(err, ErrInvalid) ||
			!strings.HasPrefix(err.Error(), "invalid command parameters: ") {
			t.Errorf("%s: err = %v, want ErrParams", name, err)
		}
	}
	if _, err := c.ResolveArgv(map[string]string{}); err == nil || err.Error() != "invalid command parameters: username is required" {
		t.Errorf("missing: err = %v", err)
	}
}

func TestResolveArgvDefault(t *testing.T) {
	c := DeclaredCommand{Argv: []string{"run", "{mode}", "--n={n}"},
		Params: []CommandParam{{Name: "mode", Required: true, Default: "fast"}, {Name: "n", Default: "3", Pattern: "[0-9]+"}}}
	got, err := c.ResolveArgv(nil)
	if err != nil || !reflect.DeepEqual(got, []string{"run", "fast", "--n=3"}) {
		t.Fatalf("got %q, %v", got, err)
	}
	got, err = c.ResolveArgv(map[string]string{"n": "10"})
	if err != nil || !reflect.DeepEqual(got, []string{"run", "fast", "--n=10"}) {
		t.Fatalf("got %q, %v", got, err)
	}
	// A value given empty takes the default: a required one is not
	// missing, a patterned one is not bypassed.
	got, err = c.ResolveArgv(map[string]string{"mode": "", "n": ""})
	if err != nil || !reflect.DeepEqual(got, []string{"run", "fast", "--n=3"}) {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := c.ResolveArgv(map[string]string{"n": "x"}); err == nil {
		t.Fatal("a value failing its pattern was accepted")
	}
}
