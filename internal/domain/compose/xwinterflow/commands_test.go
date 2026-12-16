package xwinterflow

import (
	"encoding/json"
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
		{"unknown parameter key", "    a: { service: app, argv: [\"{x}\"], parameters: { x: { hidden: true } } }\n", "x-winterflow.commands.a.parameters.x.hidden"},
		{"bad pattern", "    a: { service: app, argv: [\"{x}\"], parameters: { x: { pattern: '(' } } }\n", "x-winterflow.commands.a.parameters.x.pattern"},
		{"long parameter description", "    a: { service: app, argv: [\"{x}\"], parameters: { x: { description: " + strings.Repeat("x", 1001) + " } } }\n", "x-winterflow.commands.a.parameters.x.description"},
		{"default fails pattern", "    a: { service: app, argv: [\"{x}\"], parameters: { x: { pattern: '[0-9]+', default: abc } } }\n", "x-winterflow.commands.a.parameters.x.default"},
		{"default with a dash", "    a: { service: app, argv: [\"{x}\"], parameters: { x: { default: -v } } }\n", "x-winterflow.commands.a.parameters.x.default"},
		{"default with a NUL", "    a: { service: app, argv: [\"{x}\"], parameters: { x: { default: \"a\\0b\" } } }\n", "x-winterflow.commands.a.parameters.x.default"},
		{"undeclared placeholder", "    a: { service: app, argv: [echo, \"{x}\"] }\n", "x-winterflow.commands.a.argv"},
		{"unused parameter", "    a: { service: app, argv: [echo], parameters: { x: {} } }\n", "x-winterflow.commands.a.parameters.x"},
		{"too many", strings.TrimPrefix(many, head), "x-winterflow.commands"},
		{"user with a NUL", "    a: { service: app, argv: [true], user: \"a\\0b\" }\n", "x-winterflow.commands.a.user"},
		{"long user", "    a: { service: app, argv: [true], user: " + strings.Repeat("u", 4097) + " }\n", "x-winterflow.commands.a.user"},
		{"workdir with a NUL", "    a: { service: app, argv: [true], workdir: \"/tmp\\0b\" }\n", "x-winterflow.commands.a.workdir"},
		{"long workdir", "    a: { service: app, argv: [true], workdir: /" + strings.Repeat("w", 4096) + " }\n", "x-winterflow.commands.a.workdir"},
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

// A declared user or workdir has no NUL and at most 4096 bytes; the error
// names the field, never the value.
func TestParseCommandUserWorkdir(t *testing.T) {
	head := "services:\n  app:\n    image: x\nx-winterflow:\n  commands:\n"
	long := strings.Repeat("q", 4097)
	_, err := Parse(ModeApp, []byte(head+"    a: { service: app, argv: [true], workdir: /"+long+" }\n"))
	if err == nil || strings.Contains(err.Error(), "qqqq") {
		t.Fatalf("err = %v, want one that does not quote the value", err)
	}
	s, err := Parse(ModeApp, []byte(head+"    a: { service: app, argv: [true], user: "+long[:4096]+", workdir: /srv }\n"))
	if err != nil || len(s.Commands) != 1 || len(s.Commands[0].User) != 4096 {
		t.Fatalf("a 4096-byte user: %v", err)
	}
	for v, want := range map[string]bool{"": true, "www-data": true, "a\x00b": false, long[:4096]: true, long: false} {
		if got := CheckUserWorkdir(v) == nil; got != want {
			t.Errorf("CheckUserWorkdir(%d bytes) ok = %v, want %v", len(v), got, want)
		}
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

// resolveArgv is the argv Resolve executes, for a command without secrets.
func resolveArgv(c DeclaredCommand, values map[string]string) ([]string, error) {
	res, err := c.Resolve(values, nil)
	return res.Argv, err
}

func TestResolveParamValues(t *testing.T) {
	c := DeclaredCommand{Argv: []string{"occ", "user:add", "--display-name={display}", "{username}"},
		Params: []CommandParam{{Name: "username", Required: true, Pattern: "^[a-z0-9_-]{1,32}$"}, {Name: "display"}}}
	got, err := resolveArgv(c, map[string]string{"username": "ann", "display": "Ann B"})
	if err != nil || !reflect.DeepEqual(got, []string{"occ", "user:add", "--display-name=Ann B", "ann"}) {
		t.Fatalf("got %q, %v", got, err)
	}
	// An optional parameter without a value or default is "".
	got, err = resolveArgv(c, map[string]string{"username": "ann"})
	if err != nil || !reflect.DeepEqual(got, []string{"occ", "user:add", "--display-name=", "ann"}) {
		t.Fatalf("got %q, %v", got, err)
	}
	// A dash inside a larger argument is fine; the value is not split.
	got, err = resolveArgv(c, map[string]string{"username": "ann", "display": "-x {username} y"})
	if err != nil || !reflect.DeepEqual(got, []string{"occ", "user:add", "--display-name=-x {username} y", "ann"}) {
		t.Fatalf("got %q, %v", got, err)
	}
	if c.Argv[3] != "{username}" {
		t.Fatal("Resolve changed the command's own argv")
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
		_, err := resolveArgv(c, values)
		if !errors.Is(err, ErrParams) || !errors.Is(err, model.ErrRejected) || errors.Is(err, ErrInvalid) ||
			!strings.HasPrefix(err.Error(), "invalid command parameters: ") {
			t.Errorf("%s: err = %v, want ErrParams", name, err)
		}
	}
	if _, err := resolveArgv(c, map[string]string{}); err == nil || err.Error() != "invalid command parameters: username is required" {
		t.Errorf("missing: err = %v", err)
	}
}

func TestResolveParamDefaults(t *testing.T) {
	c := DeclaredCommand{Argv: []string{"run", "{mode}", "--n={n}"},
		Params: []CommandParam{{Name: "mode", Required: true, Default: "fast"}, {Name: "n", Default: "3", Pattern: "[0-9]+"}}}
	got, err := resolveArgv(c, nil)
	if err != nil || !reflect.DeepEqual(got, []string{"run", "fast", "--n=3"}) {
		t.Fatalf("got %q, %v", got, err)
	}
	got, err = resolveArgv(c, map[string]string{"n": "10"})
	if err != nil || !reflect.DeepEqual(got, []string{"run", "fast", "--n=10"}) {
		t.Fatalf("got %q, %v", got, err)
	}
	// A value given empty takes the default: a required one is not
	// missing, a patterned one is not bypassed.
	got, err = resolveArgv(c, map[string]string{"mode": "", "n": ""})
	if err != nil || !reflect.DeepEqual(got, []string{"run", "fast", "--n=3"}) {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := resolveArgv(c, map[string]string{"n": "x"}); err == nil {
		t.Fatal("a value failing its pattern was accepted")
	}
}

const resetPassword = `
services:
  web:
    image: x
x-winterflow:
  commands:
    reset-password:
      service: web
      argv: ["./cli", "reset", "{user}"]
      env:
        NEW_PASSWORD: "{password}"
        MODE: plain
      parameters:
        user: { required: true }
        password: { required: true, secret: true }
`

func TestParseCommandSecretsAndEnv(t *testing.T) {
	for _, mode := range []Mode{ModeApp, ModeTemplate} {
		c, ok := parse(t, mode, resetPassword).Command("reset-password")
		if !ok {
			t.Fatal("reset-password not found")
		}
		want := DeclaredCommand{
			Name: "reset-password", Service: "web", Argv: []string{"./cli", "reset", "{user}"},
			Env:    []CommandEnv{{Name: "MODE", Value: "plain"}, {Name: "NEW_PASSWORD", Value: "{password}"}},
			Params: []CommandParam{{Name: "user", Required: true}, {Name: "password", Required: true, Secret: true}},
		}
		if !reflect.DeepEqual(c, want) {
			t.Fatalf("mode %d: %+v\nwant %+v", mode, c, want)
		}
		if !c.NeedsEnvFeature() {
			t.Fatal("NeedsEnvFeature is false")
		}
	}
	// A command without env and secrets needs only exec; env alone or a
	// secret alone needs exec_env.
	for _, c := range parse(t, ModeApp, nextcloud).Commands {
		if c.NeedsEnvFeature() || c.Env != nil {
			t.Fatalf("%s: env %v, NeedsEnvFeature %v", c.Name, c.Env, c.NeedsEnvFeature())
		}
	}
	if !(DeclaredCommand{Env: []CommandEnv{{Name: "A", Value: "b"}}}).NeedsEnvFeature() ||
		!(DeclaredCommand{Params: []CommandParam{{Name: "p", Secret: true}}}).NeedsEnvFeature() {
		t.Fatal("env or a secret parameter needs exec_env")
	}
	b, _ := json.Marshal(parse(t, ModeApp, resetPassword).Commands[0])
	for _, want := range []string{`"env":[{"name":"MODE","value":"plain"},{"name":"NEW_PASSWORD","value":"{password}"}]`, `"secret":true`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("%s lacks %s", b, want)
		}
	}
}

func TestParseCommandEnvErrors(t *testing.T) {
	head := "services:\n  app:\n    image: x\nx-winterflow:\n  commands:\n"
	many := "    a:\n      service: app\n      argv: [true]\n      env:\n"
	for i := range 51 {
		many += fmt.Sprintf("        V%d: x\n", i)
	}
	cases := []struct {
		name, body, field string
	}{
		{"env not a mapping", "    a: { service: app, argv: [true], env: [A] }\n", "x-winterflow.commands.a.env"},
		{"lower-case name", "    a: { service: app, argv: [true], env: { a: x } }\n", "x-winterflow.commands.a.env.a"},
		{"reserved WF_", "    a: { service: app, argv: [true], env: { WF_X: x } }\n", "x-winterflow.commands.a.env.WF_X"},
		{"reserved compose", "    a: { service: app, argv: [true], env: { COMPOSE_PROJECT_NAME: x } }\n", "x-winterflow.commands.a.env.COMPOSE_PROJECT_NAME"},
		{"long name", "    a: { service: app, argv: [true], env: { A" + strings.Repeat("B", 128) + ": x } }\n", "x-winterflow.commands.a.env.A" + strings.Repeat("B", 128)},
		{"value not a string", "    a: { service: app, argv: [true], env: { A: [x] } }\n", "x-winterflow.commands.a.env.A"},
		{"value null", "    a: { service: app, argv: [true], env: { A: } }\n", "x-winterflow.commands.a.env.A"},
		{"value NUL", "    a: { service: app, argv: [true], env: { A: \"a\\0b\" } }\n", "x-winterflow.commands.a.env.A"},
		{"undeclared placeholder", "    a: { service: app, argv: [true], env: { A: \"{x}\" } }\n", "x-winterflow.commands.a.env.A"},
		{"too many", many, "x-winterflow.commands.a.env"},
		{"secret with default", "    a: { service: app, argv: [\"{x}\"], parameters: { x: { secret: true, default: abc } } }\n", "x-winterflow.commands.a.parameters.x.default"},
		{"secret not bool", "    a: { service: app, argv: [\"{x}\"], parameters: { x: { secret: maybe } } }\n", "x-winterflow.commands.a.parameters.x"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []Mode{ModeApp, ModeTemplate} {
				_, err := Parse(mode, []byte(head+tc.body))
				if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.field+":") {
					t.Fatalf("mode %d: err = %v, want ErrInvalid naming %s", mode, err, tc.field)
				}
			}
		})
	}
	// A parameter used only in env counts as used; a {NAME} in a value
	// stays as typed.
	s := parse(t, ModeApp, head+"    a: { service: app, argv: [true], env: { A: \"{x}-{HOME}\" }, parameters: { x: {} } }\n")
	if s.Commands[0].Env[0].Value != "{x}-{HOME}" {
		t.Fatalf("env = %+v", s.Commands[0].Env)
	}
}

func TestResolve(t *testing.T) {
	const secret = "s3cret value"
	c := DeclaredCommand{
		Name: "reset", Argv: []string{"cli", "--user={user}", "--pass={password}", "{token}"},
		Env: []CommandEnv{{Name: "MIXED", Value: "{user}:{password}"}, {Name: "PLAIN", Value: "u={user}"}, {Name: "TOKEN", Value: "{token}"}},
		Params: []CommandParam{
			{Name: "user", Required: true},
			{Name: "password", Required: true, Secret: true, Pattern: "[a-z0-9 ]+"},
			{Name: "token", Secret: true},
		},
	}
	got, err := c.Resolve(map[string]string{"user": "ann"}, map[string]string{"password": secret})
	if err != nil {
		t.Fatal(err)
	}
	want := ResolvedCommand{
		Argv:       []string{"cli", "--user=ann", "--pass=" + secret, ""},
		RecordArgv: []string{"cli", "--user=ann", "--pass={password}", "{token}"},
		Env: []ResolvedEnv{
			{Name: "MIXED", Value: "ann:" + secret, Secret: true},
			{Name: "PLAIN", Value: "u=ann"},
			{Name: "TOKEN", Value: "", Secret: true},
		},
		UsesSecret: true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if c.Argv[2] != "--pass={password}" || c.Env[0].Value != "{user}:{password}" {
		t.Fatal("Resolve changed the command")
	}

	// A secret only in env is given too.
	envOnly := DeclaredCommand{Argv: []string{"cli", "{user}"}, Env: []CommandEnv{{Name: "P", Value: "{password}"}},
		Params: []CommandParam{{Name: "user"}, {Name: "password", Secret: true}}}
	got, err = envOnly.Resolve(map[string]string{"user": "ann"}, map[string]string{"password": secret})
	if err != nil || !got.UsesSecret || got.Env[0].Value != secret || !got.Env[0].Secret {
		t.Fatalf("env only: %+v, %v", got, err)
	}
	// An optional secret left empty is no secret given.
	got, err = envOnly.Resolve(map[string]string{"user": "ann"}, nil)
	if err != nil || got.UsesSecret {
		t.Fatalf("no secret: %+v, %v", got, err)
	}

	for name, in := range map[string][2]map[string]string{
		"secret in params":    {{"user": "ann", "password": secret}, nil},
		"plain in secrets":    {nil, {"user": secret, "password": secret}},
		"unknown secret":      {{"user": "ann"}, {"password": secret, "nope": secret}},
		"secret pattern":      {{"user": "ann"}, {"password": secret + "!"}},
		"secret NUL":          {{"user": "ann"}, {"password": secret + "\x00"}},
		"secret dash":         {{"user": "ann"}, {"password": secret, "token": "-" + secret}},
		"secret missing":      {{"user": "ann"}, nil},
		"plain leading dash?": {{"user": "-ann"}, {"password": secret}},
	} {
		_, err := c.Resolve(in[0], in[1])
		if name == "plain leading dash?" {
			// --user={user} is not a whole argument: a dash is fine there.
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if !errors.Is(err, ErrParams) || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: err = %v, want ErrParams without the value", name, err)
		}
	}
	if _, err := c.Resolve(map[string]string{"user": "ann", "password": "x"}, nil); err == nil ||
		err.Error() != "invalid command parameters: password is a secret parameter; reload the app's commands and try again" {
		t.Errorf("secret in params: %v", err)
	}
	if _, err := c.Resolve(nil, map[string]string{"user": "ann", "password": "x"}); err == nil ||
		err.Error() != "invalid command parameters: user is not a secret parameter; reload the app's commands and try again" {
		t.Errorf("plain in secrets: %v", err)
	}
	// The leading-dash rule holds for argv only.
	dash := DeclaredCommand{Argv: []string{"cli"}, Env: []CommandEnv{{Name: "A", Value: "{v}"}}, Params: []CommandParam{{Name: "v"}}}
	if got, err := dash.Resolve(map[string]string{"v": "-x"}, nil); err != nil || got.Env[0].Value != "-x" {
		t.Errorf("a dash in env: %+v, %v", got, err)
	}
}

func TestResolveBudgets(t *testing.T) {
	ten := strings.Repeat("x", 10<<10)
	argv := DeclaredCommand{Argv: []string{"a", "{v}", "{v}"}, Params: []CommandParam{{Name: "v", Secret: true}}}
	if _, err := argv.Resolve(nil, map[string]string{"v": ten}); !errors.Is(err, ErrParams) || strings.Contains(err.Error(), "xxxx") {
		t.Fatalf("20 KiB argv: %v", err)
	}
	if _, err := argv.Resolve(nil, map[string]string{"v": ten[:7<<10]}); err != nil {
		t.Fatalf("14 KiB argv: %v", err)
	}
	env := DeclaredCommand{Argv: []string{"a"}, Env: []CommandEnv{{Name: "A", Value: "{v}"}, {Name: "B", Value: "{v}"}},
		Params: []CommandParam{{Name: "v"}}}
	if _, err := env.Resolve(map[string]string{"v": strings.Repeat("y", 33<<10)}, nil); !errors.Is(err, ErrParams) {
		t.Fatalf("66 KiB env: %v", err)
	}
	// Names count: 1 + 32767 + 1 + 32767 = 65536.
	if _, err := env.Resolve(map[string]string{"v": strings.Repeat("y", 32767)}, nil); err != nil {
		t.Fatalf("64 KiB env: %v", err)
	}
}
