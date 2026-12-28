package core

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/ids"
	"deploy-core/internal/s3"
	"deploy-core/internal/store"
)

type Destination struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Endpoint  string     `json:"endpoint"`
	Region    string     `json:"region"`
	Bucket    string     `json:"bucket"`
	Prefix    string     `json:"prefix"`
	AccessKey string     `json:"accessKey"`
	PathStyle bool       `json:"pathStyle"`
	Shared    bool       `json:"shared"`
	Status    string     `json:"status"` // unknown | ok | error
	Error     string     `json:"error,omitempty"`
	CheckedAt *time.Time `json:"checkedAt"`
	UsedBytes int64      `json:"usedBytes"` // backups of this server
	Backups   int        `json:"backups"`
	Plans     int        `json:"plans"`
	CreatedAt time.Time  `json:"createdAt"`
	UpdatedAt time.Time  `json:"updatedAt"`
	secret    string
}

const destCols = `d.id, d.name, d.endpoint, d.region, d.bucket, d.prefix, d.access_key, d.secret_key_enc, d.path_style, d.shared, d.status, d.error, d.checked_at, d.created_at, d.updated_at,
	(SELECT COALESCE(SUM(size_bytes), 0) FROM backup_runs r WHERE r.destination_id = d.id AND r.status = 'succeeded'),
	(SELECT COUNT(*) FROM backup_runs r WHERE r.destination_id = d.id AND r.status = 'succeeded'),
	(SELECT COUNT(*) FROM backup_plans p WHERE p.destination_id = d.id)`

func (e *Engine) scanDest(sc store.Scanner) (*Destination, error) {
	var d Destination
	var key []byte
	var chk sql.NullString
	var c, u string
	if err := sc.Scan(&d.ID, &d.Name, &d.Endpoint, &d.Region, &d.Bucket, &d.Prefix, &d.AccessKey, &key, &d.PathStyle, &d.Shared, &d.Status, &d.Error, &chk, &c, &u, &d.UsedBytes, &d.Backups, &d.Plans); err != nil {
		return nil, err
	}
	var err error
	d.secret, err = e.unseal(key)
	d.CheckedAt, d.CreatedAt, d.UpdatedAt = store.TimePtr(chk), store.Time(c), store.Time(u)
	return &d, err
}

func (e *Engine) Destinations(ctx context.Context) ([]*Destination, error) {
	return store.Query(ctx, e.St.DB, e.scanDest, `SELECT `+destCols+` FROM backup_destinations d ORDER BY d.shared, d.name COLLATE NOCASE`)
}

func (e *Engine) destination(ctx context.Context, id string) (*Destination, error) {
	d, err := store.Get(ctx, e.St.DB, e.scanDest, `SELECT `+destCols+` FROM backup_destinations d WHERE d.id = ?`, id)
	return d, nf(err, "destination")
}

func (d *Destination) client() *s3.S3 {
	return &s3.S3{Endpoint: d.Endpoint, Region: d.Region, Bucket: d.Bucket, AccessKey: d.AccessKey, SecretKey: d.secret, PathStyle: d.PathStyle}
}

type DestinationIn struct {
	ID        string  `json:"id"` // test of a saved destination
	Name      string  `json:"name"`
	Endpoint  string  `json:"endpoint"`
	Region    string  `json:"region"`
	Bucket    string  `json:"bucket"`
	Prefix    string  `json:"prefix"`
	AccessKey string  `json:"accessKey"`
	SecretKey *string `json:"secretKey"` // null: keep the stored one
	PathStyle bool    `json:"pathStyle"`
	Shared    bool    `json:"shared"`
}

var (
	bucketRe   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{1,62}$`)
	endpointRe = regexp.MustCompile(`^https?://[A-Za-z0-9.:\[\]-]+$`)
	keyRe      = regexp.MustCompile(`[^a-zA-Z0-9._-]+`) // forbidden in the name of an uploaded file
)

func (in *DestinationIn) check() (*Destination, error) {
	var bad []apierr.Field
	ep := strings.TrimRight(strings.TrimSpace(in.Endpoint), "/")
	if ep != "" && !strings.Contains(ep, "://") {
		ep = "https://" + ep
	}
	if !endpointRe.MatchString(ep) {
		bad = append(bad, apierr.Field{Field: "endpoint", Message: "invalid address (example: https://s3.example.com)"})
	}
	if !bucketRe.MatchString(in.Bucket) {
		bad = append(bad, apierr.Field{Field: "bucket", Message: "invalid bucket name"})
	}
	if in.AccessKey == "" {
		bad = append(bad, apierr.Field{Field: "accessKey", Message: "missing access key"})
	}
	if len(bad) > 0 {
		return nil, apierr.Invalid(bad...)
	}
	return &Destination{Name: strings.TrimSpace(in.Name), Endpoint: ep, Region: strings.TrimSpace(in.Region), Bucket: in.Bucket, Prefix: strings.Trim(in.Prefix, "/ "), AccessKey: in.AccessKey, PathStyle: in.PathStyle, Shared: in.Shared}, nil
}

