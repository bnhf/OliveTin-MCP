package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	testToken  = "made-up-test-token-0123456789-abcdef"
	testSecret = "made-up-default-secret"
)

// fake is a stand-in for OliveTin that records every run request.
type fake struct {
	*httptest.Server
	mu      sync.Mutex
	title   string
	actions []apiAction
	entry   logEntry
	status  int // HTTP status for ExecutionStatus
	started []map[string]any
}

func text(name, kind, def string) apiArgument {
	return apiArgument{Name: name, Type: kind, DefaultValue: def, Description: "About " + name}
}

func dropdown(name, def string, values ...string) apiArgument {
	a := apiArgument{Name: name, DefaultValue: def}
	for _, v := range values {
		a.Choices = append(a.Choices, choice{v, "Title " + v})
	}
	return a
}

func newFake(t *testing.T) *fake {
	f := &fake{title: "OliveTin-for-Channels 2026.12.30", status: 200, entry: logEntry{Finished: true, Output: "hello\n"}}
	f.actions = []apiAction{
		{ID: "plain", Title: "Plain"},
		{ID: "fields", Title: "Fields", Arguments: []apiArgument{
			dropdown("size", "small", "small", "large"), text("count", "int", "5"), text("needed", "ascii_sentence", ""),
			text("tag", `regex:^[\w.\-]+$`, "latest"), text("raw", rawType, "")}},
		{ID: "password", Arguments: []apiArgument{text("x", "password", testSecret), text("y", "int", "1"), text("raw", rawType, "")}},
		{ID: "curl", Arguments: []apiArgument{text("CURL_COMMAND", rawType, testSecret)}},
		{ID: "apprise", Arguments: []apiArgument{text("apprise_url", "ascii", testSecret)}},
		{ID: "namedpass", Arguments: []apiArgument{text("password", "ascii", testSecret)}},
		{ID: "padding", Arguments: []apiArgument{dropdown("padding_key", "a", "a", "b"), dropdown("token_kind", "a", "a", "b")}},
		{ID: "confirm", Arguments: []apiArgument{{Type: "confirmation", Description: "Are you sure?"}}},
		{ID: "healthcheck", Arguments: []apiArgument{text("dvr", "ascii", "dvr1"), dropdown("extended_check", "", "0", "1")}},
		{ID: "debuglogs"}, {ID: "deletewatched", Arguments: []apiArgument{text("n", "int", "1")}}, {ID: "one-click-delete"},
		{ID: "0b5f3c1e-7a51-4c0e-9f5e-0123456789ab", Title: "No id"}, {ID: "twice"}, {ID: "twice"},
	}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/webUiSettings.json":
			json.NewEncoder(w).Encode(map[string]string{"PageTitle": f.title})
		case "/api/GetDashboardComponents":
			json.NewEncoder(w).Encode(map[string]any{"actions": f.actions})
		case "/api/StartAction":
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			f.started = append(f.started, body)
			fmt.Fprint(w, `{"executionTrackingId":"olivetin-id"}`)
		case "/api/ExecutionStatus":
			w.WriteHeader(f.status)
			json.NewEncoder(w).Encode(map[string]any{"logEntry": f.entry})
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fake) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fake) runs() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.started)
}

type client struct {
	t    *testing.T
	s    *mcp.ClientSession
	app  *app
	file string
}

// connect starts the server without its 60 seconds of caching, and connects an MCP client over HTTP.
func connect(t *testing.T, f *fake, config string) *client {
	file := filepath.Join(t.TempDir(), "mcp-actions.yaml")
	if config != "" {
		os.WriteFile(file, []byte(config), 0o644)
	}
	cat := newCatalog(file, newOliveTin(f.URL))
	cat.maxAge = 0
	a := &app{set: settings{token: testToken, linkURL: "http://tv:1337"}, cat: cat, runs: newRunner(cat.ot, testToken)}
	a.runs.wait, a.runs.poll, a.runs.lostTime = 300*time.Millisecond, 10*time.Millisecond, 50*time.Millisecond
	server := a.server()
	h := httptest.NewServer(requireToken(testToken, http.NewCrossOriginProtection().Handler(
		mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))))
	t.Cleanup(h.Close)
	s, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: h.URL, HTTPClient: &http.Client{Transport: withToken{}}, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return &client{t, s, a, file}
}

