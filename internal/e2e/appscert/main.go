// Command appscert prints a fresh self-signed certificate and key for
// *.apps.e2e.test as JSON {"cert": "<pem>", "key": "<pem>"}: the Playwright
// apps spec uploads it as the wildcard certificate of a pool. Nothing is
// stored; every run makes a new pair, so no private key lives in the
// repository. It is not part of the werbot binary.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/werbot/werbot/test/wildcard"
)

// Domain is the apps domain the certificate covers.
const Domain = "apps.e2e.test"

func main() {
	certPEM, keyPEM, err := wildcard.Pair(Domain, time.Now())
	if err == nil {
		err = json.NewEncoder(os.Stdout).Encode(map[string]string{"cert": string(certPEM), "key": string(keyPEM)})
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "appscert:", err)
		os.Exit(1)
	}
}
