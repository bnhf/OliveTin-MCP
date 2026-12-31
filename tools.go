package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const instructions = `Use list_actions to find an Action and describe_action to see its fields.
Never ask for a password or other secret. Use open_form, give the user the link, and tell them which fields to fill in before pressing Start.`

const (
	noInput     = `{"type":"object","properties":{},"additionalProperties":false}`
	idInput     = `{"type":"object","properties":{"id":{"type":"string","description":"The Action's id, from list_actions"}},"required":["id"],"additionalProperties":false}`
	runIDInput  = `{"type":"object","properties":{"run_id":{"type":"string","description":"The run_id from look_up or run_action"}},"required":["run_id"],"additionalProperties":false}`
	valuesInput = `{"type":"object","properties":{"id":{"type":"string","description":"The Action's id, from list_actions"},"values":{"type":"object","description":"Field names and their values, from describe_action","additionalProperties":{"type":["string","integer","boolean"]}}},"required":["id"],"additionalProperties":false}`
)

type input struct {
	ID     string                     `json:"id"`
	RunID  string                     `json:"run_id"`
	Values map[string]json.RawMessage `json:"values"`
}

// outcome is what a tool returns, and what the log line says about it.
type outcome struct {
	text    string
	isError bool
	action  string
	exit    string
}

func refuse(actionID string, err error) outcome {
	message := err.Error()
	if errors.Is(err, errUnreachable) {
		message = errUnreachable.Error() // The details are in the log
	}
	return outcome{text: message, isError: true, action: actionID, exit: "refused"}
}

type app struct {
	set  settings
	cat  *catalog
	runs *runner
}

func newMCPServer(set settings, cat *catalog) *mcp.Server {
	return (&app{set: set, cat: cat, runs: newRunner(cat.ot, set.token)}).server()
}

func (a *app) server() *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "olivetin-mcp", Version: version},
		&mcp.ServerOptions{Instructions: instructions})

	const readOutput = " An exit code of 0 doesn't always mean it worked, so read the output."
	yes := true
	add := func(name, description, schema string, hints *mcp.ToolAnnotations, handle func(context.Context, input, map[string]string) outcome) {
		tool := &mcp.Tool{Name: name, Description: description, InputSchema: json.RawMessage(schema), Annotations: hints}
		server.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			start := time.Now()
			in, values, err := readInput(req.Params.Arguments, schema)
			var out outcome
			if err != nil {
				out = refuse("", err)
			} else {
				out = handle(ctx, in, values)
			}
			// Only ids from OliveTin's list are logged, never anything else the AI sent
			if out.action == "" {
				out.action = "-"
			}
			log.Printf("tool=%s action=%s exit=%s time=%.1fs", name, out.action, out.exit, time.Since(start).Seconds())
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: out.text}}, IsError: out.isError}, nil
		})
	}
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}

	add("list_actions", "Lists the id, title and kind of every available Action. The first line is the version of this connector (extension), for when the user asks which version they have. The kinds are: lookup (use look_up, changes nothing), run (use run_action, may change something) and form (use open_form, and the user starts it).", noInput, readOnly, a.listActions)
	add("describe_action", "Shows an Action's fields, with their defaults and choices, and any notices to show the user before running it.", idInput, readOnly, a.describeAction)
	add("look_up", "Runs an Action of the kind lookup, which changes nothing on the DVR or its containers."+readOutput, valuesInput, readOnly, a.runTool(kindLookup))
	add("run_action", "Runs an Action of the kind run or lookup. It may change something, so the user should agree first. Show them any notices from describe_action."+readOutput, valuesInput, &mcp.ToolAnnotations{DestructiveHint: &yes}, a.runTool(kindLookup, kindRun))
	add("get_result", "Returns the result of an Action that took longer than 45 seconds."+readOutput, runIDInput, readOnly, a.getResult)
	add("open_form", "Returns a link to an Action's form in OliveTin, with the given values filled in. It runs nothing. The user opens the link, fills in the rest and presses Start. Every field is optional here.", valuesInput, readOnly, a.openForm)
	return server
}

var (
	errInput    = errors.New("the input isn't valid. Check it against the tool's input schema. In values, use only text, whole numbers, true or false")
	wholeNumber = regexp.MustCompile(`^-?[0-9]+$`)
)

// readInput has one fixed error message, so it never repeats a value.
func readInput(raw json.RawMessage, schema string) (in input, values map[string]string, err error) {
	if len(raw) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF {
			return in, nil, errInput
		}
	}
	if (in.ID != "") != strings.Contains(schema, `"id"`) || (in.RunID != "") != strings.Contains(schema, `"run_id"`) ||
		(len(in.Values) > 0 && schema != valuesInput) {
		return in, nil, errInput
	}
	values = map[string]string{}
	for name, value := range in.Values {
		var text string
		switch s := string(value); {
		case s == "true" || s == "false" || wholeNumber.MatchString(s):
			text = s
		case s == "null" || json.Unmarshal(value, &text) != nil:
			return in, nil, errInput
		}
		values[name] = text
	}
	return in, values, nil
}

func toJSON(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(v); err != nil {
		return err.Error()
	}
	return b.String()
}

