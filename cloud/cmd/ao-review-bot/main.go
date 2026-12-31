// Command ao-review-bot runs the isolated, single-repository pilot gateway.
// It never boots worker, OAuth, billing or session services.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"time"

	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
	"github.com/aoagents/agent-orchestrator/cloud/internal/githubapp"
	"github.com/aoagents/agent-orchestrator/cloud/internal/postgres"
)

type config struct {
	AllowPublish                                                      bool
	Scope                                                             bot.Scope
	Listen, ServerCert, ServerKey, DaemonCA, DaemonSHA256, PrivateKey string
}

func run() error {
	var c config
	raw, err := os.ReadFile(os.Getenv("AO_REVIEW_SERVER_CONFIG"))
	if err != nil {
		return err
	}
	if json.Unmarshal(raw, &c) != nil || c.Listen == "" || !c.Scope.Valid() {
		return errors.New("invalid review server configuration")
	}
	fp, err := hex.DecodeString(c.DaemonSHA256)
	if err != nil || len(fp) != 32 {
		return errors.New("invalid daemon certificate fingerprint")
	}
	ca, err := os.ReadFile(c.DaemonCA)
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return errors.New("invalid daemon CA")
	}
	key, err := os.ReadFile(c.PrivateKey)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	store, err := postgres.Open(ctx, os.Getenv("AO_REVIEW_DATABASE_URL"))
	if err != nil {
		return errors.New("review inbox unavailable")
	}
	defer store.Close()
	app, err := githubapp.NewReviewApp(c.Scope, os.Getenv("AO_REVIEW_WEBHOOK_SECRET"), string(key), [32]byte(fp), store, c.AllowPublish)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /hooks/github", app.Webhook)
	mux.HandleFunc("POST /review/v1", app.RPC)
	server := &http.Server{Addr: c.Listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 8 * time.Second, WriteTimeout: 55 * time.Second, IdleTimeout: 60 * time.Second,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: roots}}
	return server.ListenAndServeTLS(c.ServerCert, c.ServerKey)
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
