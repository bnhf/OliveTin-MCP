// olivetin-mcp lets an AI app use the Actions in OliveTin-for-Channels, within fixed rules.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// Also in bundle/manifest.json. The date and time of the release: YYYY.MM.DD.HHMM
	version    = "2026.12.31.0408"
	configFile = "/config/mcp-actions.yaml"
)

type settings struct {
	token   string
	baseURL string // Where this server reaches OliveTin
	linkURL string // Where the user's browser reaches OliveTin
	port    string
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--stdio" {
		runStdio(os.Getenv("OLIVETIN_URL"))
		return
	}

	set, err := readSettings(os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	if err := createStarterFile(configFile); err != nil {
		log.Fatal(err)
	}
	cat := newCatalog(configFile, newOliveTin(set.baseURL))
	if _, err := cat.readUserKinds(); err != nil {
		log.Fatal(err)
	}

	server := &http.Server{
		Addr:              ":" + set.port,
		Handler:           newHandler(set, cat),
		ReadHeaderTimeout: 10 * time.Second,
	}
	stop, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	go func() {
		<-stop.Done()
		server.Close()
	}()

	log.Printf("olivetin-mcp %s is listening on port %s", version, set.port)
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

// runStdio serves the app that started this program, such as Claude Desktop, until it closes the connection.
// It opens no port and uses no files. Only MCP messages go to stdout, and logs go to stderr.
func runStdio(address string) {
	baseURL, err := cleanAddress(address)
	cat := newCatalog("", newOliveTin(baseURL))
	cat.fault = err // The app wouldn't show why the program stopped, so let the tools say it
	stop, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	log.Printf("olivetin-mcp %s started by an app", version)
	err = newMCPServer(settings{baseURL: baseURL, linkURL: baseURL}, cat).Run(stop, &mcp.StdioTransport{})
	log.Printf("The app closed the connection: %v", err)
}

// cleanAddress accepts what a user might type, such as 192.168.1.10:1337, and keeps only the host and port.
func cleanAddress(address string) (string, error) {
	address = strings.TrimSpace(address)
	if !strings.Contains(address, "://") {
		address = "http://" + address
	}
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", errors.New("the OliveTin address is missing or not valid. Tell the user to correct it in this extension's settings. It's the address they use to open OliveTin in their browser, such as http://192.168.1.10:1337")
	}
	return u.Scheme + "://" + u.Host, nil
}

func readSettings(getenv func(string) string) (settings, error) {
	set := settings{token: getenv("MCP_TOKEN"), port: getenv("MCP_PORT")}
	if len(set.token) < 32 {
		return set, errors.New("MCP_TOKEN is missing or too short. Set it to a random value of at least 32 characters")
	}
	if set.port == "" {
		set.port = "1341"
	}
	if n, err := strconv.Atoi(set.port); err != nil || n < 1 || n > 65535 {
		return set, errors.New("MCP_PORT must be a number from 1 to 65535")
	}
	var err error
	if set.baseURL, err = checkURL("OLIVETIN_URL", getenv("OLIVETIN_URL")); err != nil {
		return set, err
	}
	set.linkURL = set.baseURL
	if link := getenv("OLIVETIN_LINK_URL"); link != "" {
		set.linkURL, err = checkURL("OLIVETIN_LINK_URL", link)
	}
	return set, err
}

func checkURL(name, value string) (string, error) {
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%s is missing or not valid. Use an address such as http://olivetin:1337", name)
	}
	return strings.TrimRight(value, "/"), nil
}

func newHandler(set settings, cat *catalog) http.Handler {
	server := newMCPServer(set, cat)
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true})

	mux := http.NewServeMux()
	mux.Handle("/mcp", requireToken(set.token, http.NewCrossOriginProtection().Handler(handler)))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") })
	return mux
}

// requireToken answers 401, and nothing else, unless the request has the right token in its header.
func requireToken(token string, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, given, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		got := sha256.Sum256([]byte(given))
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 || !strings.EqualFold(scheme, "Bearer") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
