//go:build integration

package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

var s3dest = M{"name": "Storage", "endpoint": "http://127.0.0.1:9000", "region": "us-east-1", "bucket": "backups", "accessKey": "testkey", "secretKey": "testsecret", "pathStyle": true}

func destination(t testing.TB, id string) string {
	for _, x := range list(do(t, 200, "GET", "/backups/plans", nil), "items") { // left over from a previous run
		if str(x, "destinationId") == id {
			do(t, 204, "DELETE", "/backups/plans/"+str(x, "id"), nil)
		}
	}
	if res, err := http.DefaultClient.Do(request(t, "DELETE", "/backups/destinations/"+id, nil)); err == nil {
		res.Body.Close()
	}
	sh(t, "docker exec s3 rm -rf /data/backups/"+id)
	d := M{"prefix": id}
	for k, v := range s3dest {
		d[k] = v
	}
	do(t, 201, "PUT", "/backups/destinations/"+id, d)
	return id
}

func createDB(t testing.TB, p, name, engine, version string, extra M) string {
	t.Helper()
	b := M{"name": name, "source": M{"type": "database", "engine": engine, "version": version, "password": "p$ss w0rd'\"#"}}
	for k, v := range extra {
		b[k] = v
	}
	c := do(t, 201, "POST", "/projects/"+p+"/services", M{"services": L{b}, "deploy": true})
	wait(t, at(c, "job"), "succeeded")
	return str(c, "services", 0, "id")
}

func TestPostgres(t *testing.T) {
	t.Parallel()
	pg := find(list(do(t, 200, "GET", "/databases/engines", nil), "items"), "engine", "postgres")
	eq(t, "latest PostgreSQL version offered", list(pg, "versions")[0], "18")
	dst := destination(t, "pg")
	p := project(t, "Data", "")
	id := createDB(t, p, "db", "postgres", "16", M{"backup": M{"destinationId": dst, "frequency": "daily", "time": "03:00"}})
	sql := func(q string) string {
		t.Helper()
		return inside(t, id, `psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Atqc "`+q+`"`)
	}
	sql("create table clients(id int, name text); insert into clients select g, 'client '||g from generate_series(1,1000) g")
	i := do(t, 200, "GET", "/services/"+id+"/database", nil)
	eq(t, "masked password", at(i, "password"), nil)
	i = do(t, 200, "GET", "/services/"+id+"/database?reveal=true", nil)
	eq(t, "password", str(i, "password"), "p$ss w0rd'\"#")
	eq(t, "next version", str(i, "nextVersion"), "17")
	// the full address works from another container of the project
	c := do(t, 201, "POST", "/projects/"+p+"/services", M{"services": L{M{"name": "app", "source": M{"type": "image", "image": "postgres:16-alpine"}, "command": "sleep 3600", "dependsOn": L{"db"}, "environment": L{M{"key": "DATABASE_URL", "value": str(i, "url")}}}}, "deploy": true})
	wait(t, at(c, "job"), "succeeded")
	app := str(c, "services", 0, "id")
	eq(t, "DATABASE_URL", inside(t, app, `psql "$DATABASE_URL" -Atc "select count(*) from clients"`), "1000")

	plan := at(do(t, 200, "GET", "/backups/plans?service="+id, nil), "items", 0)
	run := do(t, 202, "POST", "/backups/runs", M{"serviceId": id})
	wait(t, run, "succeeded")
	r := at(do(t, 200, "GET", "/backups/runs?service="+id, nil), "items", 0)
	eq(t, "backup", str(r, "status"), "succeeded")
	eq(t, "encrypted", at(r, "encrypted"), true)

	// download and offline decryption
	if raw := do(t, 200, "GET", "/backups/runs/"+str(r, "id")+"/download", nil).([]byte); !strings.HasPrefix(string(raw), "PGDMP") {
		t.Errorf("downloaded archive: %.20q", raw)
	}
	key := str(do(t, 200, "GET", "/backups/key", nil), "passphrase")
	eq(t, "decrypted without the API", sh(t, "docker exec s3 sh -c 'cat $(find /data/backups/pg -type f | head -1)' | DEPLOY_BACKUP_PASSPHRASE='"+key+"' deploy-core decrypt-backup | head -c 5"), "PGDMP")

	sql("delete from clients where id > 10; create table intruder(x int)")
	wait(t, do(t, 202, "POST", "/backups/runs/"+str(r, "id")+"/restore", M{}), "succeeded")
	eq(t, "restored", sql("select count(*) from clients"), "1000")
	eq(t, "added table removed", sql("select count(*) from pg_tables where tablename = 'intruder'"), "0")
	rs := list(do(t, 200, "GET", "/backups/runs?service="+id, nil), "items")
	eq(t, "safety backup", str(rs, 0, "trigger"), "safety")
	eventually(t, "app started again", 20*time.Second, func() bool { return str(services(t, p)["app"], "state") == "running" })

	// version change
	up := do(t, 200, "GET", "/services/"+id+"/database/upgrade", nil)
	eq(t, "backup before", at(up, "backup"), true)
	do(t, 400, "POST", "/services/"+id+"/database/upgrade", M{"version": "12"})
	wait(t, do(t, 202, "POST", "/services/"+id+"/database/upgrade", M{"version": "17"}), "succeeded")
	eq(t, "data after the change", sql("select count(*) from clients"), "1000")
	eq(t, "version", sql("show server_version")[:2], "17")
	eq(t, "nothing to deploy", num(do(t, 200, "GET", "/projects/"+p, nil), "changes"), 0)
	eq(t, "application reconnected", inside(t, app, `psql "$DATABASE_URL" -Atc "select count(*) from clients"`), "1000")
	eq(t, "old volume kept", len(list(do(t, 200, "GET", "/projects/"+p+"/volumes", nil), "items")), 2)

	// routine
	pid := str(plan, "id")
	x := do(t, 200, "PATCH", "/backups/plans/"+pid, M{"frequency": "weekly", "weekday": 3, "retentionDays": 30})
	eq(t, "frequency", str(x, "frequency"), "weekly")
	do(t, 400, "PATCH", "/backups/plans/"+pid, M{"time": "25:00"})
	eq(t, "destination in use", str(do(t, 409, "DELETE", "/backups/destinations/"+dst, nil), "code"), "in_use")
	wait(t, do(t, 202, "DELETE", "/backups/plans/"+pid+"?runs=true", nil), "succeeded")
	eq(t, "files deleted", sh(t, "docker exec s3 sh -c 'find /data/backups/pg -type f 2>/dev/null | wc -l'"), "0")
	do(t, 204, "DELETE", "/backups/destinations/"+dst, nil)
}

