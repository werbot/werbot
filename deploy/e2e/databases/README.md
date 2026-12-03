# Databases stand

`make e2e-databases` runs `gencerts.sh` before it starts the stand
(`deploy/e2e/databases.yaml`): PostgreSQL 18 on `127.0.0.1:15432`, MySQL 8.4 on
`127.0.0.1:13306` and MariaDB 11 on `127.0.0.1:13307`, all with TLS, plus Redis 8
(`127.0.0.1:6380`, TLS `6381`), MongoDB 8 (`127.0.0.1:27018`, one-node replica
set `rs0`) and Elasticsearch 9 (`http://127.0.0.1:9201`).

## TLS material

The script writes a fresh test-only CA, a server certificate for `localhost`,
`127.0.0.1` and `db.local` and a client certificate for the `werbot_x509`
account (`client.pem`, `client-key.pem`) to `tls/` (gitignored). The servers and
the integration tests (`TestVerifyFullRealPostgres`, the mysqlconnector
`*_integration_test.go`) use them. No key is committed; the CA key is never
written to disk outside a temporary directory.

## MySQL and MariaDB accounts

`init-mysql.sql` and `init-mariadb.sql` create the database `app` with a table
`t` of three rows and these test-only accounts, each with the password
`werbot-stand-pw`:

| Account | Rights | Used for |
|---|---|---|
| `werbot` | all on `app.*` (`caching_sha2_password` on MySQL) | the resource's username |
| `werbot_native` (MySQL) | all on `app.*`, `mysql_native_password` | native password logins |
| `werbot_ro` | `SELECT, SHOW VIEW ON app.*` | `agent_readonly` ok, agent sessions |
| `werbot_rw` | `SELECT, INSERT ON app.*` | `agent_readonly` has_write |
| `werbot_role` | `SELECT ON app.*`, default role `werbot_writer` (`INSERT`) | role grants |
| `werbot_via` (MariaDB) | `SELECT ON app.*`, `IDENTIFIED VIA … USING … OR unix_socket` | `SHOW GRANTS` with a plugin chain |
| `werbot_x509` | `SELECT ON app.*`, `REQUIRE X509`, no password | client certificates |

`root` has the password `password`. The MySQL entrypoint turns the image's host
cache back on, so that handshake errors count toward `max_connect_errors`.

## Redis, MongoDB and Elasticsearch accounts

All test-only; `gencerts.sh` also writes `tls/mongo-keyfile` (the replica-set
keyFile, new on every run).

| Service | Account | Password | Rights |
|---|---|---|---|
| Redis | `app` | `werbot-stand-pw` | `~* &* +@all` |
| Redis | `agent` | `werbot-stand-pw` | `~* &* -@all +@read +ping` |
| Redis | `default` | - | off |
| MongoDB | `root` | `password` | root, created by the image |
| MongoDB | `app` | `werbot-stand-pw` | `root` on `admin` |
| MongoDB | `agent` | `werbot-stand-pw` | `readAnyDatabase` on `admin` |
| Elasticsearch | `elastic` | `password` | superuser |

Redis TLS (`6381`) uses the stand pair and asks for no client certificate.
Elasticsearch speaks plain HTTP; the integration-test helper creates its users,
roles and API keys with the `elastic` password.

## Client matrix

With `WERBOT_TEST_MYSQL_CLIENTS=1` (set by `make e2e-databases`),
`TestCLIMatrix` runs the `mysql` clients of `mysql:8.4.11` and `mysql:9.7.2` and
the `mariadb` client of `mariadb:11.8.8` (images by digest) as
`docker run --rm --name werbot-mysqlcli-<random> --network host` against the
gateway in front of both servers. The `mariadb` client logs in to the gateway
with its `caching_sha2_password` client plugin.
