package core

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/compose"
	"deploy-core/internal/dockerx"

	"github.com/distribution/reference"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
)

// DBEngine = a database engine offered at creation.
type DBEngine struct {
	Engine   string   `json:"engine"`
	Label    string   `json:"label"`
	Versions []string `json:"versions"` // the first one is the most recent
	Port     int      `json:"port"`
	scheme   string
}

var DBEngines = []DBEngine{
	{"postgres", "PostgreSQL", []string{"18", "17", "16", "15"}, 5432, "postgres"},
	{"mysql", "MySQL", []string{"8.4", "8.0"}, 3306, "mysql"},
	{"mariadb", "MariaDB", []string{"11.8", "11.4", "10.11"}, 3306, "mysql"},
	{"mongodb", "MongoDB", []string{"8.0", "7.0"}, 27017, "mongodb"},
	{"redis", "Redis", []string{"8", "7"}, 6379, "redis"},
}

func dbEngine(name string) *DBEngine {
	for i := range DBEngines {
		if DBEngines[i].Engine == name {
			return &DBEngines[i]
		}
	}
	return nil
}

func dbImage(engine, version string) string {
	switch engine {
	case "postgres", "redis":
		return engine + ":" + version + "-alpine"
	case "mongodb":
		return "mongo:" + version
	}
	return engine + ":" + version
}

// dbDataDir: PostgreSQL 18 stores its data one folder higher.
func dbDataDir(engine, version string) string {
	switch engine {
	case "postgres":
		if n, _ := strconv.Atoi(strings.SplitN(version, ".", 2)[0]); n >= 18 {
			return "/var/lib/postgresql"
		}
		return "/var/lib/postgresql/data"
	case "mongodb":
		return "/data/db"
	case "redis":
		return "/data"
	}
	return "/var/lib/mysql"
}

func engineOfImage(image string) string {
	n, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return ""
	}
	switch path.Base(reference.Path(n)) {
	case "postgres", "postgresql", "postgis", "pgvector", "timescaledb":
		return "postgres"
	case "mysql":
		return "mysql"
	case "mariadb":
		return "mariadb"
	case "mongo", "mongodb":
		return "mongodb"
	case "redis", "valkey":
		return "redis"
	}
	return ""
}

var versionRe = regexp.MustCompile(`^(?:pg)?(\d+(?:\.\d+)*)`)

// Database = a database recognized in a service.
type Database struct {
	Engine, Version, Database, Username, Password string
	Port                                          int
}

func databaseOf(s *compose.Service) *Database { return databaseWith(s, nil) }

// databaseWith reads the credentials in the variables of the service and the project.
func databaseWith(s *compose.Service, shared map[string]string) *Database {
	if s == nil || s.Image == "" {
		return nil
	}
	eng := engineOfImage(s.Image)
	if eng == "" {
		return nil
	}
	d := &Database{Engine: eng, Port: dbEngine(eng).Port}
	if n, err := reference.ParseNormalizedNamed(s.Image); err == nil {
		if t, ok := n.(reference.Tagged); ok {
			if m := versionRe.FindStringSubmatch(t.Tag()); m != nil {
				d.Version = m[1]
			}
		}
	}
	env := map[string]string{}
	if s.UsesShared {
		for k, v := range shared {
			env[k] = v
		}
	}
	for _, v := range s.Env {
		if v.Value != nil {
			env[v.Key] = *v.Value
		} else {
			env[v.Key] = shared[v.Key]
		}
	}
	or := func(keys ...string) string {
		for _, k := range keys {
			if env[k] != "" {
				return env[k]
			}
		}
		return ""
	}
	switch eng {
	case "postgres":
		d.Username, d.Password = or("POSTGRES_USER"), env["POSTGRES_PASSWORD"]
		if d.Username == "" {
			d.Username = "postgres"
		}
		if d.Database = or("POSTGRES_DB"); d.Database == "" {
			d.Database = d.Username
		}
	case "mysql", "mariadb":
		d.Database = or("MARIADB_DATABASE", "MYSQL_DATABASE")
		if d.Username = or("MARIADB_USER", "MYSQL_USER"); d.Username != "" {
			d.Password = or("MARIADB_PASSWORD", "MYSQL_PASSWORD")
		} else {
			d.Username, d.Password = "root", or("MARIADB_ROOT_PASSWORD", "MYSQL_ROOT_PASSWORD")
		}
	case "mongodb":
		d.Username, d.Password, d.Database = env["MONGO_INITDB_ROOT_USERNAME"], env["MONGO_INITDB_ROOT_PASSWORD"], env["MONGO_INITDB_DATABASE"]
	case "redis":
		if d.Password = env["REDIS_PASSWORD"]; d.Password == "" {
			w := strings.Fields(strings.Join(append(slices.Clone(s.Entrypoint), s.Command...), " "))
			if i := slices.Index(w, "--requirepass"); i >= 0 && i+1 < len(w) {
				d.Password = strings.Trim(w[i+1], `"'`)
			}
		}
	}
	return d
}

