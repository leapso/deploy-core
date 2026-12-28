package core

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/dockerx"
	"deploy-core/internal/store"
)

// --- Scan ---

var cleanupItems = []string{"images", "buildCache", "containers", "logs", "volumes"}

type AgeBucket struct {
	Days  int   `json:"olderThanDays"`
	Count int   `json:"count"`
	Bytes int64 `json:"bytes"`
}

type CleanupEntry struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Bytes       int64      `json:"bytes"`
	At          *time.Time `json:"at"` // creation, or last use
	ProjectID   string     `json:"projectId,omitempty"`
	ProjectName string     `json:"projectName,omitempty"`
	Origin      string     `json:"origin"` // deploy | external
}

type CleanupGroup struct {
	Item    string         `json:"item"`
	Count   int            `json:"count"`
	Bytes   int64          `json:"bytes"`
	Ages    []AgeBucket    `json:"ages"`
	Entries []CleanupEntry `json:"entries"`
}

type CleanupScan struct {
	ScannedAt time.Time      `json:"scannedAt"`
	Bytes     int64          `json:"bytes"` // reclaimable, excluding volumes
	Groups    []CleanupGroup `json:"groups"`
}

type CleanupSchedule struct {
	Enabled       bool       `json:"enabled"`
	Frequency     string     `json:"frequency"`
	Time          string     `json:"time"`
	Weekday       int        `json:"weekday"`
	MonthDay      int        `json:"monthDay"`
	Items         []string   `json:"items"`
	OlderThanDays int        `json:"olderThanDays"`
	NextRunAt     *time.Time `json:"nextRunAt"`
}

type CleanupLast struct {
	At         time.Time `json:"at"`
	FreedBytes int64     `json:"freedBytes"`
	Trigger    string    `json:"trigger"`
	JobID      string    `json:"jobId"`
}

type CleanupView struct {
	Scan     *CleanupScan    `json:"scan"` // null: never scanned
	Last     *CleanupLast    `json:"last"`
	Schedule CleanupSchedule `json:"schedule"`
	JobID    string          `json:"jobId,omitempty"` // scan or cleanup in progress
}

func settingJSON[T any](ctx context.Context, e *Engine, key string) *T {
	s := e.St.Setting(ctx, key, "")
	if s == "" {
		return nil
	}
	v := fromJSON[T](s)
	return &v
}

func (e *Engine) schedule(ctx context.Context) CleanupSchedule {
	if s := settingJSON[CleanupSchedule](ctx, e, "cleanup.schedule"); s != nil {
		if t := store.Time(e.St.Setting(ctx, "cleanup.next", "")); !t.IsZero() && s.Enabled {
			s.NextRunAt = &t
		}
		return *s
	}
	return CleanupSchedule{Frequency: "weekly", Time: "04:00", Weekday: 7, MonthDay: 1, Items: []string{"images", "buildCache", "containers"}, OlderThanDays: 7}
}

func (e *Engine) Cleanup(ctx context.Context) CleanupView {
	return CleanupView{Scan: settingJSON[CleanupScan](ctx, e, "cleanup.scan"), Last: settingJSON[CleanupLast](ctx, e, "cleanup.last"), Schedule: e.schedule(ctx),
		JobID: e.activeJob("cleanup", "cleanup_scan")}
}

func (e *Engine) StartScan(ctx context.Context) (*Job, error) {
	return e.StartJob(ctx, JobSpec{Type: "cleanup_scan", Title: "Scan disk space", Steps: []Step{{ID: "scan", Label: "Scan"}}, Locks: []string{"cleanup"}}, func(ctx context.Context, j *JobRun) error {
		return j.Do(ctx, "scan", func() error {
			s, err := e.scan(ctx)
			if err != nil {
				return err
			}
			j.Info("", "%s reclaimable", human(s.Bytes))
			return e.St.SetSetting(ctx, "cleanup.scan", store.JSON(s))
		})
	})
}

func (g *CleanupGroup) add(x CleanupEntry) {
	g.Count++
	g.Bytes += x.Bytes
	g.Entries = append(g.Entries, x)
}