type withToken struct{}

func (withToken) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+testToken)
	return http.DefaultTransport.RoundTrip(r)
}

type values = map[string]any

func (c *client) call(tool string, args values) (string, bool) {
	c.t.Helper()
	res, err := c.s.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		c.t.Fatalf("%s: %v", tool, err)
	}
	out := res.Content[0].(*mcp.TextContent).Text
	if strings.Contains(out, testSecret) || strings.Contains(out, testToken) {
		c.t.Errorf("%s %v shows a secret: %s", tool, args, out)
	}
	return out, res.IsError
}

func (c *client) ok(tool string, args values, want ...string) string {
	c.t.Helper()
	return c.expect(false, tool, args, want)
}

func (c *client) refused(tool string, args values, want ...string) string {
	c.t.Helper()
	return c.expect(true, tool, args, want)
}

func (c *client) expect(isError bool, tool string, args values, want []string) string {
	c.t.Helper()
	out, got := c.call(tool, args)
	if got != isError {
		c.t.Errorf("%s %v: IsError is %v, want %v: %s", tool, args, got, isError, out)
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			c.t.Errorf("%s %v: %q isn't in: %s", tool, args, w, out)
		}
	}
	return out
}

func TestSettings(t *testing.T) {
	good := map[string]string{"MCP_TOKEN": testToken, "OLIVETIN_URL": "http://olivetin:1337/"}
	for _, tc := range []struct{ name, value, want string }{
		{"", "", ""},
		{"MCP_TOKEN", "", "MCP_TOKEN"}, {"MCP_TOKEN", "short-value", "MCP_TOKEN"},
		{"OLIVETIN_URL", "", "OLIVETIN_URL"}, {"OLIVETIN_URL", "olivetin:1337", "OLIVETIN_URL"},
		{"OLIVETIN_LINK_URL", "nonsense", "OLIVETIN_LINK_URL"}, {"MCP_PORT", "x", "MCP_PORT"},
	} {
		set, err := readSettings(func(name string) string {
			if name == tc.name {
				return tc.value
			}
			return good[name]
		})
		if tc.want == "" && (err != nil || set.linkURL != "http://olivetin:1337" || set.port != "1341") {
			t.Errorf("good settings: %+v %v", set, err)
		}
		if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "short-value")) {
			t.Errorf("%s=%q: %v", tc.name, tc.value, err)
		}
	}
}

func TestCleanAddress(t *testing.T) {
	for in, want := range map[string]string{
		"http://192.168.1.10:1337": "http://192.168.1.10:1337", "192.168.1.10:1337": "http://192.168.1.10:1337",
		"  192.168.1.10:1337/ \n": "http://192.168.1.10:1337", "https://tv.example/x?y=1#z": "https://tv.example", "tv": "http://tv",
		"HTTP://tv:1337/?open=x": "http://tv:1337", "http://[::1]:1337/": "http://[::1]:1337",
		"": "", "  ": "", "ftp://tv": "", "http://": "", "http://:1337": "", "my server": "", "tv:port": "", "${user_config.olivetin_url}": "",
	} {
		if got, err := cleanAddress(in); got != want || (err == nil) != (want != "") {
			t.Errorf("%q became %q, %v", in, got, err)
		}
	}
}

func TestBadAddress(t *testing.T) {
	c := connect(t, newFake(t), "")
	_, c.app.cat.fault = cleanAddress("")
	for tool, args := range allTools("plain") {
		c.refused(tool, args, "extension's settings")
	}
}