// dataMount: volume holding the data of the database.
func dataMount(s *compose.Service) *compose.Mount {
	db := databaseOf(s)
	if db == nil {
		return nil
	}
	dir := dbDataDir(db.Engine, "")
	for i := range s.Volumes {
		m := &s.Volumes[i]
		if t := path.Clean(m.Target); m.Type != "tmpfs" && m.Source != "" && (t == dir || strings.HasPrefix(t, dir+"/") || strings.HasPrefix(dir, t+"/")) {
			return m
		}
	}
	return nil
}

func dataVolume(s *compose.Service) string {
	if m := dataMount(s); m != nil && m.Type == "volume" {
		return m.Source
	}
	return ""
}

// GeneratePassword: 32 unambiguous characters, safe in an address.
func GeneratePassword() string {
	const alphabet = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	out := make([]byte, 0, 32)
	b := make([]byte, 64)
	for len(out) < 32 {
		_, _ = rand.Read(b)
		for _, c := range b {
			if int(c) < 256/len(alphabet)*len(alphabet) && len(out) < 32 {
				out = append(out, alphabet[int(c)%len(alphabet)])
			}
		}
	}
	return string(out)
}

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,31}$`)

// newDatabase fills the block of a database service: everything is visible in the compose file.
func newDatabase(f *compose.File, name string, in compose.Source) error {
	eng := dbEngine(in.Engine)
	if eng == nil {
		return apierr.BadField("source.engine", "unknown engine: %s", in.Engine)
	}
	if in.Version == "" {
		in.Version = eng.Versions[0]
	}
	if !slices.Contains(eng.Versions, in.Version) {
		return apierr.BadField("source.version", "available versions: %s", strings.Join(eng.Versions, ", "))
	}
	if in.Database == "" {
		in.Database = "app"
	}
	if in.Username == "" {
		in.Username = "app"
	}
	if in.Password == "" {
		in.Password = GeneratePassword()
	}
	if strings.ContainsAny(in.Password, "\r\n\x00") || len(in.Password) > 128 {
		return apierr.BadField("source.password", "invalid password")
	}
	if in.Engine != "redis" {
		for k, v := range map[string]string{"source.database": in.Database, "source.username": in.Username} {
			if !identRe.MatchString(v) {
				return apierr.BadField(k, `letters, digits, "-" and "_" (32 at most)`)
			}
		}
		if in.Username == "root" && (in.Engine == "mysql" || in.Engine == "mariadb") {
			return apierr.BadField("source.username", "root is reserved")
		}
	}
	if in.Volume == "" {
		in.Volume = name + "-data"
	}
	if !compose.NameRe.MatchString(in.Volume) {
		return apierr.BadField("source.volume", "invalid volume name")
	}
	pw := strings.ReplaceAll(in.Password, "$", "$$") // "$" introduces a shared variable
	var env compose.Pairs
	var test, cmd string
	switch in.Engine {
	case "postgres":
		env = compose.Pairs{{"POSTGRES_DB", in.Database}, {"POSTGRES_USER", in.Username}, {"POSTGRES_PASSWORD", pw}}
		test = `pg_isready -h 127.0.0.1 -U "$$POSTGRES_USER" -d "$$POSTGRES_DB"`
	case "mysql", "mariadb":
		p, admin := "MYSQL_", "mysqladmin"
		if in.Engine == "mariadb" {
			p, admin = "MARIADB_", "mariadb-admin"
		}
		env = compose.Pairs{{p + "DATABASE", in.Database}, {p + "USER", in.Username}, {p + "PASSWORD", pw}, {p + "ROOT_PASSWORD", GeneratePassword()}}
		test = admin + ` ping -h 127.0.0.1 -u"$$` + p + `USER" -p"$$` + p + `PASSWORD" --silent`
	case "mongodb":
		env = compose.Pairs{{"MONGO_INITDB_DATABASE", in.Database}, {"MONGO_INITDB_ROOT_USERNAME", in.Username}, {"MONGO_INITDB_ROOT_PASSWORD", pw}}
		test = `mongosh --quiet --host 127.0.0.1 --eval "db.adminCommand('ping').ok" | grep -q 1`
	case "redis":
		env = compose.Pairs{{"REDIS_PASSWORD", pw}}
		cmd = `sh -c 'exec redis-server --save 60 1 --requirepass "$$REDIS_PASSWORD"'`
		test = `redis-cli -a "$$REDIS_PASSWORD" --no-auth-warning ping | grep -q PONG`
	}
	f.SetRaw(name, "image", dbImage(in.Engine, in.Version))
	f.SetRaw(name, "restart", "unless-stopped")
	if cmd != "" {
		f.SetRaw(name, "command", cmd)
	}
	f.SetRaw(name, "environment", env)
	f.SetRaw(name, "volumes", []string{in.Volume + ":" + dbDataDir(in.Engine, in.Version)})
	f.SetRaw(name, "healthcheck", compose.Pairs{{"test", test}, {"interval", "10s"}, {"timeout", "5s"}, {"retries", 6}, {"start_period", "60s"}})
	f.AddTop("volumes", in.Volume, false)
	return nil
}

// --- Commands run in the container (tools of the same version as the server) ---

type dbTool struct{ engine string }

func sh(s string) []string { return []string{"sh", "-c", s} }

const mongoAuth = `${MONGO_INITDB_ROOT_USERNAME:+--authenticationDatabase admin -u "$MONGO_INITDB_ROOT_USERNAME" -p "$MONGO_INITDB_ROOT_PASSWORD"}`

const redisAuth = `${REDIS_PASSWORD:+-a "$REDIS_PASSWORD"} --no-auth-warning`

const pgVars = `export PGPASSWORD="$POSTGRES_PASSWORD" PGHOST=127.0.0.1 PGUSER="${POSTGRES_USER:-postgres}"; DB="${POSTGRES_DB:-${POSTGRES_USER:-postgres}}"; `

// mysqlVars picks root if its password is known. MYSQL_PWD avoids the password as an argument.
const mysqlVars = `R="${MARIADB_ROOT_PASSWORD:-$MYSQL_ROOT_PASSWORD}"; if [ -n "$R" ]; then U=root; export MYSQL_PWD="$R"; else U="${MARIADB_USER:-$MYSQL_USER}"; export MYSQL_PWD="${MARIADB_PASSWORD:-$MYSQL_PASSWORD}"; fi; DB="${MARIADB_DATABASE:-$MYSQL_DATABASE}"; ` +
	`C=$(command -v mariadb || command -v mysql); D=$(command -v mariadb-dump || command -v mysqldump); `

func (t dbTool) ready() []string {
	switch t.engine {
	case "postgres":
		return sh(pgVars + `pg_isready -q -d "$DB" && psql -d "$DB" -Atc 'select 1' >/dev/null`)
	case "mysql", "mariadb":
		return sh(mysqlVars + `"$C" -h127.0.0.1 -u"$U" -N -e 'select 1' >/dev/null`)
	case "mongodb":
		return sh(`mongosh --quiet --host 127.0.0.1 ` + mongoAuth + ` --eval 'quit(db.adminCommand("ping").ok ? 0 : 1)' >/dev/null`)
	}
	return sh(`redis-cli ` + redisAuth + ` ping | grep -q PONG`)
}

// dump writes a database to stdout; also returns the file extension.
func (t dbTool) dump() ([]string, string) {
	switch t.engine {
	case "postgres":
		return sh(pgVars + `exec pg_dump -Fc -d "$DB"`), "dump"
	case "mysql", "mariadb":
		return sh(`set -e; ` + mysqlVars + `[ -n "$DB" ] || { echo "no database set (MYSQL_DATABASE)" >&2; exit 1; }; "$D" -h127.0.0.1 -u"$U" --single-transaction --quick --routines --triggers --no-tablespaces "$DB" > /tmp/deploy-dump.sql; gzip -c /tmp/deploy-dump.sql; rm -f /tmp/deploy-dump.sql`), "sql.gz"
	case "mongodb":
		return sh(`exec mongodump --quiet --host 127.0.0.1 ` + mongoAuth + ` --archive --gzip`), "archive.gz"
	}
	return sh(`set -e; F=/tmp/deploy-dump.rdb; redis-cli ` + redisAuth + ` --rdb "$F" >/dev/null; cat "$F"; rm -f "$F"`), "rdb"
}

// restore reads a backup from stdin and replaces the content of the database.
func (t dbTool) restore(sameDatabase bool) []string {
	switch t.engine {
	case "postgres":
		// Imported aside, then swapped: a failure leaves the database intact.
		acl := " --no-acl"
		if sameDatabase {
			acl = ""
		}
		return sh(pgVars + `set -e; T="${DB}_deploy_restore"; dropdb --if-exists --maintenance-db=template1 "$T" 2>/dev/null; createdb --maintenance-db=template1 -T template0 "$T"; ` +
			`if ! pg_restore --exit-on-error --no-owner` + acl + ` -d "$T"; then dropdb --maintenance-db=template1 "$T"; exit 1; fi; ` +
			`psql -q -v ON_ERROR_STOP=1 -d template1 -v db="$DB" -v t="$T" <<'SQL'
