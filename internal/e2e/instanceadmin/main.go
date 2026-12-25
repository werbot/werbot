// Command instanceadmin makes a user of the Playwright e2e an instance admin, by
// the statement of docs/organizations.md: the product has no way to give the
// right. It reads the database from WERBOT_E2E_DATABASE_URL and refuses every
// database but the stand's. It is not part of the werbot binary.
package main

import (
	"context"
	"errors"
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
	email := flag.String("email", "", "email of the user")
	flag.Parse()
	dsn := os.Getenv("WERBOT_E2E_DATABASE_URL")
	if *email == "" || dsn == "" {
		log.Fatal("instanceadmin: -email and WERBOT_E2E_DATABASE_URL are required")
	}
	if err := grant(dsn, *email); err != nil {
		log.Fatalf("instanceadmin: %v", err)
	}
}

// grant sets users.instance_admin of the one user with email.
func grant(dsn, email string) error {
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
		tag, err := tx.Exec(ctx, "UPDATE users SET instance_admin = true WHERE lower(email) = lower($1)", email)
		if err == nil && tag.RowsAffected() != 1 {
			err = errors.New("no user has this email")
		}
		return err
	})
}
