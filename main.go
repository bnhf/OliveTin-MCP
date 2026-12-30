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
	version    = "2026.12.30"
	configFile = "/config/mcp-actions.yaml"
)

type settings struct {
	token   string
	baseURL string // Where this server reaches OliveTin
	linkURL string // Where the user's browser reaches OliveTin
	port    string
}

func main() {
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