func (e *Engine) scan(ctx context.Context) (*CleanupScan, error) {
	du, err := e.Docker.DiskUsage(ctx, 0)
	if err != nil {
		return nil, dockerError(err)
	}
	e.markDirty()
	containers := e.containers(ctx)
	projects, err := e.Projects(ctx)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	usedVol := map[string]bool{}
	for _, p := range projects {
		names[p.ID] = p.Name
		for _, v := range p.File.VolumeNames() {
			usedVol[p.volumeName(p.File, v)] = true
		}
	}
	usedImg := map[string]bool{}
	for _, c := range containers {
		usedImg[c.ImageID] = true
		for _, m := range c.Mounts {
			usedVol[m.Source] = true
		}
	}
	keep, err := e.keepImages(ctx)
	if err != nil {
		return nil, err
	}
	g := map[string]*CleanupGroup{}
	for _, it := range cleanupItems {
		g[it] = &CleanupGroup{Item: it, Ages: []AgeBucket{}, Entries: []CleanupEntry{}}
	}
	origin := func(l map[string]string) string {
		if e.Docker.Mine(l) {
			return "deploy"
		}
		return "external"
	}
	for _, i := range du.Images {
		if usedImg[i.ID] || i.Containers > 0 || keep[i.ID] {
			continue
		}
		at := time.Unix(i.Created, 0).UTC()
		name := short(strings.TrimPrefix(i.ID, "sha256:"), 12)
		if len(i.RepoTags) > 0 && i.RepoTags[0] != "<none>:<none>" {
			name = i.RepoTags[0]
		} else if len(i.RepoDigests) > 0 {
			name = strings.SplitN(i.RepoDigests[0], "@", 2)[0]
		}
		size := i.Size
		if i.SharedSize > 0 {
			size -= i.SharedSize
		}
		p := i.Labels[dockerx.LabelProject]
		g["images"].add(CleanupEntry{ID: i.ID, Name: name, Bytes: max(size, 0), At: &at, ProjectID: p, ProjectName: names[p], Origin: origin(i.Labels)})
	}
	for _, b := range du.BuildCache {
		if b.InUse || b.Shared {
			continue
		}
		at := b.CreatedAt.UTC()
		if b.LastUsedAt != nil {
			at = b.LastUsedAt.UTC()
		}
		g["buildCache"].add(CleanupEntry{ID: b.ID, Name: short(b.Description, 120), Bytes: b.Size, At: &at, Origin: "external"})
	}
	sizes := map[string]int64{}
	for _, c := range du.Containers {
		sizes[c.ID] = c.SizeRw
	}
	for _, c := range e.staleContainers(ctx, containers) {
		p := c.Labels[dockerx.LabelProject]
		at := c.Created
		if c.FinishedAt != nil {
			at = *c.FinishedAt
		}
		g["containers"].add(CleanupEntry{ID: c.ID, Name: c.Name, Bytes: sizes[c.ID], At: &at, ProjectID: p, ProjectName: names[p], Origin: "deploy"})
	}
	for _, v := range du.Volumes {
		if usedVol[v.Name] || v.UsageData != nil && v.UsageData.RefCount > 0 {
			continue
		}
		p := v.Labels[dockerx.LabelProject]
		x := CleanupEntry{ID: v.Name, Name: v.Name, ProjectID: p, ProjectName: names[p], Origin: origin(v.Labels)}
		if n := v.Labels[dockerx.LabelVolume]; n != "" {
			x.Name = n
		}
		if v.UsageData != nil && v.UsageData.Size > 0 {
			x.Bytes = v.UsageData.Size
		}
		if t, err := time.Parse(time.RFC3339, v.CreatedAt); err == nil {
			t = t.UTC()
			x.At = &t
		}
		g["volumes"].add(x)
	}
	logs := g["logs"]
	total, _ := e.Obs.logBytes(ctx, time.Now())
	logs.add(CleanupEntry{ID: "deploy", Name: "Logs kept by Deploy", Bytes: total, Origin: "deploy"})
	var raw int64
	for _, c := range containers {
		if st, err := os.Stat(c.LogPath); c.LogPath != "" && err == nil && e.Docker.Mine(c.Labels) {
			raw += st.Size()
		}
	}
	logs.add(CleanupEntry{ID: "docker", Name: "Docker logs", Bytes: raw, Origin: "deploy"})
	if n, ok := journalBytes(ctx); ok {
		logs.add(CleanupEntry{ID: "system", Name: "System logs", Bytes: n, Origin: "external"})
	}
	s := &CleanupScan{ScannedAt: store.Now(), Groups: []CleanupGroup{}}
	for _, it := range cleanupItems {
		x := g[it]
		for _, d := range []int{0, 1, 7, 30, 90} {
			cut, b := time.Now().AddDate(0, 0, -d), AgeBucket{Days: d}
			for _, en := range x.Entries {
				if d == 0 || en.At != nil && en.At.Before(cut) {
					b.Count++
					b.Bytes += en.Bytes
				}
			}
			if it == "logs" && d > 0 {
				_, b.Bytes = e.Obs.logBytes(ctx, cut)
				b.Count = 1
			}
			x.Ages = append(x.Ages, b)
		}
		slices.SortFunc(x.Entries, func(a, b CleanupEntry) int { return int(max(-1, min(1, b.Bytes-a.Bytes))) })
		if it == "buildCache" && len(x.Entries) > 50 {
			x.Entries = x.Entries[:50]
		}
		if it != "volumes" {
			s.Bytes += x.Bytes
		}
		s.Groups = append(s.Groups, *x)
	}
	return s, nil
}

