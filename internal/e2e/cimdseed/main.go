// Command cimdseed caches a client metadata document of the Playwright e2e:
// it stores the document of a client_id URL in oauth_client_metadata for 24
// hours, so /oauth/authorize resolves the client without a network fetch.
// It reads the database from DATABASE_URL. It is not part of the werbot binary.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
)

func main() {
	clientID := flag.String("client-id", "", "client_id URL of the document")
	document := flag.String("document", "", "the metadata document (JSON)")
	flag.Parse()
	if *clientID == "" || *document == "" || os.Getenv("DATABASE_URL") == "" {
		log.Fatal("cimdseed: -client-id, -document and DATABASE_URL are required")
	}
	if err := seed(os.Getenv("DATABASE_URL"), *clientID, *document); err != nil {
		log.Fatalf("cimdseed: %v", err)
	}
}

// seed upserts document as the cached metadata of clientID for 24 hours.
func seed(dsn, clientID, document string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, `INSERT INTO oauth_client_metadata (client_id, document, fetched_at, expires_at)
		VALUES ($1, $2::jsonb, now(), now() + interval '24 hours')
		ON CONFLICT (client_id) DO UPDATE SET document = excluded.document, fetched_at = excluded.fetched_at,
			expires_at = excluded.expires_at, error = NULL`, clientID, document)
	return err
}