func (a *app) listActions(context.Context, input, map[string]string) outcome {
	actions, err := a.cat.get()
	if err != nil {
		return refuse("", err)
	}
	var b strings.Builder
	b.WriteString("This connector is olivetin-mcp, version " + version + "\n\nid | kind | title\n")
	for _, act := range actions {
		fmt.Fprintf(&b, "%s | %s | %s\n", act.id, act.kind, act.title)
	}
	return outcome{text: b.String(), exit: "ok"}
}

type fieldInfo struct {
	Name         string   `json:"name"`
	Description  string   `json:"description,omitempty"`
	Type         string   `json:"type,omitempty"`
	Default      string   `json:"default,omitempty"`
	Choices      []choice `json:"choices,omitempty"`
	NeedsValue   bool     `json:"needs_value"`
	BlankAllowed bool     `json:"blank_allowed,omitempty"`
	Note         string   `json:"note,omitempty"`
}

func (a *app) describeAction(_ context.Context, in input, _ map[string]string) outcome {
	act, err := a.cat.find(in.ID)
	if err != nil {
		return refuse("", err)
	}
	info := struct {
		ID      string      `json:"id"`
		Title   string      `json:"title"`
		Kind    string      `json:"kind"`
		Note    string      `json:"note,omitempty"`
		Notices []string    `json:"notices_to_show_the_user,omitempty"`
		Fields  []fieldInfo `json:"fields"`
	}{act.id, act.title, act.kind, actionNotes[act.id], act.notices, []fieldInfo{}}
	for _, f := range act.fields {
		switch {
		case f.fixed != nil:
		case f.secret:
			info.Fields = append(info.Fields, fieldInfo{Name: f.name, Description: f.description, Note: "Secret. The user fills this in."})
		default:
			item := fieldInfo{Name: f.name, Description: f.description, Type: f.kind, Default: hideSecrets(f.def), Choices: f.choices, NeedsValue: f.def == "", BlankAllowed: f.kind == rawType}
			if len(f.choices) > 0 {
				item.Type = "dropdown"
			}
			if item.Default != f.def {
				item.Note = "Part of the default is hidden. To use it, leave this field out."
			}
			info.Fields = append(info.Fields, item)
		}
	}
	return outcome{text: toJSON(info), action: act.id, exit: "ok"}
}

func (a *app) runTool(allowed ...string) func(context.Context, input, map[string]string) outcome {
	return func(ctx context.Context, in input, values map[string]string) outcome {
		act, err := a.cat.find(in.ID)
		if err != nil {
			return refuse("", err)
		}
		ok := false
		for _, kind := range allowed {
			ok = ok || kind == act.kind
		}
		if !ok {
			if act.kind == kindRun {
				return refuse(act.id, errors.New("this Action may change something. Use run_action instead"))
			}
			return refuse(act.id, errors.New("only the user can start this Action. Use open_form instead, and give them the link"))
		}
		args, err := act.arguments(values)
		if err != nil {
			return refuse(act.id, err)
		}
		n, err := a.runs.start(act.id, args)
		if err != nil {
			return refuse(act.id, err)
		}
		return a.result(ctx, n)
	}
}

func (a *app) result(ctx context.Context, n *run) outcome {
	if !a.runs.finished(ctx, n) {
		return outcome{text: "The Action is still running. Call get_result with run_id " + n.id + " to get its result. Don't start it again.", action: n.actionID, exit: "running"}
	}
	if strings.HasPrefix(n.text, "OliveTin doesn't know") {
		a.cat.expire()
	}
	return outcome{text: n.text, isError: n.isError, action: n.actionID, exit: n.exit}
}

func (a *app) getResult(ctx context.Context, in input, _ map[string]string) outcome {
	n := a.runs.find(in.RunID)
	actionID := ""
	if n != nil {
		actionID = n.actionID
	}
	// The Action must still be available, unless OliveTin itself can't be reached
	if _, err := a.cat.find(actionID); err != nil && !errors.Is(err, errUnreachable) && (n != nil || !errors.Is(err, errNotAvailable)) {
		return refuse(actionID, err)
	}
	if n == nil {
		return refuse("", errors.New("there is no result with that run_id. Only the last 20 are kept, until this server restarts"))
	}
	return a.result(ctx, n)
}

func (a *app) openForm(_ context.Context, in input, values map[string]string) outcome {
	act, err := a.cat.find(in.ID)
	if err != nil {
		return refuse("", err)
	}
	if !act.hasForm {
		return refuse(act.id, errors.New("this Action has no fields, so it has no form to link to. The user can find it in OliveTin by its title"))
	}
	if err := act.check(values); err != nil {
		return refuse(act.id, err)
	}
	escape := func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }
	info := struct {
		Link    string     `json:"link"`
		Secrets []string   `json:"secret_fields_the_user_fills_in,omitempty"`
		ByHand  []argValue `json:"values_the_user_enters_by_hand,omitempty"`
		Next    string     `json:"next"`
	}{Link: a.set.linkURL + "/?open=" + escape(act.id), Next: "Nothing has been run. Give the user the link, and tell them which fields to fill in before pressing Start."}
	for _, f := range act.fields {
		value, given := values[f.name]
		switch {
		case f.secret:
			info.Secrets = append(info.Secrets, f.name)
		case given && f.kind == rawType:
			info.ByHand = append(info.ByHand, argValue{f.name, value})
		case given:
			info.Link += "&" + escape(f.name) + "=" + escape(value)
		}
	}
	return outcome{text: toJSON(info), action: act.id, exit: "ok"}
}
