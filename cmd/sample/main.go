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

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/sample"
	"github.com/ehrlich-b/reviews/internal/server"
)

func main() {
	port := flag.Int("port", 8080, "HTTP port")
	dir := flag.String("dir", "testdata/sample", "the sample: prs.json, tiers.json and results/")
	token := flag.String("token", "sample-token", "the read token to ask for")
	kick := flag.String("kick-token", "sample-kick-token", "the kick token to ask for")
	flag.Parse()
	if err := run(*port, *dir, *token, *kick); err != nil {
		log.Fatal(err)
	}
}

func run(port int, dir, token, kick string) error {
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
	srv := &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", port), Handler: server.New(store, nil, []string{"acme"}, server.Config{
		ChunkResultsDir: filepath.Join(dir, "results"), RiskTiersPath: filepath.Join(dir, "tiers.json"), ResultsAPIToken: token,
		ResultsKickToken: kick})}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	log.Printf("sample: http://%s/api/sets with Authorization: Bearer %s", srv.Addr, token)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