func TestBundleManifest(t *testing.T) {
	data, _ := os.ReadFile("bundle/manifest.json")
	var manifest struct {
		DisplayName string `json:"display_name"`
		Version     string
		Tools       []struct{ Name string }
	}
	if err := json.Unmarshal(data, &manifest); err != nil || manifest.Version != version {
		t.Errorf("the manifest's version is %q, want %q (%v)", manifest.Version, version, err)
	}
	if manifest.DisplayName != "OliveTin-for-Channels" {
		t.Errorf("the manifest's display_name is %q, but it should stay the same in every release", manifest.DisplayName)
	}
	if !regexp.MustCompile(`^\d{4}\.\d{2}\.\d{2}\.\d{4}$`).MatchString(version) {
		t.Errorf("the version is %q, want YYYY.MM.DD.HHMM", version)
	}
	c := connect(t, newFake(t), "")
	tools, _ := c.s.ListTools(context.Background(), nil)
	names := map[string]bool{}
	for _, tool := range tools.Tools {
		names[tool.Name] = true
	}
	for _, tool := range manifest.Tools {
		if !names[tool.Name] {
			t.Errorf("the manifest has an unknown tool, %q", tool.Name)
		}
		delete(names, tool.Name)
	}
	if len(names) > 0 {
		t.Errorf("the manifest is missing %v", names)
	}
}

func TestAccess(t *testing.T) {
	f := newFake(t)
	h := httptest.NewServer(newHandler(settings{token: testToken}, newCatalog("none", newOliveTin(f.URL))))
	defer h.Close()
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	for _, tc := range []struct {
		path, auth, origin string
		status             int
	}{
		{"/mcp", "", "", 401}, {"/mcp", "Bearer wrong", "", 401}, {"/mcp", "Bearer ", "", 401}, {"/mcp", "Basic " + testToken, "", 401},
		{"/mcp", testToken, "", 401}, {"/mcp", "Bearer " + testToken + "x", "", 401},
		{"/mcp?token=" + testToken, "", "", 401}, {"/mcp?access_token=" + testToken, "", "", 401},
		{"/mcp", "Bearer " + testToken, "", 200}, {"/mcp", "Bearer " + testToken, "http://evil.example", 403},
		{"/healthz", "", "", 200}, {"/other", "", "", 404},
	} {
		req, _ := http.NewRequest("POST", h.URL+tc.path, strings.NewReader(list))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != tc.status || (tc.status == 401 && len(body) > 0) || (tc.path == "/healthz" && string(body) != "ok") {
			t.Errorf("%+v: got %d %q", tc, resp.StatusCode, body)
		}
	}
}

func TestVersion(t *testing.T) {
	f := newFake(t)
	c := connect(t, f, "")
	for _, title := range []string{"OliveTin-for-Channels 2026.12.29", "OliveTin-for-Channels 1970.01.01", "OliveTin", "", "OliveTin 2026.99.99"} {
		f.set(func() { f.title = title })
		for tool, args := range allTools("plain") {
			c.refused(tool, args, "needs to be updated")
		}
	}
	f.set(func() { f.title = "OliveTin-for-Channels 2027.01.01" })
	c.ok("list_actions", nil, "plain", "version "+version)
	if f.runs() != 0 {
		t.Error("something was run")
	}
}

func allTools(id string) map[string]values {
	return map[string]values{"list_actions": {}, "describe_action": {"id": id}, "look_up": {"id": id}, "run_action": {"id": id}, "get_result": {"run_id": "x"}, "open_form": {"id": id}}
}

