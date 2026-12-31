package core

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/store"
)

// Release = file published at --update-url.
type Release struct {
	Version     string               `json:"version"`
	Notes       string               `json:"notes"`
	PublishedAt *time.Time           `json:"publishedAt"`
	Assets      map[string]AssetFile `json:"assets"`   // "linux-amd64"
	Contract    string               `json:"contract"` // version of the API contract
}

type AssetFile struct {
	URL       string `json:"url"`
	SHA256    string `json:"sha256"`
	Signature string `json:"signature"` // ed25519 (hex) of "version\nsha256"
}

type UpdateInfo struct {
	Current     string     `json:"current"`
	Latest      string     `json:"latest"`
	Contract    string     `json:"contract"` // API contract of the latest version
	Available   bool       `json:"available"`
	Notes       string     `json:"notes"`
	PublishedAt *time.Time `json:"publishedAt"`
	CheckedAt   *time.Time `json:"checkedAt"`
	Error       string     `json:"error,omitempty"` // last check failed
	Installable bool       `json:"installable"`
	Reason      string     `json:"reason,omitempty"` // why the installation is impossible
	// The only obstacle is the interface asking: installable as soon as it is updated.
	NeedsInterface bool   `json:"needsInterface"`
	JobID          string `json:"jobId,omitempty"`
}

type updateCheck struct {
	At      time.Time `json:"at"`
	Error   string    `json:"error"`
	Release *Release  `json:"release"`
}

func newerVersion(cur, next string) bool {
	c, n := strings.TrimPrefix(cur, "v"), strings.TrimPrefix(next, "v")
	cc, _, pre := strings.Cut(c, "-") // 0.5.0-rc1 < 0.5.0
	if n == "" || n == c {
		return false
	}
	nn, _, npre := strings.Cut(n, "-")
	if cc == nn {
		return pre && !npre
	}
	return versionLess(cc, nn)
}

// lateRelease: GitHub may still answer the previous version for a few minutes after a release, the one already
// seen is kept. After an hour the answer is right: that version was withdrawn.
func lateRelease(known, next *Release) bool {
	return known != nil && known.PublishedAt != nil && time.Since(*known.PublishedAt) < time.Hour && newerVersion(next.Version, known.Version)
}

// CheckUpdates returns the published version; refresh queries the version server.
func (e *Engine) CheckUpdates(ctx context.Context, refresh bool) (*UpdateInfo, error) {
	c := settingJSON[updateCheck](ctx, e, "update.check")
	if refresh && e.Opts.UpdateURL != "" {
		n := &updateCheck{At: store.Now()}
		rel, err := e.fetchRelease(ctx)
		if err != nil {
			n.Error = err.Error()
			if c != nil {
				n.Release = c.Release
			}
		} else {
			if c != nil && lateRelease(c.Release, rel) {
				rel = c.Release
			}
			n.Release = rel
			if newerVersion(e.Opts.Version, rel.Version) && (c == nil || c.Release == nil || c.Release.Version != rel.Version) {
				e.Emit(ctx, Event{Type: "update.available", Message: "Deploy " + rel.Version + " is available"}, map[string]any{"version": rel.Version})
			}
		}
		_ = e.St.SetSetting(ctx, "update.check", store.JSON(n))
		c = n
	}
	u := &UpdateInfo{Current: e.Opts.Version}
	if c != nil {
		u.CheckedAt, u.Error = &c.At, c.Error
		if r := c.Release; r != nil {
			u.Latest, u.Contract, u.Notes, u.PublishedAt, u.Available = r.Version, r.Contract, r.Notes, r.PublishedAt, newerVersion(e.Opts.Version, r.Version)
		}
	}
	u.Reason = e.updateBlocker(ctx, c)
	if u.Available && u.Reason == "" {
		u.Reason = e.releaseBlocker(ctx, c.Release)
		u.NeedsInterface = u.Reason != ""
	}
	u.Installable = u.Available && u.Reason == ""
	u.JobID = e.activeJob("update")
	return u, nil
}

func (e *Engine) updateBlocker(ctx context.Context, c *updateCheck) string {
	if e.Opts.Restart == nil {
		return "automatic restart is not possible"
	}
	exe, err := executable()
	if err != nil {
		return err.Error()
	}
	f, err := os.CreateTemp(filepath.Dir(exe), ".deploy-write-")
	if err != nil {
		return "Deploy isn't allowed to write to " + filepath.Dir(exe)
	}
	f.Close()
	_ = os.Remove(f.Name())
	if c != nil && c.Release != nil {
		if _, ok := c.Release.Assets[runtime.GOOS+"-"+runtime.GOARCH]; !ok {
			return "this version doesn't exist for " + runtime.GOOS + "-" + runtime.GOARCH
		}
	}
	return ""
}

func executable() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

