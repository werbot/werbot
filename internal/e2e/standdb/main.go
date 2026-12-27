// Command standdb changes in the database of the Playwright e2e what the product has no
// way to change there: it makes a user an instance admin, by the statement of
// docs/organizations.md, or a domain of an organization a verified one, for which the
// server asks real DNS. It reads the database from WERBOT_E2E_DATABASE_URL and refuses
// every database but the stand's. It is not part of the werbot binary.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
)

// standDatabase is the database that web/playwright.config.ts runs the server on.
const standDatabase = "werbot_e2e"

func main() {
	email := flag.String("instance-admin", "", "email of the user who becomes an instance admin")
	domain := flag.String("verify-domain", "", "domain that an organization has added")
	flag.Parse()
	dsn := os.Getenv("WERBOT_E2E_DATABASE_URL")
	if (*email == "") == (*domain == "") || dsn == "" {
		log.Fatal("standdb: one of -instance-admin and -verify-domain, and WERBOT_E2E_DATABASE_URL are required")
	}
	query, arg := "UPDATE users SET instance_admin = true WHERE lower(email) = lower($1)", *email
	if *domain != "" {
		query, arg = "UPDATE org_domain SET verified_at = now(), checked_at = now() WHERE domain = $1", *domain
	}
	if err := update(dsn, query, arg); err != nil {
		log.Fatalf("standdb: %v", err)
	}
}

// update runs query, which has to change the one row of arg.
func update(dsn, query, arg string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	var database string
	if err := conn.QueryRow(ctx, "SELECT current_database()").Scan(&database); err != nil {
		return err
	}
	if database != standDatabase {
		return fmt.Errorf("the database is %q, not %q of the e2e stand", database, standDatabase)
	}
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE werbot_system"); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, query, arg)
		if err == nil && tag.RowsAffected() != 1 {
			err = fmt.Errorf("%d rows for %q, not one", tag.RowsAffected(), arg)
		}
		return err
	})
}
