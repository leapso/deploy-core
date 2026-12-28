#!/bin/sh
# Exercises every route on an isolated Docker ("deploy-test-dind" container), without touching
# the containers of the machine. Everything is deleted at the end.
#   KEEP=1  keeps the container, to look around or run again faster
#   ONLY=TestServerFirewall  runs only these tests
set -eu
cd "$(dirname "$0")/.."
BOX=deploy-test-dind
TMP=${TMPDIR:-/tmp}/deploy-test
GO=${GO:-go}
IMAGES="alpine:3.21 busybox:latest caddy:2-alpine nginx:alpine traefik/whoami:latest traefik/whoami:v1.10 registry:2 rclone/rclone:latest gitea/gitea:1.22
postgres:16-alpine postgres:17-alpine mariadb:11.4 mariadb:11.8 redis:7-alpine redis:8-alpine mysql:8.0 mysql:8.4 mongo:7.0 mongo:8.0"
in_box() { docker exec "$BOX" sh -c "$1"; }
clean() { [ -n "${KEEP:-}" ] || { docker rm -fv "$BOX" >/dev/null 2>&1 || true; rm -rf "$TMP"; }; }
trap clean EXIT

mkdir -p "$TMP/updates"
ARCH=$(docker version --format '{{.Server.Arch}}')
build() { CGO_ENABLED=0 GOOS=linux GOARCH=$ARCH $GO build -ldflags "-X main.version=$2" -o "$1" "./${3:-cmd/deploy-core}"; }
build "$TMP/deploy-core" 0.1.0 & build "$TMP/updates/d11" 0.1.1 & build "$TMP/updates/d12" 0.1.2 scripts/broken & wait
CONTRACT=$(sed -n 's/^  version: "\(.*\)"$/\1/p' api/openapi.yaml)
sum() { shasum -a 256 "$1" 2>/dev/null | cut -d' ' -f1; }
manifest() { printf '{"version":"%s","contract":"%s","notes":"trial","assets":{"linux-%s":{"url":"http://127.0.0.1:9100/%s","sha256":"%s"}}}' "$2" "${5-$CONTRACT}" "$ARCH" "$3" "$4" > "$TMP/updates/$1.json"; }
manifest major 0.1.1 d11 "$(sum "$TMP/updates/d11")" 99.0
manifest good 0.1.1 d11 "$(sum "$TMP/updates/d11")"
manifest corrupt 0.1.2 d12 0000
manifest broken 0.1.2 d12 "$(sum "$TMP/updates/d12")"

load() { # missing images: the cleanup test deletes some, KEEP=1 finds them back here
  for i in $IMAGES; do
    in_box "docker image inspect $i" >/dev/null 2>&1 && continue
    if docker image inspect "$i" >/dev/null 2>&1; then docker save "$i" | docker exec -i "$BOX" docker load -q; else in_box "docker pull -q $i"; fi
  done
}
if ! docker inspect "$BOX" >/dev/null 2>&1; then
  docker run -d --privileged --name "$BOX" -e DOCKER_TLS_CERTDIR= -v "$TMP:/work" \
    -p 127.0.0.1:17070:7070 -p 127.0.0.1:18080:80 -p 127.0.0.1:13000:3000 docker:dind --log-level=error >/dev/null
  until in_box 'docker info' >/dev/null 2>&1; do sleep 1; done
  load
  in_box 'docker run -d --name reg -p 127.0.0.1:5000:5000 registry:2
    docker run -d --name s3 -p 127.0.0.1:9000:9000 rclone/rclone serve s3 --auth-key testkey,testsecret --addr :9000 /data
    docker exec s3 mkdir -p /data/backups
    docker run -d --name gitea --restart always -p 3000:3000 -e GITEA__security__INSTALL_LOCK=true -e GITEA__server__ROOT_URL=http://127.0.0.1:3000/ -e GITEA__database__DB_TYPE=sqlite3 gitea/gitea:1.22
    docker run -d --name files --network host -v /work/updates:/www:ro busybox:latest httpd -f -p 127.0.0.1:9100 -h /www' >/dev/null
  until in_box 'docker exec -u git gitea gitea admin user create --username dev --password devpass123 --email dev@example.com --admin --must-change-password=false' >/dev/null 2>&1; do sleep 2; done
else
  load
fi
printf 'umask 077; while true; do deploy-core serve --log-level debug --public-url https://api.example.com --public-ip 203.0.113.10 --update-url http://127.0.0.1:9100/latest.json >> /work/core.log 2>&1; sleep 0.5; done\n' > "$TMP/loop.sh"
in_box 'command -v ufw >/dev/null || apk add -q --no-cache ufw nftables ip6tables'
in_box "pkill -f '[l]oop.sh'; pkill deploy-core; sleep 1; cp /work/deploy-core /usr/local/bin/deploy-core"
docker exec -d "$BOX" sh /work/loop.sh
until in_box 'wget -qO- http://127.0.0.1:7070/v1/health' >/dev/null 2>&1; do sleep 1; done

KEY=$(in_box 'cat /var/lib/deploy-core/api-key')
export DEPLOY_TEST_KEY="$KEY" DEPLOY_TEST_HITS="$TMP/hits"
rm -f "$DEPLOY_TEST_HITS"
$GO test -c -tags integration -o "$TMP/tests" ./internal/api
if [ -n "${ONLY:-}" ]; then
  cd internal/api
  DEPLOY_TEST_SERVER=1 "$TMP/tests" -test.v -test.timeout 10m -test.run "$ONLY"
  exit
fi
fail=0
# Independent groups, three at a time: the machine is not overloaded.
wave() {
  pids=
  n=0
  for g in "$@"; do
    n=$((n + 1))
    (cd internal/api && "$TMP/tests" -test.v -test.timeout 10m -test.run "$g") > "$TMP/output-$n" 2>&1 &
    pids="$pids $!"
  done
  for p in $pids; do wait "$p" || fail=1; done
  while [ "$n" -gt 0 ]; do grep -E '^(---|FAIL|ok|panic)|_test.go:' "$TMP/output-$n" || true; n=$((n - 1)); done
}
wave TestProjects TestPostgres 'TestFailures|TestImport'
wave TestMariaDB TestMongo 'TestGit|TestImages|TestLogs|TestVolumes'
wave TestAttack
# Settings, restarts, update and cleanup: alone, at the end.
(cd internal/api && DEPLOY_TEST_SERVER=1 DEPLOY_TEST_ALL=1 "$TMP/tests" -test.v -test.timeout 10m -test.run TestServer) || fail=1
exit $fail
