package main

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"
)

// The four kinds of Action.
const (
	kindBlocked = "blocked" // Not available
	kindForm    = "form"    // Only a link to the form
	kindLookup  = "lookup"  // Can be run, changes nothing
	kindRun     = "run"     // Can be run, may change something
)

var builtinKinds = map[string]string{
	"debuglogs": kindBlocked, // Shows everything the scripts do, which can include secrets

	"deletewatched":    kindForm, // What these delete can't be recovered
	"one-click-delete": kindForm,

	"healthcheck":               kindLookup,
	"stationid":                 kindLookup,
	"listcomskipignore":         kindLookup,
	"channels_to_csv":           kindLookup,
	"cdvr_movie_library_to_csv": kindLookup,
	"channels_to_csv_awk":       kindLookup,
	"adbpackages":               kindLookup,
	"logfilter":                 kindLookup,
	"dockercompose":             kindLookup,
}

// fixedValues are always sent as they are here, and never shown to the AI.
var fixedValues = map[string]map[string]string{
	// The other choice waits for a script the user has to start on the Docker host
	"healthcheck": {"extended_check": "0"},
}

var actionNotes = map[string]string{
	"notifications": "This shows on every TV or device in OliveTin's CHANNELS_CLIENTS setting, and can't be sent to just one. The result has a section for each device, and 200 OK there means it was delivered.",
}

const rawType = "very_dangerous_raw_string"

type action struct {
	id, title, kind string
	fields          []field
	notices         []string
	hasForm         bool
}

type field struct {
	name, description, kind, def string
	choices                      []choice
	secret                       bool
	fixed                        *string
}

func (a *action) field(name string) *field {
	for i := range a.fields {
		if a.fields[i].name == name && a.fields[i].fixed == nil {
			return &a.fields[i]
		}
	}
	return nil
}

var secretWords = []string{"pass", "token", "secret", "api_key", "apikey", "cookie", "curl_command", "apprise", "webhook"}

func isSecret(arg apiArgument) bool {
	if arg.Type == "password" {
		return true
	}
	name := strings.ToLower(arg.Name)
	return len(arg.Choices) == 0 && slices.ContainsFunc(secretWords, func(w string) bool { return strings.Contains(name, w) })
}

func newAction(api apiAction) *action {
	a := &action{id: api.ID, title: api.Title, hasForm: len(api.Arguments) > 0}
	for _, arg := range api.Arguments {
		text := arg.Description
		if text == "" {
			text = arg.Title
		}
		if arg.Type == "confirmation" || arg.Name == "" {
			a.notices = append(a.notices, text)
			continue
		}
		f := field{name: arg.Name, description: text, kind: arg.Type, def: arg.DefaultValue, choices: arg.Choices, secret: isSecret(arg)}
		if value, ok := fixedValues[a.id][f.name]; ok {
			f.fixed = &value
		}
		a.fields = append(a.fields, f)
	}
	return a
}

// check looks at the values the AI gave, without sending anything. Its messages never include a value.
func (a *action) check(values map[string]string) error {
	for name, value := range values {
		f := a.field(name)
		switch {
		case f == nil:
			return fmt.Errorf("this Action has no field named %q. Use describe_action to see its fields", name)
		case f.secret:
			return fmt.Errorf("%s is a secret, so it can't be sent here. Use open_form without it, and the user fills it in", name)
		case value == "" && f.kind != rawType:
			return fmt.Errorf("%s can't be blank", name)
		case len(f.choices) > 0:
			if !slices.ContainsFunc(f.choices, func(c choice) bool { return c.Value == value }) {
				return fmt.Errorf("the value for %s isn't one of its choices. Use describe_action to see them", name)
			}
		case f.kind == "int":
			if strings.Trim(value, "0123456789") != "" {
				return fmt.Errorf("%s must be a whole number, with digits only", name)
			}
		case strings.HasPrefix(f.kind, "regex:"):
			pattern, err := regexp.Compile(strings.TrimPrefix(f.kind, "regex:"))
			if err != nil {
				return fmt.Errorf("the pattern for %s in OliveTin's config isn't valid, so this Action can't be used", name)
			}
			if !pattern.MatchString(value) {
				return fmt.Errorf("the value for %s doesn't match its pattern, %s", name, pattern)
			}
		}
	}
	return nil
}

// arguments returns a value for every field, because OliveTin doesn't fill in defaults itself.
func (a *action) arguments(values map[string]string) ([]argValue, error) {
	if err := a.check(values); err != nil {
		return nil, err
	}
	args := []argValue{}
	for _, f := range a.fields {
		value, given := values[f.name]
		switch {
		case f.fixed != nil:
			value = *f.fixed
		case !given && f.def == "":
			return nil, fmt.Errorf("%s needs a value, because it has no default", f.name)
		case !given:
			value = f.def
		}
		args = append(args, argValue{f.name, value})
	}
	return args, nil
}

//go:embed mcp-actions.yaml
var starterFile []byte

