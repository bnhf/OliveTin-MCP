package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	keepRuns  = 20
	maxOutput = 100 << 10
)

// runner runs one Action at a time, and keeps going when the AI app disconnects.
type runner struct {
	ot       *olivetin
	token    string // Hidden if it ever shows up in output
	wait     time.Duration
	poll     time.Duration
	giveUp   time.Duration
	lostTime time.Duration

	mu   sync.Mutex
	busy *run
	runs []*run
}

type run struct {
	id, actionID string
	done         chan struct{}

	// Set before done is closed
	text    string
	isError bool
	exit    string
}

func newRunner(ot *olivetin, token string) *runner {
	return &runner{ot: ot, token: token, wait: 45 * time.Second, poll: time.Second, giveUp: 10 * time.Minute, lostTime: 10 * time.Second}
}

func (r *runner) start(actionID string, args []argValue) (*run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.busy != nil {
		return nil, fmt.Errorf("%s is still running, and only one Action can run at a time. Nothing was started. Use get_result with run_id %s, then try again", r.busy.actionID, r.busy.id)
	}
	n := &run{id: "run-" + rand.Text(), actionID: actionID, done: make(chan struct{})}
	r.busy = n
	r.runs = append(r.runs, n)
	if len(r.runs) > keepRuns {
		r.runs = r.runs[1:]
	}
	go func() {
		n.text, n.isError, n.exit = r.follow(actionID, args)
		r.mu.Lock()
		r.busy = nil
		r.mu.Unlock()
		close(n.done)
	}()
	return n, nil
}

func (r *runner) find(id string) *run {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, n := range r.runs {
		if n.id == id {
			return n
		}
	}
	return nil
}

// finished waits for the result, and returns false if it isn't there yet.
func (r *runner) finished(ctx context.Context, n *run) bool {
	select {
	case <-n.done:
		return true
	case <-ctx.Done():
	case <-time.After(r.wait):
	}
	return false
}

// follow starts the Action once, never again, and waits until it's done.
func (r *runner) follow(actionID string, args []argValue) (text string, isError bool, exit string) {
	const mayHaveRun = " The Action may have run, so check before trying again."

	trackingID, err := r.ot.start(actionID, args)
	if err != nil {
		log.Printf("Starting %s failed: %v", actionID, err)
		var op *net.OpError
		switch {
		case errors.Is(err, errNotFound):
			return "OliveTin doesn't know this Action anymore. Nothing was run.", true, "unknown"
		case errors.As(err, &op) && op.Op == "dial":
			return errUnreachable.Error() + ". Nothing was run.", true, "unknown"
		}
		return "OliveTin didn't confirm the start." + mayHaveRun, true, "unknown"
	}

	started, lost := time.Now(), time.Time{}
	for ; time.Since(started) < r.giveUp; time.Sleep(r.poll) {
		entry, err := r.ot.status(trackingID)
		switch {
		case err == nil && entry.Finished:
			return r.describe(entry)
		case err == nil:
			lost = time.Time{}
		case errors.Is(err, errNotFound):
			return "OliveTin was restarted, so the result is unknown." + mayHaveRun, true, "unknown"
		case errors.Is(err, errTooLarge):
			return "The Action finished, but its output is too large to read.", true, "unknown"
		case lost.IsZero():
			lost = time.Now()
		case time.Since(lost) >= r.lostTime:
			log.Printf("Lost the result of %s: %v", actionID, err)
			return "The connection to OliveTin was lost, so the result is unknown." + mayHaveRun, true, "unknown"
		}
	}
	return "The Action was still running after 10 minutes, so its result is unknown.", true, "unknown"
}

func (r *runner) describe(entry *logEntry) (text string, isError bool, exit string) {
	output := cleanOutput(entry.Output, r.token)
	if strings.TrimSpace(output) == "" {
		output = "(no output)"
	}
	exit = strconv.Itoa(entry.ExitCode)
	switch {
	case entry.TimedOut:
		return "The Action took too long, and OliveTin stopped it.\n\n" + output, true, exit
	case entry.ExitCode == -1337:
		return "OliveTin refused to run this:\n\n" + output, true, exit
	case entry.ExitCode != 0:
		return "The Action failed with exit code " + exit + ".\n\n" + output, true, exit
	}
	return "Finished with exit code 0.\n\n" + output, false, exit
}

var (
	// Terminal color codes and other escape sequences
	escapes = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[ -/]*[0-~])`)
	// Text ending in a carriage return, which a terminal would overwrite, such as a spinner
	overwritten = regexp.MustCompile(`[^\n]*\r`)
	lineEnds    = regexp.MustCompile(`\r+\n`)

	addressPassword = regexp.MustCompile(`(://[^\s/:@]*:)[^\s/]+@`)
	querySecret     = regexp.MustCompile(`(?i)((?:[?&;]|\\u0026)(?:password|pass|token|apikey|api_key|key|secret|auth)=)[^\s&"]+`)
	namedSecret     = regexp.MustCompile(`([A-Za-z0-9_.-]*(?:PASS|TOKEN|SECRET|API_KEY|WEBHOOK)[A-Za-z0-9_.-]*["']?[ \t]*(?:[=:]|,[ \t]*"value"[ \t]*:)[ \t]*)(\S[^\n]*)`)
	blankValue      = regexp.MustCompile(`^(?:""|'')?[\s,;}]*$`)
)

// hideSecrets replaces anything that looks like a password or other secret.
func hideSecrets(s string) string {
	s = addressPassword.ReplaceAllString(s, "${1}[hidden]@")
	s = querySecret.ReplaceAllString(s, "${1}[hidden]")
	return namedSecret.ReplaceAllStringFunc(s, func(line string) string {
		m := namedSecret.FindStringSubmatch(line)
		if blankValue.MatchString(m[2]) {
			return line
		}
		return m[1] + "[hidden]"
	})
}

func cleanOutput(s, token string) string {
	s = escapes.ReplaceAllString(s, "")
	s = overwritten.ReplaceAllString(lineEnds.ReplaceAllString(s, "\n"), "")
	if token != "" {
		s = strings.ReplaceAll(s, token, "[hidden]")
	}
	s = hideSecrets(s)
	if len(s) > maxOutput {
		s = strings.ToValidUTF8(s[:maxOutput], "") + "\n\n[The output was cut here, at 100 KB.]"
	}
	return s
}
