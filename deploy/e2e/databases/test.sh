#!/bin/sh
# Runs the connector tests against the databases stand (deploy/e2e/databases.yaml)
# for the databases named in the arguments: postgres, mysql (with mariadb),
# redis, mongo, es; none means all. Only their stand services start. A stand
# left up keeps its old certificates, so it goes first; a failed start prints
# the stand logs; the redis, mongo and elasticsearch stream budgets
# (HOT_BUDGET=1, Linux only) run last; the stand is always removed at the end.
# make e2e-databases [DB="redis mongo"] runs it from the repository root.
set -u
compose="docker compose -f deploy/e2e/databases.yaml"
[ $# -eq 0 ] && set -- postgres mysql redis mongo es

services=""
clients=""
stream=""
for db in "$@"; do
	case $db in
	postgres) services="$services postgres" ;;
	mysql) services="$services mysql mariadb"
		# the clients that only a test starts
		clients=$(grep -oh '[a-z]*:[0-9][^"]*@sha256:[0-9a-f]*' internal/gateway/mysqlconnector/cli_integration_test.go) ||
			{ echo "no image with a digest in the client test of mysql" >&2; exit 1; } ;;
	redis) services="$services redis"; stream="$stream ./internal/gateway/redisconnector/" ;;
	mongo) services="$services mongo"; stream="$stream ./internal/gateway/mongoconnector/" ;;
	es) services="$services elasticsearch"; stream="$stream ./internal/gateway/esconnector/" ;;
	*) echo "unknown database $db (postgres, mysql, redis, mongo, es)" >&2; exit 2 ;;
	esac
done

$compose down -v
sh deploy/e2e/databases/gencerts.sh || exit 1
# shellcheck disable=SC2086 # word splitting of the lists is intended
sh scripts/pull.sh $compose pull $services && sh scripts/pull.sh $clients || exit 1
# shellcheck disable=SC2086 # word splitting of the service list is intended
$compose up -d --wait $services || { $compose logs --no-color --tail 40; $compose down -v; exit 1; }

rc=0
for db in "$@"; do
	case $db in
	postgres)
		WERBOT_TEST_POSTGRES=127.0.0.1:15432 go test -count=1 -run Real -v ./internal/gateway/pgconnector/ || rc=1 ;;
	mysql)
		WERBOT_TEST_MYSQL=127.0.0.1:13306 WERBOT_TEST_MARIADB=127.0.0.1:13307 WERBOT_TEST_MYSQL_CLIENTS=1 \
			go test -count=1 -v ./internal/gateway/mysqlconnector/ || rc=1 ;;
	redis)
		WERBOT_TEST_REDIS=127.0.0.1:6380 WERBOT_TEST_REDIS_TLS=127.0.0.1:6381 WERBOT_TEST_NOSQL_CLIENTS=1 \
			go test -count=1 -v ./internal/gateway/redisconnector/ ./internal/connector/redis/ || rc=1 ;;
	mongo)
		WERBOT_TEST_MONGO=127.0.0.1:27018 WERBOT_TEST_NOSQL_CLIENTS=1 go test -count=1 -v ./internal/gateway/mongoconnector/ || rc=1 ;;
	es)
		WERBOT_TEST_ES=http://127.0.0.1:9201 WERBOT_TEST_NOSQL_CLIENTS=1 go test -count=1 -v ./internal/gateway/esconnector/ || rc=1 ;;
	esac
done

if [ -n "$stream" ]; then
	# shellcheck disable=SC2086
	HOT_BUDGET=1 WERBOT_TEST_REDIS=127.0.0.1:6380 WERBOT_TEST_MONGO=127.0.0.1:27018 WERBOT_TEST_ES=http://127.0.0.1:9201 \
		go test -p 1 -count=1 -run '^TestHotPath(Redis|Mongo|ES)$/^stream$' -v $stream || rc=1
fi

$compose down -v
exit $rc