func TestKinds(t *testing.T) {
	f := newFake(t)
	c := connect(t, f, "")
	list := c.ok("list_actions", nil, "plain | run |", "fields | run |", "password | form |", "curl | form |", "apprise | form |",
		"namedpass | form |", "padding | run |", "healthcheck | lookup |", "deletewatched | form |", "one-click-delete | form |")
	for _, id := range []string{"debuglogs", "0b5f3c1e-7a51-4c0e-9f5e-0123456789ab", "twice", "hidden", ""} {
		if id != "" && strings.Contains(list, id) {
			t.Errorf("%s is listed", id)
		}
		for tool, args := range allTools(id) {
			if tool != "list_actions" && tool != "get_result" {
				c.refused(tool, args)
			}
		}
	}
	for _, id := range []string{"password", "curl", "apprise", "namedpass", "deletewatched"} {
		c.refused("run_action", values{"id": id}, "open_form")
		c.refused("look_up", values{"id": id}, "open_form")
	}
	c.refused("look_up", values{"id": "plain"}, "run_action")
	if f.runs() != 0 {
		t.Fatal("a refused Action was run")
	}
	c.ok("run_action", values{"id": "healthcheck"}, "hello")
	c.ok("look_up", values{"id": "healthcheck"}, "hello")

	f.set(func() { f.actions = append(f.actions, apiAction{ID: "new"}) })
	c.ok("list_actions", nil, "new | run |")
}

func TestHints(t *testing.T) {
	c := connect(t, newFake(t), "")
	tools, err := c.s.ListTools(context.Background(), nil)
	if err != nil || len(tools.Tools) != 6 {
		t.Fatal(tools, err)
	}
	for _, tool := range tools.Tools {
		h, runs := tool.Annotations, tool.Name == "run_action"
		if h.ReadOnlyHint == runs || (runs && (h.DestructiveHint == nil || !*h.DestructiveHint)) {
			t.Errorf("%s has the wrong hints", tool.Name)
		}
	}
	if c.s.InitializeResult().Instructions != instructions {
		t.Error("the instructions are missing")
	}
}

func TestUserFile(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	f := newFake(t)
	c := connect(t, f, "actions:\n  debuglogs: run\n  password: run\n  curl: blocked\n  plain: form\n  fields: lookup\n  padding: blocked\n  gone: run\n  deletewatched: run\n")
	list := c.ok("list_actions", nil, "password | form", "plain | form", "fields | lookup", "deletewatched | run")
	c.ok("list_actions", nil)
	for _, id := range []string{"debuglogs", "curl", "padding"} {
		if strings.Contains(list, id) {
			t.Errorf("%s is listed", id)
		}
		c.refused("describe_action", values{"id": id})
	}
	c.refused("run_action", values{"id": "plain"}, "open_form")
	for _, want := range []string{`"debuglogs" stays blocked`, `"password" stays a form`, `no Action with the id "gone"`} {
		if strings.Count(logs.String(), want) != 1 {
			t.Errorf("%q isn't logged once: %s", want, logs.String())
		}
	}

	good, _ := os.ReadFile(c.file)
	for name, bad := range map[string]string{
		"unknown key": "actions: {}\nother: 1\n", "bad kind": "actions:\n  plain: maybe\n", "no kind": "actions:\n  plain:\n",
		"same id twice": "actions:\n  plain: run\n  plain: form\n", "not YAML": "actions: [", "empty": "", "comments only": "# x\n", "two documents": "actions: {}\n---\nactions: {}\n",
	} {
		os.WriteFile(c.file, good, 0o644)
		c.ok("list_actions", nil)
		logs.Reset()
		os.WriteFile(c.file, []byte(bad), 0o644)
		for tool, args := range allTools("fields") {
			if out, isError := c.call(tool, args); !isError || !strings.Contains(out, "mcp-actions.yaml") {
				t.Errorf("%s: %s wasn't refused: %s", name, tool, out)
			}
		}
		if !strings.Contains(logs.String(), "No Actions are available: mcp-actions.yaml") {
			t.Errorf("%s: the reason isn't logged", name)
		}
	}
	os.Remove(c.file)
	c.refused("list_actions", nil, "mcp-actions.yaml")
	os.WriteFile(c.file, good, 0o644)
	c.ok("list_actions", nil, "plain | form")
}

func TestStarterFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "mcp-actions.yaml")
	if err := createStarterFile(file); err != nil {
		t.Fatal(err)
	}
	if kinds, err := newCatalog(file, nil).readUserKinds(); err != nil || len(kinds) != 0 {
		t.Error(kinds, err)
	}
	os.WriteFile(file, []byte("mine"), 0o644)
	createStarterFile(file)
	if data, _ := os.ReadFile(file); string(data) != "mine" {
		t.Error("an existing file was changed")
	}
	if err := createStarterFile(filepath.Join(t.TempDir(), "missing", "file")); err != nil {
		t.Error(err)
	}
}

func TestValues(t *testing.T) {
	f := newFake(t)
	c := connect(t, f, "")
	good := func(name string, value any) values {
		v := values{"needed": "x", "raw": ""}
		if name != "" {
			v[name] = value
		}
		return values{"id": "fields", "values": v}
	}
	for _, args := range []values{
		good("size", "medium"), good("size", "Title small"), good("size", ""), good("nope", "x"), good("", "x")["values"].(values),
		good("count", ""), good("count", "5x"), good("count", "٣"), good("count", -5), good("count", 1.5), good("count", nil), good("count", []string{"1"}),
		good("needed", ""), good("tag", "$(id)"), good("tag", "a\nb"), good("tag", ""),
		{"id": "fields", "values": values{"raw": ""}}, {"id": "fields", "values": values{"needed": "x"}}, {"id": "fields"},
		{"id": "fields", "values": "x"}, {"id": "fields", "other": 1}, {"id": 5},
		{"id": "healthcheck", "values": values{"extended_check": "0"}}, {"id": "healthcheck", "values": values{"extended_check": "1"}},
	} {
		c.refused("run_action", args)
	}
	if f.runs() != 0 {
		t.Fatal("a refused value reached OliveTin")
	}

	last := func() string {
		f.mu.Lock()
		defer f.mu.Unlock()
		data, _ := json.Marshal(f.started[len(f.started)-1]["arguments"])
		return string(data)
	}
	send := func(args values, want ...values) {
		t.Helper()
		c.ok("run_action", args)
		data, _ := json.Marshal(want)
		if len(want) == 0 {
			data = []byte("[]")
		}
		if last() != string(data) {
			t.Errorf("sent %s, want %s", last(), data)
		}
	}
	arg := func(name, value string) values { return values{"name": name, "value": value} }
	send(good("", nil), arg("size", "small"), arg("count", "5"), arg("needed", "x"), arg("tag", "latest"), arg("raw", ""))
	odd := `$(id) "'` + "`&<>\\ \U0001F600"
	send(values{"id": "fields", "values": values{"size": "large", "count": 12345678901234567, "needed": true, "tag": "v1.0-x", "raw": odd}},
		arg("size", "large"), arg("count", "12345678901234567"), arg("needed", "true"), arg("tag", "v1.0-x"), arg("raw", odd))
	send(values{"id": "healthcheck"}, arg("dvr", "dvr1"), arg("extended_check", "0"))
	send(values{"id": "confirm"})
	long := strings.Repeat("x", 100000)
	send(good("raw", long), arg("size", "small"), arg("count", "5"), arg("needed", "x"), arg("tag", "latest"), arg("raw", long))
}

func TestDescribe(t *testing.T) {
	f := newFake(t)
	f.actions = append(f.actions, apiAction{ID: "notifications"}, apiAction{ID: "address", Arguments: []apiArgument{text("u", "url", "http://me:"+testSecret+"@host")}})
	c := connect(t, f, "")
	c.ok("describe_action", values{"id": "fields"}, `"type": "dropdown"`, `"default": "small"`, `"title": "Title large"`, `"needs_value": true`, `"blank_allowed": true`)
	c.ok("describe_action", values{"id": "password"}, "The user fills this in")
	c.ok("describe_action", values{"id": "confirm"}, "Are you sure?")
	c.ok("describe_action", values{"id": "notifications"}, "CHANNELS_CLIENTS")
	c.ok("describe_action", values{"id": "address"}, "[hidden]")
	if out := c.ok("describe_action", values{"id": "healthcheck"}, "dvr"); strings.Contains(out, "extended") {
		t.Error("extended_check is shown")
	}
}

