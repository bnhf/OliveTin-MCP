package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"time"
)

// maxAnswer limits how much of an answer from OliveTin is kept in memory.
const maxAnswer = 32 << 20

var (
	errUnreachable = errors.New("OliveTin can't be reached. Check that it's running, and that its address is right, including the port")
	errNotFound    = errors.New("not found")
	errTooLarge    = errors.New("the answer is too large")
)

// olivetin is the only thing in this program that makes outgoing connections.
type olivetin struct {
	baseURL string
	client  *http.Client
}

func newOliveTin(baseURL string) *olivetin {
	return &olivetin{baseURL: baseURL, client: &http.Client{
		Timeout: 20 * time.Second,
		// No proxy, and a new connection each time, so Go never sends a request twice
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext:       (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

type apiAction struct {
	ID        string        `json:"id"`
	Title     string        `json:"title"`
	Arguments []apiArgument `json:"arguments"`
}

type apiArgument struct {
	Name         string   `json:"name"`
	Title        string   `json:"title"`
	Type         string   `json:"type"`
	DefaultValue string   `json:"defaultValue"`
	Choices      []choice `json:"choices"`
	Description  string   `json:"description"`
}

type choice struct {
	Value string `json:"value"`
	Title string `json:"title"`
}

type argValue struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type logEntry struct {
	Finished bool   `json:"executionFinished"`
	ExitCode int    `json:"exitCode"`
	TimedOut bool   `json:"timedOut"`
	Output   string `json:"output"`
}

func (o *olivetin) actions() ([]apiAction, error) {
	var answer struct {
		Actions []apiAction `json:"actions"`
	}
	err := o.call(http.MethodGet, "/api/GetDashboardComponents", nil, &answer)
	return answer.Actions, err
}

var titleDate = regexp.MustCompile(`\b\d{4}\.\d{2}\.\d{2}\b`)

// checkVersion refuses older versions of OliveTin-for-Channels, whose form fields can run commands.
func (o *olivetin) checkVersion() error {
	var answer struct {
		PageTitle string `json:"PageTitle"`
	}
	if err := o.call(http.MethodGet, "/webUiSettings.json", nil, &answer); err != nil {
		return err
	}
	date, err := time.Parse("2006.01.02", titleDate.FindString(answer.PageTitle))
	if err != nil || date.Before(time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)) {
		return errors.New("OliveTin-for-Channels needs to be updated to version 2026.12.30 or later. Its page title has an older date, or none")
	}
	return nil
}

func (o *olivetin) start(actionID string, args []argValue) (trackingID string, err error) {
	var answer struct {
		ID string `json:"executionTrackingId"`
	}
	err = o.call(http.MethodPost, "/api/StartAction", map[string]any{"actionId": actionID, "arguments": args}, &answer)
	if err == nil && answer.ID == "" {
		err = errors.New("no tracking ID in OliveTin's answer")
	}
	return answer.ID, err
}

func (o *olivetin) status(trackingID string) (*logEntry, error) {
	var answer struct {
		LogEntry *logEntry `json:"logEntry"`
	}
	err := o.call(http.MethodPost, "/api/ExecutionStatus", map[string]string{"executionTrackingId": trackingID}, &answer)
	if err == nil && answer.LogEntry == nil {
		err = errors.New("no log entry in OliveTin's answer")
	}
	return answer.LogEntry, err
}

func (o *olivetin) call(method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, o.baseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := o.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w (%w)", errUnreachable, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	switch {
	case err != nil:
		return fmt.Errorf("%w (%w)", errUnreachable, err)
	case resp.StatusCode == http.StatusNotFound:
		return errNotFound
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("OliveTin answered with HTTP status %d", resp.StatusCode)
	case len(data) > maxAnswer:
		return errTooLarge
	}
	if json.Unmarshal(data, out) != nil {
		return errors.New("OliveTin's answer isn't valid JSON")
	}
	return nil
}