// keepImages: kept versions, deployments in progress and images Deploy needs.
func (e *Engine) keepImages(ctx context.Context) (map[string]bool, error) {
	keep, err := e.keptImages(ctx)
	if err != nil {
		return nil, err
	}
	live, err := store.Query(ctx, e.St.DB, store.String, `SELECT image_id FROM deployments WHERE status IN ('queued','running') AND image_id != ''`)
	if err != nil {
		return nil, err
	}
	for _, id := range live {
		keep[id] = true
	}
	for _, ref := range []string{e.Caddy.Image(), dockerx.HelperImage} {
		if i := e.Docker.Image(ctx, ref); i != nil {
			keep[i.ID] = true
		}
	}
	return keep, nil
}

// staleContainers: stopped Deploy containers that are no longer needed. A service stopped
// on purpose keeps its own.
func (e *Engine) staleContainers(ctx context.Context, all []dockerx.ContainerInfo) []dockerx.ContainerInfo {
	_, cur := e.serviceNames(ctx)
	busy := map[string]bool{}
	for _, j := range e.activeJobs() {
		for _, s := range j.ServiceIDs {
			busy[s] = true
		}
	}
	out := []dockerx.ContainerInfo{}
	for _, c := range all {
		id := c.Labels[dockerx.LabelService]
		if e.Docker.Mine(c.Labels) && c.Labels[dockerx.LabelRole] == "service" && (c.State == "exited" || c.State == "created" || c.State == "dead") && !busy[id] && cur[id] != c.Labels[dockerx.LabelDeployment] {
			out = append(out, c)
		}
	}
	return out
}

var journalRe = regexp.MustCompile(`([\d.]+)([BKMGT])`)

func journalBytes(ctx context.Context) (int64, bool) {
	out, err := exec.CommandContext(ctx, "journalctl", "--disk-usage").Output()
	m := journalRe.FindStringSubmatch(string(out))
	if err != nil || m == nil {
		return 0, false
	}
	f, _ := strconv.ParseFloat(m[1], 64)
	for range strings.Index("BKMGT", m[2]) {
		f *= 1024
	}
	return int64(f), true
}

// --- Cleanup ---

type CleanupIn struct {
	Items         []string `json:"items"`      // images, buildCache, containers, logs: everything found by the scan
	Images        []string `json:"images"`     // ids: only these images
	Containers    []string `json:"containers"` // ids: only these containers
	Volumes       []string `json:"volumes"`    // ids of orphan volumes, one by one
	OlderThanDays int      `json:"olderThanDays"`
}

// chosen returns the ids named one by one for an item.
func (in CleanupIn) chosen(item string) []string {
	return map[string][]string{"images": in.Images, "containers": in.Containers, "volumes": in.Volumes}[item]
}

func checkItems(items []string) *apierr.Field {
	for _, i := range items {
		if i == "volumes" {
			return &apierr.Field{Field: "items", Message: "volumes contain data: they are deleted one by one (volumes)"}
		}
		if !slices.Contains(cleanupItems, i) {
			return &apierr.Field{Field: "items", Message: "unknown item: " + i}
		}
	}
	return nil
}

var itemLabels = map[string]string{"images": "Unused images", "buildCache": "Build cache", "containers": "Stopped containers", "logs": "Logs", "volumes": "Orphan volumes"}