// checkUpdateURL: a binary that will replace Deploy never travels in clear text over the network.
func checkUpdateURL(u *url.URL) error {
	if ip := net.ParseIP(u.Hostname()); u.Scheme == "https" || u.Scheme == "http" && (u.Hostname() == "localhost" || ip.IsLoopback()) {
		return nil
	}
	return fmt.Errorf("updates must be published over https")
}

var updateHTTP = &http.Client{CheckRedirect: func(r *http.Request, via []*http.Request) error {
	if len(via) > 5 {
		return errors.New("too many redirects")
	}
	return checkUpdateURL(r.URL)
}}

func (e *Engine) fetchRelease(ctx context.Context) (*Release, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", e.Opts.UpdateURL, nil)
	if err != nil {
		return nil, err
	}
	if err := checkUpdateURL(req.URL); err != nil {
		return nil, err
	}
	resp, err := updateHTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("version server unreachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("the version server responds %d", resp.StatusCode)
	}
	var r Release
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&r); err != nil || r.Version == "" {
		return nil, fmt.Errorf("unreadable response from the version server")
	}
	return &r, nil
}

// updateMarker survives the restart: it allows going back to the previous version unattended.
type updateMarker struct {
	From, To, JobID string
	Boots           int
}

func markerPath(dir string) string { return filepath.Join(dir, "update.json") }
func prevBinary(dir string) string { return filepath.Join(dir, "deploy-core.previous") }
func dbBeforeUp(dir string) string { return filepath.Join(dir, "deploy.db.before-update") }
func readMarker(dir string) *updateMarker {
	b, err := os.ReadFile(markerPath(dir))
	if err != nil {
		return nil
	}
	m := fromJSON[updateMarker](string(b))
	return &m
}

func (e *Engine) InstallUpdate(ctx context.Context, version string) (*Job, error) {
	u, err := e.CheckUpdates(ctx, true)
	if err != nil {
		return nil, err
	}
	if u.Error != "" {
		return nil, apierr.New(502, "update_error", "%s", u.Error)
	}
	if version != "" && strings.TrimPrefix(version, "v") != strings.TrimPrefix(u.Latest, "v") {
		return nil, apierr.BadField("version", "only version %s can be installed", u.Latest)
	}
	if !u.Available {
		return nil, apierr.Conflict("up_to_date", "Deploy is already up to date")
	}
	if !u.Installable {
		return nil, apierr.Conflict("not_installable", "%s", u.Reason)
	}
	if l := e.activeJobs(); len(l) > 0 {
		return nil, busyError(l[0].Title, l[0].ID)
	}
	rel := settingJSON[updateCheck](ctx, e, "update.check").Release
	asset := rel.Assets[runtime.GOOS+"-"+runtime.GOARCH]
	steps := []Step{{ID: "download", Label: "Download"}, {ID: "check", Label: "Check"}, {ID: "backup", Label: "Copy the configuration"}, {ID: "install", Label: "Install"}, {ID: "restart", Label: "Restart and check"}}
	return e.StartJob(ctx, JobSpec{Type: "update", Title: "Update Deploy to " + rel.Version, Steps: steps, Locks: []string{"update"}}, func(ctx context.Context, j *JobRun) error {
		dir, err := e.tmpDir("update-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		exe, err := executable()
		if err != nil {
			return err
		}
		// Next to the current binary: the final replacement is a simple rename.
		bin := filepath.Join(filepath.Dir(exe), ".deploy-core.new")
		defer os.Remove(bin)
		if err := j.Do(ctx, "download", func() error { return download(ctx, e.Opts.UpdateURL, asset.URL, bin) }); err != nil {
			return err
		}
		if err := j.Do(ctx, "check", func() error {
			if err := verifyAsset(bin, rel.Version, asset, e.Opts.UpdateKey); err != nil {
				return err
			}
			if err := os.Chmod(bin, 0o755); err != nil {
				return err
			}
			out, err := exec.CommandContext(ctx, bin, "version").Output()
			if err != nil || !strings.Contains(string(out), strings.TrimPrefix(rel.Version, "v")) {
				return fmt.Errorf("the new version doesn't start on this server")
			}
			return nil
		}); err != nil {
			return err
		}
		if err := j.Do(ctx, "backup", func() error {
			_ = os.Remove(dbBeforeUp(e.Opts.DataDir))
			if _, err := e.St.DB.ExecContext(ctx, `VACUUM INTO ?`, dbBeforeUp(e.Opts.DataDir)); err != nil {
				return err
			}
			_ = os.Chmod(dbBeforeUp(e.Opts.DataDir), 0o600)
			return copyFile(exe, prevBinary(e.Opts.DataDir), 0o755)
		}); err != nil {
			return err
		}
		if err := j.Do(ctx, "install", func() error {
			if err := os.WriteFile(markerPath(e.Opts.DataDir), []byte(store.JSON(updateMarker{From: e.Opts.Version, To: rel.Version, JobID: j.ID()})), 0o600); err != nil {
				return err
			}
			if err := os.Rename(bin, exe); err != nil {
				_ = os.Remove(markerPath(e.Opts.DataDir))
				return err
			}
			return nil
		}); err != nil {
			return err
		}
		j.Step("restart", StRunning)
		j.Info("", "Restarting Deploy: services stay online")
		e.Opts.Restart()
		<-ctx.Done() // the rest happens in the new version (FinishUpdate)
		return errHandover
	})
}

var errHandover = fmt.Errorf("continued in the new version")

func download(ctx context.Context, base, ref, dst string) error {
	b, err := url.Parse(base)
	if err != nil {
		return err
	}
	u, err := b.Parse(ref) // full address or relative to the version file
	if err != nil {
		return err
	}
	if err := checkUpdateURL(u); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return err
	}
	resp, err := updateHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("can't download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("can't download (%d)", resp.StatusCode)
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, io.LimitReader(resp.Body, 500<<20))
	if e2 := f.Close(); err == nil {
		err = e2
	}
	return err
}