func (e *Engine) PutDestination(ctx context.Context, id string, in DestinationIn) (*Destination, bool, error) {
	if !ids.Shared.MatchString(id) {
		return nil, false, apierr.BadField("id", "invalid ID")
	}
	d, err := in.check()
	if err != nil {
		return nil, false, err
	}
	old, err := store.Get(ctx, e.St.DB, e.scanDest, `SELECT `+destCols+` FROM backup_destinations d WHERE d.id = ?`, id)
	created := err == store.ErrNotFound
	if err != nil && !created {
		return nil, false, err
	}
	switch {
	case in.SecretKey != nil:
		d.secret = *in.SecretKey
	case !created && old.Endpoint == d.Endpoint: // never sent to an address other than its own
		d.secret = old.secret
	}
	if d.secret == "" {
		return nil, false, apierr.BadField("secretKey", "missing secret key")
	}
	if d.Name == "" {
		d.Name = d.Bucket
	}
	if !created && old.Backups > 0 && (old.Endpoint != d.Endpoint || old.Bucket != d.Bucket) {
		return nil, false, apierr.Conflict("in_use", "this destination contains backups: add a new destination instead of changing its address")
	}
	now := store.TS(store.Now())
	if err := e.St.Exec(ctx, `INSERT INTO backup_destinations (id, name, endpoint, region, bucket, prefix, access_key, secret_key_enc, path_style, shared, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET name = excluded.name, endpoint = excluded.endpoint, region = excluded.region, bucket = excluded.bucket, prefix = excluded.prefix, access_key = excluded.access_key,
		secret_key_enc = excluded.secret_key_enc, path_style = excluded.path_style, shared = excluded.shared, status = 'unknown', error = '', updated_at = excluded.updated_at`,
		id, d.Name, d.Endpoint, d.Region, d.Bucket, d.Prefix, d.AccessKey, e.seal(d.secret), d.PathStyle, d.Shared, now, now); err != nil {
		return nil, false, err
	}
	e.Emit(ctx, Event{Type: "backup.destination_saved", Message: "Destination " + d.Name + " saved"})
	go e.checkDestination(id)
	d, err = e.destination(ctx, id)
	return d, created, err
}

func (e *Engine) DeleteDestination(ctx context.Context, id string) error {
	d, err := e.destination(ctx, id)
	if err != nil {
		return err
	}
	if d.Plans > 0 {
		return apierr.Conflict("in_use", "destination used by %d routine(s)", d.Plans)
	}
	// Files stay in the bucket; Deploy only forgets their list.
	if err := e.St.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM backup_runs WHERE destination_id = ?`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM backup_destinations WHERE id = ?`, id)
		return err
	}); err != nil {
		return err
	}
	e.Emit(ctx, Event{Type: "backup.destination_deleted", Severity: "warning", Message: "Destination " + d.Name + " removed"})
	return nil
}

// probe writes, reads back, then deletes a small file.
func (d *Destination) probe(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c, key, body := d.client(), path.Join(d.Prefix, ".deploy-test-"+ids.Token(6)), "deploy"
	if err := c.PutBytes(ctx, key, []byte(body)); err != nil {
		return fmt.Errorf("can't write: %w", err)
	}
	r, err := c.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("could not read: %w", err)
	}
	b, err := io.ReadAll(io.LimitReader(r, 100))
	r.Close()
	if err != nil || string(b) != body {
		return fmt.Errorf("the file read back is different from the one sent")
	}
	if err := c.Delete(ctx, key); err != nil {
		return fmt.Errorf("could not delete: %w", err)
	}
	return nil
}

func (e *Engine) TestDestination(ctx context.Context, in DestinationIn) (*TestResult, error) {
	var d *Destination
	var err error
	if in.ID != "" {
		if d, err = e.destination(ctx, in.ID); err != nil && in.Endpoint == "" {
			return nil, err
		}
	}
	saved := d != nil && in.Endpoint == ""
	if !saved {
		x, err := in.check()
		if err != nil {
			return nil, err
		}
		if in.SecretKey != nil {
			x.secret = *in.SecretKey
		} else if d != nil && d.Endpoint == x.Endpoint {
			x.secret = d.secret
		}
		if d = x; d.secret == "" {
			return nil, apierr.BadField("secretKey", "missing secret key")
		}
	}
	t := time.Now()
	err = d.probe(ctx)
	res := &TestResult{OK: err == nil, Message: "write and read successful", LatencyMs: time.Since(t).Milliseconds()}
	if err != nil {
		res.Message = err.Error()
	}
	if saved {
		e.noteDestination(d.ID, err)
	}
	return res, nil
}

func (e *Engine) noteDestination(id string, err error) {
	st, msg := "ok", ""
	if err != nil {
		st, msg = "error", err.Error()
	}
	_ = e.St.Exec(context.Background(), `UPDATE backup_destinations SET status = ?, error = ?, checked_at = ? WHERE id = ?`, st, msg, store.TS(store.Now()), id)
}

func (e *Engine) checkDestination(id string) {
	ctx, cancel := detached(time.Minute)
	defer cancel()
	if d, err := e.destination(ctx, id); err == nil {
		err = d.probe(ctx)
		if err != nil && d.Status == "ok" {
			e.Emit(ctx, Event{Type: "backup.destination_error", Severity: "error", Message: "The destination " + d.Name + " is no longer responding"}, map[string]any{"destinationId": id, "error": err.Error()})
		}
		e.noteDestination(id, err)
	}
}