func (e *Engine) StartCleanup(ctx context.Context, in CleanupIn, trigger string) (*Job, error) {
	if len(in.Items)+len(in.Images)+len(in.Containers)+len(in.Volumes) == 0 {
		return nil, apierr.BadField("items", "nothing to clean up")
	}
	if f := checkItems(in.Items); f != nil {
		return nil, apierr.Invalid(*f)
	}
	if in.OlderThanDays < 0 || in.OlderThanDays > 3650 {
		return nil, apierr.BadField("olderThanDays", "between 0 and 3650")
	}
	steps := []Step{}
	for _, i := range cleanupItems {
		if slices.Contains(in.Items, i) || len(in.chosen(i)) > 0 {
			steps = append(steps, Step{ID: i, Label: itemLabels[i]})
		}
	}
	return e.StartJob(ctx, JobSpec{Type: "cleanup", Title: "Clean up the server", Trigger: trigger, Steps: steps, Locks: []string{"cleanup"}}, func(ctx context.Context, j *JobRun) error {
		scan, err := e.scan(ctx)
		if err != nil {
			return err
		}
		orphans := scan.Groups[slices.IndexFunc(scan.Groups, func(g CleanupGroup) bool { return g.Item == "volumes" })].Entries
		for _, v := range in.Volumes { // before deleting anything
			if !slices.ContainsFunc(orphans, func(x CleanupEntry) bool { return x.ID == v }) {
				return fmt.Errorf("the volume %s is in use or doesn't exist", v)
			}
		}
		freed := map[string]int64{}
		var total int64
		var failed []string
		// Containers first: they hold on to their images.
		for _, i := range []string{"containers", "images", "buildCache", "logs", "volumes"} {
			if !slices.ContainsFunc(steps, func(s Step) bool { return s.ID == i }) {
				continue
			}
			err := j.Do(ctx, i, func() error {
				n, err := e.clean(ctx, j, i, in)
				freed[i] = n
				total += n
				j.Info(itemLabels[i], "%s freed", human(n))
				return err
			})
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				failed = append(failed, itemLabels[i]+": "+err.Error())
			}
		}
		j.SetResult(map[string]any{"freedBytes": total, "items": freed})
		_ = e.St.SetSetting(ctx, "cleanup.last", store.JSON(CleanupLast{store.Now(), total, trigger, j.ID()}))
		if s, err := e.scan(ctx); err == nil {
			_ = e.St.SetSetting(ctx, "cleanup.scan", store.JSON(s))
		}
		e.markDirty()
		e.Emit(ctx, Event{Type: "server.cleaned", JobID: j.ID(), Message: human(total) + " freed"}, map[string]any{"freedBytes": total, "items": freed})
		if len(failed) > 0 {
			return fmt.Errorf("%s", strings.Join(failed, " ; "))
		}
		return nil
	})
}

// privateCache: build cache that no image holds, what deleting it really frees.
func (e *Engine) privateCache(ctx context.Context) int64 {
	du, err := e.Docker.DiskUsage(ctx, 0)
	if err != nil {
		return 0
	}
	var n int64
	for _, b := range du.BuildCache {
		if !b.InUse && !b.Shared {
			n += b.Size
		}
	}
	return n
}

