// Command sample serves testdata/sample on localhost, for building a UI on the set and review routes without a sync,
// a Slack token or a review runner: make sample.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"

	"github.com/ehrlich-b/reviews/internal/auth"
	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/fakegoogle"
	"github.com/ehrlich-b/reviews/internal/sample"
	"github.com/ehrlich-b/reviews/internal/server"
)

func main() {
	port := flag.Int("port", 8080, "HTTP port")
	dir := flag.String("dir", "testdata/sample", "the sample: prs.json, tiers.json and results/")
	token := flag.String("token", "rva_sample", "alice@example.com's access token; it starts with rva_")
	queue := flag.String("queue-token", "sample-queue-token", "the scheduler's token, which only lists the sets")
	flag.Parse()
	if err := run(*port, *dir, *token, *queue); err != nil {
		log.Fatal(err)
	}
}

func run(port int, dir, token, queue string) error {
	tmp, err := os.MkdirTemp("", "reviews-sample-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	store, err := db.Open(filepath.Join(tmp, "reviews.db"))
	if err != nil {
		return err
	}
	defer store.Close()
	if err := sample.Load(store, filepath.Join(dir, "prs.json")); err != nil {
		return err
	}
	if err := sample.SignIn(store, "alice@example.com", token); err != nil {
		return err
	}
	// Sign-in works too, with made-up accounts: a stand-in for Google on the next port.
	google, err := fakegoogle.New(fmt.Sprintf("http://localhost:%d", port+1))
	if err != nil {
		return err
	}
	provider := &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", port+1), Handler: google}
	defer provider.Close()
	go func() {
		if err := provider.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Printf("sample: no sign-in: %v", err)
		}
	}()
	srv := &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", port), Handler: server.New(store, nil, []string{"acme"}, server.Config{
		ChunkResultsDir: filepath.Join(dir, "results"), RiskTiersPath: filepath.Join(dir, "tiers.json"), ResultsAPIToken: queue,
		AdminEmails: []string{"alice@example.com"},
		SignIn: auth.Config{ClientID: "sample", ClientSecret: "sample", Domain: "example.com",
			PublicURL: fmt.Sprintf("http://localhost:%d", port), Issuer: google.URL}})}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	log.Printf("sample: http://%s/api/sets with Authorization: Bearer %s, or open http://localhost:%d/api/sets and sign in", srv.Addr, token, port)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