func TestOpenForm(t *testing.T) {
	f := newFake(t)
	c := connect(t, f, "")
	c.ok("open_form", values{"id": "fields", "values": values{"needed": "a b&c=d+é", "count": 7, "raw": "$(id)"}},
		`"link": "http://tv:1337/?open=fields&count=7&needed=a%20b%26c%3Dd%2B%C3%A9"`, `"value": "$(id)"`)
	c.ok("open_form", values{"id": "password", "values": values{"y": "3"}}, `?open=password&y=3"`, `"x"`)
	c.ok("open_form", values{"id": "confirm"}, "?open=confirm")
	for _, args := range []values{
		{"id": "password", "values": values{"x": testSecret}}, {"id": "curl", "values": values{"CURL_COMMAND": testSecret}},
		{"id": "fields", "values": values{"tag": "$(id)"}}, {"id": "fields", "values": values{"size": "medium"}}, {"id": "fields", "values": values{"count": ""}},
		{"id": "healthcheck", "values": values{"extended_check": "1"}}, {"id": "plain"},
	} {
		if out := c.refused("open_form", args); strings.Contains(out, "http") {
			t.Errorf("a refusal has a link: %s", out)
		}
	}
	if f.runs() != 0 {
		t.Error("open_form ran something")
	}
}

func TestRunning(t *testing.T) {
	f := newFake(t)
	c := connect(t, f, "")
	f.set(func() { f.entry = logEntry{ExitCode: -1337} })
	runID := func(out string) string {
		i := strings.Index(out, "run-")
		if i < 0 {
			t.Fatalf("no run_id in: %s", out)
		}
		return strings.TrimRight(strings.Fields(out[i:])[0], ",")
	}
	id := runID(c.ok("run_action", values{"id": "plain"}, "still running"))
	c.refused("run_action", values{"id": "padding"}, "still running", id)
	c.refused("look_up", values{"id": "healthcheck"}, "still running")
	c.ok("get_result", values{"run_id": id}, "still running")
	c.refused("get_result", values{"run_id": "olivetin-id"}, "no result")
	f.set(func() { f.entry = logEntry{Finished: true, Output: "done"} })
	c.ok("get_result", values{"run_id": id}, "done")
	c.ok("get_result", values{"run_id": id}, "done")
	if f.runs() != 1 {
		t.Errorf("OliveTin got %d run requests, want 1", f.runs())
	}

	// The AI app disconnects
	f.set(func() { f.entry = logEntry{} })
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	c.s.CallTool(ctx, &mcp.CallToolParams{Name: "run_action", Arguments: values{"id": "plain"}})
	cancel()
	id = runID(c.refused("run_action", values{"id": "plain"}, "still running"))
	f.set(func() { f.entry = logEntry{Finished: true, Output: "kept"} })
	c.ok("get_result", values{"run_id": id}, "kept")
	if f.runs() != 2 {
		t.Errorf("OliveTin got %d run requests, want 2", f.runs())
	}

	// Blocked after it was run
	os.WriteFile(c.file, []byte("actions:\n  plain: blocked\n"), 0o644)
	c.refused("get_result", values{"run_id": id})
	os.WriteFile(c.file, []byte("actions: {}\n"), 0o644)

	for _, tc := range []struct {
		entry logEntry
		want  string
	}{
		{logEntry{Finished: true, ExitCode: 4, Output: "exit status 4\n\noops"}, "exit code 4"},
		{logEntry{Finished: true, ExitCode: -1337, Output: "invalid argument"}, "refused"},
		{logEntry{Finished: true, ExitCode: -1, TimedOut: true, Output: "signal: killed"}, "too long"},
	} {
		f.set(func() { f.entry = tc.entry })
		c.refused("run_action", values{"id": "plain"}, tc.want, tc.entry.Output)
	}
	f.set(func() { f.status = 404 })
	c.refused("run_action", values{"id": "plain"}, "restarted", "may have run")
	f.set(func() { f.status = 500 })
	c.refused("run_action", values{"id": "plain"}, "lost", "may have run")
	f.set(func() { f.status = 302 })
	c.refused("run_action", values{"id": "plain"}, "lost")

	f.set(func() { f.status, f.entry = 200, logEntry{} })
	c.app.runs.giveUp = 20 * time.Millisecond
	c.refused("run_action", values{"id": "plain"}, "10 minutes")
	c.app.runs.giveUp = time.Minute
	f.set(func() { f.entry = logEntry{Finished: true, Output: "last"} })
	for range keepRuns {
		c.ok("run_action", values{"id": "plain"}, "last")
	}
	c.refused("get_result", values{"run_id": id}, "no result")

	last := c.app.runs.runs[keepRuns-1].id
	f.Close()
	c.refused("run_action", values{"id": "plain"}, "can't be reached")
	c.ok("get_result", values{"run_id": last}, "last")
}

