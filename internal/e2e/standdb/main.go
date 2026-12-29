// Command standdb changes in the database of the Playwright e2e what the product has no
// way to change there: it makes a user an instance admin, by the statement of
// docs/organizations.md, or a domain of an organization a verified one, for which the
// server asks real DNS; and it does what only a module can ask for: it gives an
// organization a parent, and makes a request for support one of the MSP. It reads the
// database from WERBOT_E2E_DATABASE_URL and refuses every database but the stand's. It is
// not part of the werbot binary.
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
	child := flag.String("child", "", "id of the organization that gets the parent -parent")
	parent := flag.String("parent", "", "id of the parent for -child")
	msp := flag.String("msp-request", "", "id of a child organization whose pending request becomes one of the MSP")
	flag.Parse()
	dsn := os.Getenv("WERBOT_E2E_DATABASE_URL")
	var query string
	var args []any
	switch {
	case *email != "":
		query, args = "UPDATE users SET instance_admin = true WHERE lower(email) = lower($1)", []any{*email}
	case *domain != "":
		query, args = "UPDATE org_domain SET verified_at = now(), checked_at = now() WHERE domain = $1", []any{*domain}
	case *child != "" && *parent != "":
		query, args = "UPDATE organization SET parent_id = $2 WHERE id = $1", []any{*child, *parent}
	case *msp != "":
		query, args = `UPDATE support_access_request r SET msp_name = p.name
			FROM organization c JOIN organization p ON p.id = c.parent_id
			WHERE c.id = $1 AND r.org_id = c.id AND r.status = 'pending'`, []any{*msp}
	}
	if query == "" || flag.NFlag() != len(args) || dsn == "" {
		log.Fatal("standdb: one of -instance-admin, -verify-domain, -msp-request and the pair -child and -parent, and WERBOT_E2E_DATABASE_URL are required")
	}
	if err := update(dsn, query, args...); err != nil {
		log.Fatalf("standdb: %v", err)
	}
}

// update runs query, which has to change the one row of args.
func update(dsn, query string, args ...any) error {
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
		tag, err := tx.Exec(ctx, query, args...)
		if err == nil && tag.RowsAffected() != 1 {
			err = fmt.Errorf("%d rows for %q, not one", tag.RowsAffected(), args)
		}
		return err
	})
}
