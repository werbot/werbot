#!/bin/sh
# Generates the test-only TLS material of the audit export stand
# (deploy/e2e/audit-export.yaml) into tls/ (gitignored): a CA, a server
# certificate for localhost and 127.0.0.1 (OTel Collector and rsyslog) and a
# client certificate werbot presents to the Collector's syslog receiver,
# valid for 10 years. ECDSA P-256: GnuTLS (rsyslog) and Go both take it.
# make e2e-audit runs it before every stand start. Run from any directory.
set -eu
mkdir -p "$(dirname "$0")/tls"
cd "$(dirname "$0")/tls"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

openssl ecparam -name prime256v1 -genkey -noout -out "$tmp/ca-key.pem"
openssl req -x509 -new -key "$tmp/ca-key.pem" -sha256 -days 3650 \
  -subj "/CN=werbot audit export stand test CA" \
  -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" \
  -out ca.pem

openssl ecparam -name prime256v1 -genkey -noout | openssl pkcs8 -topk8 -nocrypt -out server-key.pem
openssl req -new -key server-key.pem -subj "/CN=localhost" -out "$tmp/server.csr"
printf '%s\n' "basicConstraints=critical,CA:FALSE" "keyUsage=critical,digitalSignature" \
  "extendedKeyUsage=serverAuth" "subjectAltName=DNS:localhost,IP:127.0.0.1" > "$tmp/server.ext"
openssl x509 -req -in "$tmp/server.csr" -CA ca.pem -CAkey "$tmp/ca-key.pem" -CAcreateserial \
  -CAserial "$tmp/ca.srl" -sha256 -days 3650 -extfile "$tmp/server.ext" -out server.pem

# the client certificate of werbot's syslog sink (the Collector requires one)
openssl ecparam -name prime256v1 -genkey -noout | openssl pkcs8 -topk8 -nocrypt -out client-key.pem
openssl req -new -key client-key.pem -subj "/CN=werbot" -out "$tmp/client.csr"
printf '%s\n' "basicConstraints=critical,CA:FALSE" "keyUsage=critical,digitalSignature" \
  "extendedKeyUsage=clientAuth" > "$tmp/client.ext"
openssl x509 -req -in "$tmp/client.csr" -CA ca.pem -CAkey "$tmp/ca-key.pem" -CAcreateserial \
  -CAserial "$tmp/ca.srl" -sha256 -days 3650 -extfile "$tmp/client.ext" -out client.pem

# the containers read the keys as root; the test reads them as the user
chmod 644 ./*.pem