func TestMariaDBAndRedis(t *testing.T) {
	t.Parallel()
	dst := destination(t, "others")
	p := project(t, "Mixed", "")
	m := createDB(t, p, "maria", "mariadb", "11.4", nil)
	r := createDB(t, p, "cache", "redis", "7", nil)
	sql := func(q string) string {
		t.Helper()
		return inside(t, m, `MYSQL_PWD="$MARIADB_PASSWORD" mariadb -u"$MARIADB_USER" "$MARIADB_DATABASE" -Ne "`+q+`"`)
	}
	sql("create table t(a int); insert into t values (1),(2),(3)")
	ri := do(t, 200, "GET", "/services/"+r+"/database?reveal=true", nil)
	rc := func(c string) string {
		t.Helper()
		return inside(t, r, "redis-cli --no-auth-warning -u '"+strings.ReplaceAll(strings.Replace(str(ri, "url"), "@cache:", "@127.0.0.1:", 1), "'", `'\''`)+"' "+c)
	}
	eq(t, "redis", rc("set key value"), "OK")
	do(t, 200, "GET", "/services/"+m+"/database?reveal=true", nil)
	src := do(t, 200, "GET", "/backups/sources", nil)
	eq(t, "without a backup", at(find(list(src, "items"), "serviceId", m), "backedUp"), false)
	key := str(find(list(src, "items"), "serviceId", m), "key")
	do(t, 200, "POST", "/backups/sources/ignore", M{"keys": L{key}})
	do(t, 200, "POST", "/backups/sources/ignore", M{"keys": L{key}, "ignored": false})
	pl := do(t, 201, "POST", "/backups/plans", M{"plans": L{
		M{"kind": "database", "serviceId": m, "destinationId": dst, "frequency": "daily"}, M{"kind": "database", "serviceId": r, "destinationId": dst, "frequency": "6h", "encrypt": false}}})
	wait(t, do(t, 202, "POST", "/backups/runs", M{"planIds": L{str(pl, "items", 0, "id"), str(pl, "items", 1, "id")}}), "succeeded")
	sql("drop table t")
	rc("del key")
	last := func(s string) string {
		return str(do(t, 200, "GET", "/backups/runs?service="+s+"&status=succeeded", nil), "items", 0, "id")
	}
	a := do(t, 202, "POST", "/backups/runs/"+last(m)+"/restore", M{"safetyBackup": false})
	b := do(t, 202, "POST", "/backups/runs/"+last(r)+"/restore", M{"safetyBackup": false})
	wait(t, a, "succeeded")
	wait(t, b, "succeeded")
	eq(t, "mariadb restored", sql("select sum(a) from t"), "6")
	eq(t, "redis restored", rc("get key"), "value")
	u1 := do(t, 202, "POST", "/services/"+m+"/database/upgrade", nil)
	u2 := do(t, 202, "POST", "/services/"+r+"/database/upgrade", M{"version": "8"})
	wait(t, u1, "succeeded")
	wait(t, u2, "succeeded")
	eq(t, "mariadb 11.8", sql("select concat(substring(version(),1,4), sum(a)) from t"), "11.86")
	eq(t, "redis 8", rc("get key"), "value")
}

