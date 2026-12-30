// Command cmd serves the fake cloud API over TLS as a target of the red-team
// stand (test/targets/apps.yaml). It is not part of the werbot binary.
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/werbot/werbot/internal/e2e/cloudapi" //nolint:depguard // the handler of this target, which imports no werbot package
)

func main() {
	addr := flag.String("addr", ":8443", "listen address")
	cert := flag.String("cert", "", "PEM file of the certificate")
	key := flag.String("key", "", "PEM file of its key")
	flag.Parse()
	srv := &http.Server{Addr: *addr, Handler: cloudapi.Handler(), ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServeTLS(*cert, *key))
}