func (e *Engine) clean(ctx context.Context, j *JobRun, item string, in CleanupIn) (int64, error) {
	cut := time.Now().AddDate(0, 0, -in.OlderThanDays)
	var n int64
	switch item {
	case "containers", "images":
		s, err := e.scan(ctx)
		if err != nil {
			return 0, err
		}
		keep, err := e.keepImages(ctx)
		if err != nil {
			return 0, err
		}
		only, cache := in.chosen(item), e.privateCache(ctx)
		for _, g := range s.Groups {
			if g.Item != item {
				continue
			}
			for _, id := range only {
				if !slices.ContainsFunc(g.Entries, func(x CleanupEntry) bool { return x.ID == id }) {
					j.Info("", "%s kept: in use or already deleted", short(strings.TrimPrefix(id, "sha256:"), 12))
				}
			}
			for _, x := range g.Entries {
				if len(only) > 0 && !slices.Contains(only, x.ID) {
					continue
				}
				if in.OlderThanDays > 0 && x.At != nil && x.At.After(cut) || keep[x.ID] {
					continue
				}
				if item == "containers" {
					err = e.Docker.Remove(ctx, x.ID)
				} else { // force: an image can have several names; Docker refuses those in use
					err = e.Docker.RemoveImage(ctx, x.ID, true)
				}
				if err != nil {
					j.Warn("", "%s kept: %s", x.Name, err)
					continue
				}
				n += x.Bytes
				j.Info("", "%s deleted (%s)", x.Name, human(x.Bytes))
			}
		}
		if item == "images" { // layers still held by the build cache are not freed yet
			n = max(n-max(e.privateCache(ctx)-cache, 0), 0)
		}
	case "buildCache": // Docker's own total also counts the layers that images keep
		before := e.privateCache(ctx)
		if _, err := e.Docker.PruneBuildCache(ctx, time.Duration(in.OlderThanDays)*24*time.Hour); err != nil {
			return 0, err
		}
		return max(before-e.privateCache(ctx), 0), nil
	case "volumes":
		for _, v := range in.Volumes {
			i, err := e.Docker.DiskUsage(ctx, time.Minute)
			if err != nil {
				return n, err
			}
			if err := e.Docker.RemoveVolume(ctx, v); err != nil {
				return n, dockerError(err)
			}
			for _, x := range i.Volumes {
				if x.Name == v && x.UsageData != nil && x.UsageData.Size > 0 {
					n += x.UsageData.Size
				}
			}
			j.Info("", "Volume %s deleted", v)
		}
	case "logs":
		before := e.Obs.size(ctx)
		if _, err := e.Obs.deleteLogs(ctx, cut); err != nil {
			return 0, err
		}
		n = max(before-e.Obs.size(ctx), 0)
		if in.OlderThanDays == 0 { // Docker's files cannot be cut by date; Deploy already has a copy
			for _, c := range e.containers(ctx) {
				if c.LogPath == "" || !e.Docker.Mine(c.Labels) {
					continue
				}
				if st, err := os.Stat(c.LogPath); err == nil && os.Truncate(c.LogPath, 0) == nil {
					n += st.Size()
				}
			}
		}
		if b, ok := journalBytes(ctx); ok && os.Geteuid() == 0 {
			arg := fmt.Sprintf("--vacuum-time=%dd", max(in.OlderThanDays, 1))
			if exec.CommandContext(ctx, "journalctl", "--rotate", arg).Run() == nil {
				a, _ := journalBytes(ctx)
				n += max(b-a, 0)
			}
		}
	}
	return n, nil
}

// --- Automatic cleanup ---

func (e *Engine) SetCleanupSchedule(ctx context.Context, in CleanupSchedule) (*CleanupSchedule, error) {
	if in.Weekday == 0 {
		in.Weekday = 7
	}
	if in.MonthDay == 0 {
		in.MonthDay = 1
	}
	bad := checkSchedule(in.Frequency, in.Time, in.Weekday, in.MonthDay, "daily", "weekly", "monthly")
	if f := checkItems(in.Items); f != nil {
		bad = append(bad, *f)
	}
	if in.Enabled && len(in.Items) == 0 {
		bad = append(bad, apierr.Field{Field: "items", Message: "choose at least one item"})
	}
	if in.OlderThanDays < 0 || in.OlderThanDays > 3650 {
		bad = append(bad, apierr.Field{Field: "olderThanDays", Message: "between 0 and 3650"})
	}
	if len(bad) > 0 {
		return nil, apierr.Invalid(bad...)
	}
	if in.Items == nil {
		in.Items = []string{}
	}
	in.NextRunAt = nil
	if err := e.St.SetSetting(ctx, "cleanup.schedule", store.JSON(in)); err != nil {
		return nil, err
	}
	e.planCleanup(ctx)
	e.Emit(ctx, Event{Type: "server.cleanup_schedule", Message: "Automatic cleanup updated"})
	s := e.schedule(ctx)
	return &s, nil
}

func (e *Engine) planCleanup(ctx context.Context) {
	s := e.schedule(ctx)
	v := ""
	if s.Enabled {
		v = store.TS(nextTime(s.Frequency, s.Time, s.Weekday, s.MonthDay, time.Now().In(e.Location(ctx))))
	}
	_ = e.St.SetSetting(ctx, "cleanup.next", v)
}

func (e *Engine) scheduledCleanup(ctx context.Context) {
	s := e.schedule(ctx)
	if !s.Enabled || s.NextRunAt == nil || s.NextRunAt.After(time.Now()) {
		return
	}
	e.planCleanup(ctx)
	if _, err := e.StartCleanup(ctx, CleanupIn{Items: s.Items, OlderThanDays: s.OlderThanDays}, "schedule"); err != nil {
		e.Log.Warn("scheduled cleanup", "err", err)
	}
}