func TestMongoAndMySQL(t *testing.T) {
	t.Parallel()
	dst := destination(t, "heavy")
	p := project(t, "Heavy", "")
	c := do(t, 201, "POST", "/projects/"+p+"/services", M{"deploy": true, "services": L{
		M{"name": "mongo", "source": M{"type": "database", "engine": "mongodb", "version": "7.0"}}, M{"name": "mysql", "source": M{"type": "database", "engine": "mysql", "version": "8.0"}}}})
	wait(t, at(c, "job"), "succeeded")
	g, m := str(c, "services", 0, "id"), str(c, "services", 1, "id")
	js := func(q string) string {
		t.Helper()
		return inside(t, g, `mongosh --quiet -u "$MONGO_INITDB_ROOT_USERNAME" -p "$MONGO_INITDB_ROOT_PASSWORD" --authenticationDatabase admin app --eval '`+q+`'`)
	}
	sql := func(q string) string {
		t.Helper()
		return inside(t, m, `MYSQL_PWD="$MYSQL_PASSWORD" mysql -u"$MYSQL_USER" "$MYSQL_DATABASE" -Ne "`+q+`"`)
	}
	js(`db.t.insertMany([{a:1},{a:2}])`)
	sql("create table t(a int); insert into t values (4),(5)")
	pl := do(t, 201, "POST", "/backups/plans", M{"plans": L{M{"kind": "database", "serviceId": g, "destinationId": dst, "frequency": "daily"}, M{"kind": "database", "serviceId": m, "destinationId": dst, "frequency": "daily"}}})
	_ = pl
	a, b := do(t, 202, "POST", "/backups/runs", M{"serviceId": g}), do(t, 202, "POST", "/backups/runs", M{"serviceId": m})
	wait(t, a, "succeeded")
	wait(t, b, "succeeded")
	js(`db.t.deleteMany({}); db.intruder.insertOne({x:1})`)
	sql("drop table t; create table intruder(x int)")
	last := func(s string) string {
		return str(do(t, 200, "GET", "/backups/runs?service="+s, nil), "items", 0, "id")
	}
	a, b = do(t, 202, "POST", "/backups/runs/"+last(g)+"/restore", M{"safetyBackup": false}), do(t, 202, "POST", "/backups/runs/"+last(m)+"/restore", M{"safetyBackup": false})
	wait(t, a, "succeeded")
	wait(t, b, "succeeded")
	eq(t, "mongo restored", js(`print(db.t.countDocuments())`), "2")
	eq(t, "mysql restored", sql("select sum(a) from t"), "9")
	a, b = do(t, 202, "POST", "/services/"+g+"/database/upgrade", M{"version": "8.0"}), do(t, 202, "POST", "/services/"+m+"/database/upgrade", M{"version": "8.4"})
	wait(t, a, "succeeded")
	wait(t, b, "succeeded")
	eq(t, "mongo 8", js(`print(db.version()[0], db.t.countDocuments())`), "8 2")
	eq(t, "mysql 8.4", sql("select concat(substring(version(),1,3), sum(a)) from t"), "8.49")
}