// createStarterFile never touches an existing file. Without a writable folder, the built-in kinds still apply.
func createStarterFile(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("can't read %s: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		log.Printf("Can't create %s, so only the built-in rules apply: %v", path, err)
		return nil
	}
	_, err = f.Write(starterFile)
	return errors.Join(err, f.Close())
}

// catalog holds the Actions the AI can use, with their kinds. It reloads everything after 60 seconds.
type catalog struct {
	path   string // Blank if there is no settings file
	fault  error  // Set if nothing can work until the user corrects a setting
	ot     *olivetin
	maxAge time.Duration

	mu       sync.Mutex
	loaded   time.Time
	actions  []*action
	seenFile bool
	lastErr  string
	logged   map[string]bool
}

func newCatalog(path string, ot *olivetin) *catalog {
	return &catalog{path: path, ot: ot, maxAge: 60 * time.Second, logged: map[string]bool{}}
}

// get returns the available Actions. After any error, nothing is available.
func (c *catalog) get() ([]*action, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fault != nil {
		return nil, c.fault
	}
	if !c.loaded.IsZero() && time.Since(c.loaded) < c.maxAge {
		return c.actions, nil
	}
	c.loaded, c.actions = time.Time{}, nil
	actions, err := c.load()
	if err != nil {
		if err.Error() != c.lastErr {
			log.Printf("No Actions are available: %v", err)
			c.lastErr = err.Error()
		}
		return nil, err
	}
	c.loaded, c.actions, c.lastErr = time.Now(), actions, ""
	return actions, nil
}

func (c *catalog) find(id string) (*action, error) {
	actions, err := c.get()
	if err != nil {
		return nil, err
	}
	for _, a := range actions {
		if a.id == id {
			return a, nil
		}
	}
	return nil, errNotAvailable
}

var errNotAvailable = errors.New("no Action with that id is available. Use list_actions to see the ones that are")

// expire makes the next call load everything again.
func (c *catalog) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loaded = time.Time{}
}

// readUserKinds reads the user's own settings. Anything unclear in the file is an error.
func (c *catalog) readUserKinds() (map[string]string, error) {
	if c.path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(c.path)
	if errors.Is(err, fs.ErrNotExist) && !c.seenFile {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("can't read mcp-actions.yaml: %w", err)
	}
	c.seenFile = true

	var file struct {
		Actions map[string]string `yaml:"actions"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true) // Also refuses the same id twice
	if err := dec.Decode(&file); errors.Is(err, io.EOF) {
		return nil, errors.New("mcp-actions.yaml is empty. It needs at least this line: actions: {}")
	} else if err != nil {
		return nil, fmt.Errorf("mcp-actions.yaml isn't valid: %w", err)
	}
	if dec.Decode(new(any)) != io.EOF {
		return nil, errors.New("mcp-actions.yaml isn't valid: it has more than one document")
	}
	for id, kind := range file.Actions {
		if !slices.Contains([]string{kindBlocked, kindForm, kindLookup, kindRun}, kind) {
			return nil, fmt.Errorf("mcp-actions.yaml isn't valid: the kind for %q must be blocked, form, lookup or run", id)
		}
	}
	return file.Actions, nil
}

// OliveTin gives an Action without an id a new UUID at every start.
var uuidPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func (c *catalog) load() ([]*action, error) {
	user, err := c.readUserKinds()
	if err != nil {
		return nil, err
	}
	if err := c.ot.checkVersion(); err != nil {
		return nil, err
	}
	list, err := c.ot.actions()
	if err != nil {
		return nil, err
	}

	count := map[string]int{}
	for _, api := range list {
		count[api.ID]++
	}
	for id := range user {
		if count[id] == 0 {
			c.logOnce("mcp-actions.yaml: OliveTin has no Action with the id %q", id)
		}
	}
	var actions []*action
	for _, api := range list {
		if api.ID == "" || uuidPattern.MatchString(api.ID) {
			continue
		}
		if count[api.ID] > 1 {
			c.logOnce("%q isn't available, because more than one Action has that id", api.ID)
			continue
		}
		a := newAction(api)
		if a.kind = c.kind(a, user[a.id]); a.kind != kindBlocked {
			actions = append(actions, a)
		}
	}
	return actions, nil
}

func (c *catalog) kind(a *action, user string) string {
	builtin := builtinKinds[a.id]
	hasSecret := slices.ContainsFunc(a.fields, func(f field) bool { return f.secret })
	switch {
	case builtin == kindBlocked:
		if user != "" && user != kindBlocked {
			c.logOnce("mcp-actions.yaml: %q stays blocked, because that can't be changed", a.id)
		}
		return kindBlocked
	case user == kindBlocked:
		return kindBlocked
	case hasSecret:
		if user != "" && user != kindForm {
			c.logOnce("mcp-actions.yaml: %q stays a form, because it has a secret field", a.id)
		}
		return kindForm
	case user != "":
		return user
	case builtin != "":
		return builtin
	}
	return kindRun
}

func (c *catalog) logOnce(format string, args ...any) {
	if line := fmt.Sprintf(format, args...); !c.logged[line] {
		c.logged[line] = true
		log.Print(line)
	}
}