func TestOutput(t *testing.T) {
	for in, want := range map[string]string{
		"get http://user:p@ss@host:80/x":                     "get http://user:[hidden]@host:80/x",
		"http://host:8089/a@b":                               "http://host:8089/a@b",
		"http://h/x?a=1&token=abc&b=2 y":                     "http://h/x?a=1&token=[hidden]&b=2 y",
		"?Password=x &pass=x ?apikey=x &api_key=x &secret=x": "?Password=[hidden] &pass=[hidden] ?apikey=[hidden] &api_key=[hidden] &secret=[hidden]",
		`"http://h/?key=x\u0026auth=x"`:                      `"http://h/?key=[hidden]"`,
		"?monkey=banana&token=&b=2":                          "?monkey=banana&token=&b=2",
		"ALERT_EMAIL_PASS=a b c\nOK=1":                       "ALERT_EMAIL_PASS=[hidden]\nOK=1",
		"      - PORTAINER_TOKEN: abc # note":                "      - PORTAINER_TOKEN: [hidden]",
		`{"MY_SECRET": "x"}`:                                 `{"MY_SECRET": [hidden]`,
		`[{"name":"X_TOKEN","value":"abc"}]`:                 `[{"name":"X_TOKEN","value":[hidden]`,
		"X_API_KEY=\nX_WEBHOOK=\"\"\nMY_TOKEN: \nNEXT=1":     "X_API_KEY=\nX_WEBHOOK=\"\"\nMY_TOKEN: \nNEXT=1",
		"\x1b[31mred\x1b[0m \x1b]0;title\x07ok\x1b(B":        "red ok",
		"a\r\nspin |\rspin /\rdone\nend\r":                   "a\ndone\n",
		"API_\x1b[1mKEY=abc":                                 "API_KEY=[hidden]",
		"oops " + testToken:                                  "oops [hidden]",
		strings.Repeat("é", maxOutput):                       strings.Repeat("é", maxOutput/2) + "\n\n[The output was cut here, at 100 KB.]",
	} {
		if got := cleanOutput(in, testToken); got != want {
			t.Errorf("%.80q became %.80q, want %.80q", in, got, want)
		}
	}
}

func TestNoToken(t *testing.T) {
	if got := cleanOutput("plain text", ""); got != "plain text" {
		t.Errorf("got %q", got)
	}
}

func TestOneAtATime(t *testing.T) {
	f := newFake(t)
	f.entry = logEntry{}
	c := connect(t, f, "")
	var wg sync.WaitGroup
	results := make([]bool, 10)
	for i := range results {
		wg.Go(func() { _, results[i] = c.call("run_action", values{"id": "plain"}) })
	}
	wg.Wait()
	if n := len(slices.DeleteFunc(results, func(refused bool) bool { return refused })); n != 1 || f.runs() != 1 {
		t.Errorf("%d calls were accepted and %d reached OliveTin, want 1", n, f.runs())
	}
}