select pg_terminate_backend(pid) from pg_stat_activity where datname = :'db' \g /dev/null
drop database :"db" with (force);
alter database :"t" rename to :"db";
SQL`)
	case "mysql", "mariadb":
		return sh(`set -e; ` + mysqlVars + `gunzip > /tmp/deploy-restore.sql; "$C" -h127.0.0.1 -u"$U" -e "drop database if exists \` + "`$DB\\`; create database \\`$DB\\`" + `"; "$C" -h127.0.0.1 -u"$U" "$DB" < /tmp/deploy-restore.sql; rm -f /tmp/deploy-restore.sql`)
	case "mongodb":
		return sh(`exec mongorestore --quiet --host 127.0.0.1 ` + mongoAuth + ` --archive --gzip --drop --nsExclude 'admin.*' --nsExclude 'config.*'`)
	}
	return nil // Redis: its file is replaced while stopped (see restoreRedis)
}

// stats: connections, maximum, size in bytes, version.
func (t dbTool) stats() []string {
	switch t.engine {
	case "postgres":
		return sh(pgVars + `psql -d "$DB" -AtF ' ' -c "select (select count(*) from pg_stat_activity where datname is not null), current_setting('max_connections'), (select sum(pg_database_size(oid)) from pg_database), current_setting('server_version')"`)
	case "mysql", "mariadb":
		return sh(mysqlVars + `"$C" -h127.0.0.1 -u"$U" -N -B -e "select (select count(*) from information_schema.processlist), @@max_connections, (select coalesce(sum(data_length + index_length), 0) from information_schema.tables), version()"`)
	case "mongodb":
		return sh(`mongosh --quiet --host 127.0.0.1 ` + mongoAuth + ` --eval 'const c = db.serverStatus().connections; print(c.current, c.current + c.available, Number(db.adminCommand({listDatabases: 1}).totalSize), db.version())'`)
	}
	return sh(`redis-cli ` + redisAuth + ` info | tr -d '\r' | awk -F: '/^connected_clients:/{c=$2} /^maxclients:/{m=$2} /^used_memory:/{u=$2} /^redis_version:/{v=$2} END{print c+0, m+0, u+0, v}'`)
}

// count: number of tables and rows, to compare before and after a migration.
func (t dbTool) count() []string {
	switch t.engine {
	case "postgres":
		return sh(`set -e; ` + pgVars + `for d in $(psql -d template1 -Atc "select datname from pg_database where not datistemplate order by 1"); do ` +
			`psql -d "$d" -AtF ' ' -c "select count(*), coalesce(sum((xpath('/row/c/text()', query_to_xml(format('select count(*) as c from %I.%I', schemaname, tablename), false, true, '')))[1]::text::bigint), 0) from pg_tables where schemaname not in ('pg_catalog', 'information_schema')"; done | awk '{t+=$1; r+=$2} END{printf "%d %d\n", t, r}'`)
	case "mysql", "mariadb":
		return sh(mysqlVars + `"$C" -h127.0.0.1 -u"$U" -N -B -e "select concat('select count(*) from ', char(96), table_schema, char(96), '.', char(96), table_name, char(96), ';') from information_schema.tables where table_type = 'BASE TABLE' and table_schema not in ('mysql', 'sys', 'information_schema', 'performance_schema')" | "$C" -h127.0.0.1 -u"$U" -N -B | awk '{t++; r+=$1} END{printf "%d %d\n", t, r}'`)
	case "mongodb":
		return sh(`mongosh --quiet --host 127.0.0.1 ` + mongoAuth + ` --eval 'let t = 0, r = 0; for (const d of db.adminCommand({listDatabases: 1}).databases) { if (["admin", "config", "local"].includes(d.name)) continue; const x = db.getSiblingDB(d.name); for (const c of x.getCollectionInfos({type: "collection"})) { t++; r += x.getCollection(c.name).countDocuments({}) } } print(t, r)'`)
	}
	return sh(`redis-cli ` + redisAuth + ` info keyspace | tr -d '\r' | awk -F'[=,]' '/^db/{t++; r+=$2} END{print t+0, r+0}'`)
}

func (e *Engine) execOut(ctx context.Context, id string, cmd []string) (string, error) {
	out, errOut, code, err := e.Docker.Exec(ctx, id, cmd, nil)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("%s", short(strings.TrimSpace(errOut), 400))
	}
	return strings.TrimSpace(out), nil
}

func (e *Engine) waitDB(ctx context.Context, id string, t dbTool, limit time.Duration) error {
	end := time.Now().Add(limit)
	for {
		c, err := e.Docker.Inspect(ctx, id)
		if err != nil {
			return err
		}
		if c.State == "exited" || c.State == "dead" {
			return fmt.Errorf("the database stopped: %s", strings.Join(e.tail(id, 3), " | "))
		}
		if c.State == "running" {
			if _, _, code, err := e.Docker.Exec(ctx, id, t.ready(), nil); err == nil && code == 0 {
				return nil
			}
		}
		if time.Now().After(end) {
			return fmt.Errorf("the database is not responding after %s", limit)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// --- Page of a database ---

const maskToken = "DEPLOYMASKEDPASSWORD"

// connURL builds the connection address. Masked, it keeps its shape (••••••••).
func (d *Database) connURL(host string, port int, reveal bool) string {
	pw := d.Password
	if !reveal && pw != "" {
		pw = maskToken
	}
	u := url.URL{Scheme: dbEngine(d.Engine).scheme, Host: net.JoinHostPort(host, strconv.Itoa(port)), Path: "/" + d.Database}
	user := d.Username
	if d.Engine == "redis" {
		u.Path, user = "", "default" // some clients reject an empty name
	}
	if pw != "" {
		u.User = url.UserPassword(user, pw)
	} else if d.Username != "" {
		u.User = url.User(user)
	}
	if d.Engine == "mongodb" && d.Username != "" {
		u.RawQuery = "authSource=admin"
	}
	return strings.ReplaceAll(u.String(), maskToken, "••••••••")
}

type DatabaseInfo struct {
	Engine         string   `json:"engine"`
	Label          string   `json:"label"`
	Version        string   `json:"version"`
	ServerVersion  string   `json:"serverVersion"`
	Image          string   `json:"image"`
	Host           string   `json:"host"`
	Port           int      `json:"port"`
	Database       string   `json:"database"`
	Username       string   `json:"username"`
	Password       *string  `json:"password"` // null: masked
	URL            string   `json:"url"`
	ExternalURL    *string  `json:"externalUrl"` // database open to the internet
	Volume         string   `json:"volume"`
	SizeBytes      *int64   `json:"sizeBytes"`
	Connections    *int     `json:"connections"`
	MaxConnections *int     `json:"maxConnections"`
	NextVersion    string   `json:"nextVersion"`
	Upgrades       []string `json:"upgradeVersions"`
}

func (e *Engine) publicHost() string {
	if u, err := url.Parse(e.Opts.PublicURL); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	if ips := e.PublicIPs(); len(ips) > 0 {
		return ips[0]
	}
	return ""
}

// databaseService loads a service and checks it is a database; spec = live version.
func (e *Engine) databaseService(ctx context.Context, id string) (*Project, *ServiceRow, *compose.Service, *Database, error) {
	p, r, err := e.Service(ctx, id)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	s, vars := p.Specs[r.Name], p.Vars()
	if r.Deployed() {
		_, s = p.deployedFile(r)
		vars = varMap(r.env)
	}
	d := databaseWith(s, vars)
	if d == nil {
		return nil, nil, nil, nil, apierr.Conflict("not_a_database", "%s is not a database", r.Name)
	}
	return p, r, s, d, nil
}

func (e *Engine) runningContainer(ctx context.Context, r *ServiceRow) *dockerx.ContainerInfo {
	if r.DeploymentID == "" {
		return nil
	}
	for _, c := range serviceContainers(e.containers(ctx), r.ID, r.DeploymentID) {
		if c.State == "running" {
			return &c
		}
	}
	return nil
}

func (e *Engine) DatabaseInfo(ctx context.Context, id string, reveal bool) (*DatabaseInfo, error) {
	_, r, s, d, err := e.databaseService(ctx, id)
	if err != nil {
		return nil, err
	}
	v := &DatabaseInfo{Engine: d.Engine, Label: dbEngine(d.Engine).Label, Version: d.Version, Image: s.Image, Host: r.Name, Port: d.Port, Database: d.Database, Username: d.Username,
		URL: d.connURL(r.Name, d.Port, reveal), Volume: dataVolume(s), Upgrades: upgradesOf(d)}
	if reveal {
		v.Password = &d.Password
	}
	if len(v.Upgrades) > 0 {
		v.NextVersion = v.Upgrades[0]
	}
	for _, p := range s.Ports {
		if h := e.publicHost(); p.Container == d.Port && p.Host != 0 && h != "" && p.IP != "127.0.0.1" {
			u := d.connURL(h, p.Host, reveal)
			v.ExternalURL = &u
		}
	}
	if c := e.runningContainer(ctx, r); c != nil {
		sctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		if out, err := e.execOut(sctx, c.ID, dbTool{d.Engine}.stats()); err == nil {
			if f := strings.Fields(out); len(f) >= 4 {
				a, _ := strconv.Atoi(f[0])
				b, _ := strconv.Atoi(f[1])
				n, _ := strconv.ParseInt(strings.SplitN(f[2], ".", 2)[0], 10, 64)
				v.Connections, v.MaxConnections, v.SizeBytes, v.ServerVersion = &a, &b, &n, strings.SplitN(f[3], "-", 2)[0]
			}
		}
	}
	return v, nil
}

// upgradesOf: more recent versions, the next one first. MongoDB and MySQL do not
// skip versions.
func upgradesOf(d *Database) []string {
	eng := dbEngine(d.Engine)
	out := []string{}
	for i := len(eng.Versions) - 1; i >= 0; i-- {
		if v := eng.Versions[i]; d.Version != "" && versionLess(d.Version, v) && !strings.HasPrefix(d.Version+".", v+".") {
			out = append(out, v)
		}
	}
	if (d.Engine == "mongodb" || d.Engine == "mysql") && len(out) > 1 {
		out = out[:1]
	}
	return out
}

func versionLess(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(x) && i < len(y); i++ {
		m, _ := strconv.Atoi(x[i])
		n, _ := strconv.Atoi(y[i])
		if m != n {
			return m < n
		}
	}
	return false
}

// --- Version change ---

type UpgradePlan struct {
	Engine    string       `json:"engine"`
	From      string       `json:"from"`
	Versions  []string     `json:"versions"`
	SizeBytes int64        `json:"sizeBytes"`
	Required  int64        `json:"requiredBytes"`
	Free      int64        `json:"freeBytes"`
	Downtime  int          `json:"estimatedDowntimeSeconds"`
	Services  []ServiceRef `json:"services"` // stopped during the operation
	Backup    bool         `json:"backup"`   // a backup will be made first (existing routine)
	Blockers  []string     `json:"blockers"`
}

func (e *Engine) UpgradePlan(ctx context.Context, id string) (*UpgradePlan, error) {
	p, r, s, d, err := e.databaseService(ctx, id)
	if err != nil {
		return nil, err
	}
	u := &UpgradePlan{Engine: d.Engine, From: d.Version, Versions: upgradesOf(d), Services: []ServiceRef{}, Blockers: []string{}, Free: diskFree(e.Opts.DataDir)}
	c := e.runningContainer(ctx, r)
	if c == nil {
		u.Blockers = append(u.Blockers, "the database must be online")
	} else if out, err := e.execOut(ctx, c.ID, dbTool{d.Engine}.stats()); err == nil && len(strings.Fields(out)) > 2 {
		n, _ := strconv.ParseInt(strings.Fields(out)[2], 10, 64)
		u.SizeBytes = n
	}
	u.Required = u.SizeBytes*3/2 + 512<<20
	speed := int64(80 << 20)
	if d.Engine == "postgres" {
		speed = 12 << 20 // SQL export and import
	}
	u.Downtime = 30 + int(u.SizeBytes/speed)
	if len(u.Versions) == 0 {
		u.Blockers = append(u.Blockers, "no newer version")
	}
	if !r.Removed && p.changed(r) {
		u.Blockers = append(u.Blockers, "changes are waiting to be deployed")
	}
	if dataVolume(s) == "" {
		u.Blockers = append(u.Blockers, "the data is not in a volume")
	}
	if u.Free > 0 && u.Free < u.Required {
		u.Blockers = append(u.Blockers, "not enough disk space")
	}
	for _, n := range p.dependents(r.Name) {
		if x := p.Row(n); x != nil && x.DeploymentID != "" {
			u.Services = append(u.Services, ServiceRef{x.ID, n})
		}
	}
	plans, err := e.plans(ctx, `WHERE service_id = ? AND kind = 'database'`, id)
	u.Backup = len(plans) > 0
	return u, err
}

var volSuffix = regexp.MustCompile(`-\d+(\.\d+)?$`)

// Upgrade changes the major version: data is copied to a new volume,
// the old one is never modified.
func (e *Engine) Upgrade(ctx context.Context, id, version string) (*Job, error) {
	plan, err := e.UpgradePlan(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(plan.Blockers) > 0 {
		return nil, apierr.Conflict("upgrade_blocked", "version change not possible: %s", strings.Join(plan.Blockers, ", "))
	}
	if version == "" {
		version = plan.Versions[0]
	}
	if !slices.Contains(plan.Versions, version) {
		return nil, apierr.BadField("version", "possible versions: %s", strings.Join(plan.Versions, ", "))
	}
	p, r, spec, d, err := e.databaseService(ctx, id)
	if err != nil {
		return nil, err
	}
	steps := []Step{{ID: "backup", Label: "Back up"}, {ID: "stop", Label: "Stop linked services"}, {ID: "copy", Label: "Copy the data"},
		{ID: "verify", Label: "Check the data"}, {ID: "switch", Label: "Switch to version " + version}, {ID: "start", Label: "Restart linked services"}}
	all := []string{id}
	for _, s := range plan.Services {
		all = append(all, s.ID)
	}
	title := fmt.Sprintf("Move %s to %s %s", r.Name, dbEngine(d.Engine).Label, version)
	return e.StartJob(ctx, JobSpec{Type: "upgrade", Title: title, ProjectID: p.ID, ServiceIDs: all, Steps: steps, Locks: p.lockKeys(all...)}, func(ctx context.Context, j *JobRun) error {
		return e.runUpgrade(ctx, j, p, r, spec, d, plan, version)
	})
}

func (e *Engine) runUpgrade(ctx context.Context, j *JobRun, p *Project, r *ServiceRow, spec *compose.Service, d *Database, plan *UpgradePlan, version string) (err error) {
	tool, name := dbTool{d.Engine}, r.Name
	old := e.runningContainer(ctx, r)
	if old == nil {
		return fmt.Errorf("the database is no longer online")
	}
	if err := func() error {
		if !plan.Backup {
			j.Info(name, "No backup routine: the old volume will serve as a fallback copy")
			j.Step("backup", StSkipped)
			return nil
		}
		return j.Do(ctx, "backup", func() error {
			plans, err := e.plans(ctx, `WHERE service_id = ? AND kind = 'database'`, r.ID)
			if err != nil {
				return err
			}
			_, err = e.runBackup(ctx, j, plans[0], "upgrade")
			return err
		})
	}(); err != nil {
		return err
	}

	resume := func() error { return nil }
	temp, newVol, volCreated, switched := "", "", false, false
	// Only the block of this database matters: the rest of the project may change meanwhile.
	before, moved := p.File.Block(name), ""
	defer func() {
		bg, cancel := detached(10 * time.Minute)
		defer cancel()
		if temp != "" {
			_ = e.Docker.Remove(bg, temp)
		}
		if err != nil && !switched {
			j.Warn(name, "Going back to version %s", d.Version)
			if moved != "" {
				if _, e2 := e.editCompose(bg, p.ID, "Version of "+name+" restored", func(_ *Project, f *compose.File) error {
					if f.Block(name) != moved {
						return fmt.Errorf("the settings of %s changed again", name)
					}
					_, node, _ := compose.ParseBlock(before)
					f.SetService(name, node)
					f.RemoveTop("volumes", newVol)
					return nil
				}); e2 != nil {
					j.Error(name, "Compose not restored: %s", e2)
				}
			}
			if e2 := e.Docker.Start(bg, old.ID); e2 != nil {
				j.Error(name, "The database couldn't be restarted: %s", e2)
			}
			_ = e.waitDB(bg, old.ID, tool, 2*time.Minute)
			if volCreated {
				_ = e.Docker.RemoveVolume(bg, p.volumeName(p.File, newVol))
			}
		}
		_ = resume() // whatever happens, the services come back
	}()

	if err := j.Do(ctx, "stop", func() (err error) {
		ids := []string{}
		for _, s := range plan.Services {
			ids = append(ids, s.ID)
		}
		resume, err = e.pause(ctx, j, e.containersOf(ctx, p, ids))
		return err
	}); err != nil {
		return err
	}

	image := newImage(spec.Image, d.Engine, version)
	oldVol := dataVolume(spec)
	base := volSuffix.ReplaceAllString(oldVol, "")
	newVol = base + "-" + version
	for i := 2; p.File.Volume(newVol) != nil || e.Docker.VolumeExists(ctx, p.volumeName(p.File, newVol)); i++ {
		newVol = fmt.Sprintf("%s-%s-%d", base, version, i)
	}
	newDocker := p.volumeName(p.File, newVol)
	target := dataMount(spec).Target
	if d.Engine == "postgres" {
		target = dbDataDir(d.Engine, version)
	}
	var want string
	if err := j.Do(ctx, "copy", func() error {
		var err error
		if want, err = e.execOut(ctx, old.ID, tool.count()); err != nil {
			return fmt.Errorf("could not count: %w", err)
		}
		j.Info(name, "Downloading %s", image)
		if err := e.pull(ctx, image, name, nil); err != nil && e.Docker.Image(ctx, image) == nil {
			return err
		}
		if err := e.Docker.EnsureVolume(ctx, newDocker, "", nil, e.Docker.Labels("volume", dockerx.LabelProject, p.ID, dockerx.LabelVolume, newVol)); err != nil {
			return err
		}
		volCreated = true
		if d.Engine != "postgres" {
			j.Info(name, "Stopping the database and copying the volume")
			if d.Engine == "mongodb" { // the next version requires this setting
				_, _ = e.execOut(ctx, old.ID, sh(`mongosh --quiet --host 127.0.0.1 `+mongoAuth+` --eval 'const v = db.version().split(".").slice(0, 2).join("."); db.adminCommand({setFeatureCompatibilityVersion: v, confirm: true})'`))
			}
			if err := e.Docker.Stop(ctx, old.ID, time.Minute); err != nil {
				return err
			}
			if err := e.Docker.RunHelper(ctx, dockerx.HelperImage, []string{"sh", "-c", "cp -a /from/. /to/"}, []mount.Mount{
				{Type: mount.TypeVolume, Source: p.volumeName(p.File, oldVol), Target: "/from", ReadOnly: true}, {Type: mount.TypeVolume, Source: newDocker, Target: "/to"}}, nil, nil); err != nil {
				return err
			}
		}
		if temp, err = e.tempDB(ctx, p, r, spec, d.Engine, image, newDocker, target); err != nil {
			return err
		}
		if err := e.waitDB(ctx, temp, tool, 15*time.Minute); err != nil {
			return err
		}
		if d.Engine == "postgres" {
			j.Info(name, "Exporting then importing the data")
			return e.pipePostgres(ctx, j, name, old.ID, temp)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := j.Do(ctx, "verify", func() error {
		got, err := e.execOut(ctx, temp, tool.count())
		if err != nil {
			return err
		}
		j.Info(name, "Tables and rows: %s before, %s after", want, got)
		w, g := strings.Fields(want), strings.Fields(got)
		same := want == got
		if d.Engine == "redis" && len(w) > 1 && len(g) > 1 { // keys may expire between the two
			same = w[1] == "0" || g[1] != "0"
		}
		if !same {
			return fmt.Errorf("the copied data doesn't match (%s instead of %s)", got, want)
		}
		if d.Engine == "mongodb" {
			_, err = e.execOut(ctx, temp, sh(`mongosh --quiet --host 127.0.0.1 `+mongoAuth+` --eval 'db.adminCommand({setFeatureCompatibilityVersion: "`+version+`", confirm: true})'`))
		}
		if err == nil {
			err = e.Docker.Stop(ctx, temp, time.Minute)
		}
		if err == nil {
			err = e.Docker.Remove(ctx, temp)
			temp = ""
		}
		return err
	}); err != nil {
		return err
	}
	if err := j.Do(ctx, "switch", func() error {
		if d.Engine == "postgres" {
			if err := e.Docker.Stop(ctx, old.ID, time.Minute); err != nil {
				return err
			}
		}
		if _, err := e.editCompose(ctx, p.ID, name+" is moving to version "+version, func(cur *Project, f *compose.File) error {
			if f.Block(name) != before {
				return fmt.Errorf("the settings of %s were changed during the operation", name)
			}
			f.SetRaw(name, "image", image)
			f.AddTop("volumes", newVol, false)
			if err := f.MoveVolume(name, oldVol, newVol, target); err != nil {
				return err
			}
			moved = f.Block(name)
			return nil
		}); err != nil {
			return err
		}
		// The database stopped above must not be restarted by the deployment.
		if err := e.runDeploy(ctx, j, DeployRequest{ProjectID: p.ID, ServiceIDs: []string{r.ID}, Trigger: "upgrade"}, []*ServiceRow{r}, nil); err != nil {
			return err
		}
		switched = true
		return nil
	}); err != nil {
		return err
	}
	return j.Do(ctx, "start", func() error {
		err := resume()
		j.Info(name, "The old volume %s is kept: it can be deleted from the project's volumes", oldVol)
		j.SetResult(map[string]any{"version": version, "oldVolume": oldVol, "newVolume": newVol})
		e.Emit(ctx, Event{Type: "database.upgraded", Severity: "success", ProjectID: p.ID, ServiceID: r.ID, JobID: j.ID(), Message: name + " moved to version " + version},
			map[string]any{"from": d.Version, "to": version, "oldVolume": oldVol})
		return err
	})
}

// newImage keeps the variant of the image ("postgres:17-alpine" → "postgres:18-alpine").
func newImage(image, engine, version string) string {
	n, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return dbImage(engine, version)
	}
	tag := version
	if t, ok := n.(reference.Tagged); ok {
		if m := versionRe.FindStringSubmatchIndex(t.Tag()); m != nil {
			tag = t.Tag()[:m[2]] + version + t.Tag()[m[3]:]
		}
	}
	return reference.FamiliarName(n) + ":" + tag
}

// tempDB starts the new version aside, without a project network.
func (e *Engine) tempDB(ctx context.Context, p *Project, r *ServiceRow, spec *compose.Service, engine, image, volume, target string) (string, error) {
	env := containerEnv(spec, r.env)
	if engine == "mariadb" {
		env = append(env, "MARIADB_AUTO_UPGRADE=1")
	}
	cfg := &container.Config{Image: image, Env: env, Cmd: spec.Command, Entrypoint: spec.Entrypoint, Labels: e.Docker.Labels("helper")}
	name := containerName(p, r.Name, r.ID, 1) + "-upgrade"
	_ = e.Docker.Remove(ctx, name)
	id, err := e.Docker.Create(ctx, name, cfg, &container.HostConfig{Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: volume, Target: target}}, ShmSize: spec.ShmBytes}, nil)
	if err != nil {
		return "", err
	}
	return id, e.Docker.Start(ctx, id)
}

func (e *Engine) pipePostgres(ctx context.Context, j *JobRun, name, from, to string) error {
	pr, pw := io.Pipe()
	res := make(chan error, 1)
	go func() {
		err := e.Docker.ExecStream(ctx, from, sh(pgVars+`exec pg_dumpall --clean --if-exists -l template1 | sed -e '/^DROP DATABASE/d' -e '/^DROP ROLE/d'`), nil, pw)
		pw.CloseWithError(err)
		res <- err
	}()
	// The initial role and database already exist: these two errors are expected, the row
	// count settles it afterwards.
	var out strings.Builder
	err := e.Docker.ExecStream(ctx, to, sh(pgVars+`psql -q -d template1 2>&1 >/dev/null | grep -v 'already exists' | head -20; cat > /dev/null; exit 0`), pr, &out)
	pr.CloseWithError(err)
	if derr := <-res; derr != nil {
		return fmt.Errorf("export: %w", derr)
	}
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if l != "" {
			j.Warn(name, "%s", l)
		}
	}
	return err
}