func verifyAsset(file, version string, a AssetFile, key string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(sum, a.SHA256) {
		return fmt.Errorf("corrupted file: checksum mismatch")
	}
	if key == "" {
		return nil
	}
	k, err1 := hex.DecodeString(key)
	sig, err2 := hex.DecodeString(a.Signature)
	if err1 != nil || err2 != nil || len(k) != ed25519.PublicKeySize || !ed25519.Verify(k, []byte(version+"\n"+sum), sig) {
		return fmt.Errorf("invalid version signature")
	}
	return nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil { // whatever the umask
		return err
	}
	return os.Rename(tmp, dst)
}

// GuardUpdate runs before anything else at startup. If the new version did not manage to
// run (2 starts without confirmation), the old one is put back. true: restart.
func GuardUpdate(dataDir, version string) (bool, error) {
	m := readMarker(dataDir)
	if m == nil || strings.TrimPrefix(m.To, "v") != strings.TrimPrefix(version, "v") {
		return false, nil
	}
	m.Boots++
	if m.Boots <= 2 {
		return false, os.WriteFile(markerPath(dataDir), []byte(store.JSON(m)), 0o600)
	}
	return true, RevertUpdate(dataDir)
}

// RevertUpdate restores the binary and the database from before the update.
func RevertUpdate(dataDir string) error {
	exe, err := executable()
	if err != nil {
		return err
	}
	if err := copyFile(prevBinary(dataDir), exe, 0o755); err != nil {
		return err
	}
	db := filepath.Join(dataDir, "deploy.db")
	if err := copyFile(dbBeforeUp(dataDir), db, 0o600); err != nil {
		return err
	}
	_ = os.Remove(db + "-wal")
	_ = os.Remove(db + "-shm")
	return nil
}

// FinishUpdate concludes the update job after the restart. healthy: checks that the API
// and Docker respond. Returns true if a restart on the old version is needed.
func (e *Engine) FinishUpdate(healthy func() error) bool {
	m := readMarker(e.Opts.DataDir)
	if m == nil {
		return false
	}
	end := func(err error) {
		_ = os.Remove(markerPath(e.Opts.DataDir))
		st, msg := StSucceeded, ""
		if err != nil {
			st, msg = StFailed, err.Error()
		}
		ctx := context.Background()
		if x, e2 := e.Job(ctx, m.JobID); e2 == nil {
			t := store.Now()
			for i := range x.Steps {
				if s := &x.Steps[i]; s.FinishedAt == nil {
					s.Status, s.Error, s.FinishedAt = st, msg, &t
				}
			}
			_ = e.St.Exec(ctx, `UPDATE jobs SET status = ?, error = ?, steps_json = ?, finished_at = ? WHERE id = ?`, st, msg, store.JSON(x.Steps), store.TS(t), m.JobID)
			ctx = WithActor(ctx, x.Actor)
		}
		if err != nil {
			e.Emit(ctx, Event{Type: "update.failed", Severity: "error", JobID: m.JobID, Message: "Update to " + m.To + " failed: back to " + m.From}, map[string]any{"error": msg})
			return
		}
		e.Emit(ctx, Event{Type: "update.succeeded", Severity: "success", JobID: m.JobID, Message: "Deploy moved to version " + m.To}, map[string]any{"from": m.From, "to": m.To})
	}
	if strings.TrimPrefix(m.To, "v") != strings.TrimPrefix(e.Opts.Version, "v") {
		end(fmt.Errorf("version %s didn't start correctly, back to version %s", m.To, e.Opts.Version))
		return false
	}
	var err error
	for range 30 {
		if err = healthy(); err == nil {
			end(nil)
			return false
		}
		select {
		case <-e.ctx.Done():
			return false
		case <-time.After(2 * time.Second):
		}
	}
	e.Log.Error("update check failed, reverting", "err", err)
	return true
}