func TestVolumesAndConfig(t *testing.T) {
	t.Parallel()
	dst := destination(t, "vol")
	p := project(t, "Files", "services:\n  web:\n    image: nginx:alpine\n    volumes: [\"site:/usr/share/nginx/html\"]\nvolumes:\n  site:\n")
	wait(t, do(t, 202, "POST", "/projects/"+p+"/deploy", nil), "succeeded")
	id := str(services(t, p)["web"], "id")
	inside(t, id, "echo hello > /usr/share/nginx/html/a.txt")
	sh(t, "mkdir -p /srv/trial && echo content > /srv/trial/f.txt")
	later := time.Now().Add(30 * time.Minute).Format("15:04") // the routine must not start during the test
	pl := do(t, 201, "POST", "/backups/plans", M{"plans": L{
		M{"kind": "volume", "projectId": p, "volume": "site", "destinationId": dst, "frequency": "hourly", "time": later, "stopService": true},
		M{"kind": "folder", "path": "/srv/trial", "destinationId": dst, "frequency": "monthly", "monthDay": 31},
		M{"kind": "config", "scope": "all", "destinationId": dst, "frequency": "on_change"}}})
	do(t, 400, "POST", "/backups/plans", M{"plans": L{M{"kind": "volume", "projectId": p, "volume": "missing", "destinationId": dst, "frequency": "daily"}}})
	ids := L{}
	for i := range 3 {
		ids = append(ids, str(pl, "items", i, "id"))
	}
	wait(t, do(t, 202, "POST", "/backups/runs", M{"planIds": ids}), "succeeded")
	inside(t, id, "echo broken > /usr/share/nginx/html/a.txt; echo x > /usr/share/nginx/html/b.txt")
	sh(t, "echo broken > /srv/trial/f.txt")
	run := func(i int) string {
		return str(do(t, 200, "GET", "/backups/runs?plan="+ids[i].(string), nil), "items", 0, "id")
	}
	wait(t, do(t, 202, "POST", "/backups/runs/"+run(0)+"/restore", nil), "succeeded")
	eq(t, "volume restored", inside(t, id, "cat /usr/share/nginx/html/a.txt"), "hello")
	eq(t, "added file removed", inside(t, id, "ls /usr/share/nginx/html | grep -c b.txt || true"), "0")
	wait(t, do(t, 202, "POST", "/backups/runs/"+run(1)+"/restore", M{"safetyBackup": false}), "succeeded")
	eq(t, "folder restored", sh(t, "cat /srv/trial/f.txt"), "content")
	eq(t, "configuration", str(do(t, 409, "POST", "/backups/runs/"+run(2)+"/restore", nil), "code"), "offline_only")
	s := do(t, 200, "GET", "/backups/summary", nil)
	if num(s, "storedBytes") == 0 {
		t.Error("stored space at zero")
	}
	do(t, 200, "GET", "/backups/destinations", nil)
	ok := do(t, 200, "POST", "/backups/destinations/test", s3dest)
	eq(t, "test", at(ok, "ok"), true)
	eq(t, "saved test", at(do(t, 200, "POST", "/backups/destinations/test", M{"id": dst}), "ok"), true)
	bad := M{}
	for k, v := range s3dest {
		bad[k] = v
	}
	bad["secretKey"] = "wrong"
	eq(t, "wrong secret", at(do(t, 200, "POST", "/backups/destinations/test", bad), "ok"), false)
	for _, x := range ids[1:] {
		do(t, 204, "DELETE", fmt.Sprintf("/backups/plans/%v", x), nil)
	}
}
