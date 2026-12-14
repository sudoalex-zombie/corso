// Package sched runs policies on their cron schedules, plus housekeeping:
// weekly repo maintenance, daily discovery, log rotation and nightly config
// bundles.
package sched

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/sudoalex-zombie/corso/server/internal/jobs"
	"github.com/sudoalex-zombie/corso/server/internal/store"
)

var parser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// Validate checks a cron expression (5 fields or @daily-style).
func Validate(expr string) error {
	if expr == "" {
		return nil
	}

	_, err := parser.Parse(expr)

	return err
}

// Next returns the next run time for an expression, or zero.
func Next(expr string, from time.Time) time.Time {
	s, err := parser.Parse(expr)
	if err != nil {
		return time.Time{}
	}

	return s.Next(from)
}

type Scheduler struct {
	Store *store.Store
	Jobs  *jobs.Manager
	Log   *slog.Logger
	// Bundle is called for the nightly config bundle; may be nil.
	Bundle func(ctx context.Context) error

	mu   sync.Mutex
	cron *cron.Cron
}

// Defaults for housekeeping schedules (editable in Settings).
const (
	DefaultMaintenance = "0 3 * * 0" // Sunday 03:00
	DefaultDiscovery   = "30 5 * * *"
	DefaultBundle      = "15 2 * * *"
)

func (s *Scheduler) setting(ctx context.Context, key, def string) string {
	v, _ := s.Store.Setting(ctx, key)
	if v == "" {
		return def
	}

	return v
}

// Reload rebuilds every schedule from the database. Call after any policy or
// schedule setting changes.
func (s *Scheduler) Reload(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cron != nil {
		s.cron.Stop()
	}

	c := cron.New(cron.WithParser(parser), cron.WithLocation(time.Local))

	policies, err := s.Store.Policies(ctx)
	if err != nil {
		return err
	}

	for _, p := range policies {
		if !p.Enabled || p.Schedule == "" {
			continue
		}

		pid := p.ID
		if _, err := c.AddFunc(p.Schedule, func() { s.runPolicy(pid) }); err != nil {
			s.Log.Error("bad schedule", "policy", p.Name, "schedule", p.Schedule, "err", err)
		}
	}

	add := func(expr string, fn func()) {
		if expr == "off" {
			return
		}

		if _, err := c.AddFunc(expr, fn); err != nil {
			s.Log.Error("bad housekeeping schedule", "expr", expr, "err", err)
		}
	}

	add(s.setting(ctx, "schedule.maintenance", DefaultMaintenance), s.maintenance)
	add(s.setting(ctx, "schedule.discovery", DefaultDiscovery), s.discovery)
	add(s.setting(ctx, "schedule.bundle", DefaultBundle), s.bundle)
	add("@hourly", s.rotateLogs)
	add("@hourly", s.pruneExports)
	add("@hourly", func() { s.Store.PurgeSessions(context.Background()) })

	c.Start()
	s.cron = c

	return nil
}

// CatchUp runs once at startup: any policy whose last run is older than one
// schedule interval runs once now (never a burst of missed runs).
func (s *Scheduler) CatchUp(ctx context.Context) {
	if s.paused(ctx) {
		return
	}

	policies, err := s.Store.Policies(ctx)
	if err != nil {
		return
	}

	now := time.Now()

	for _, p := range policies {
		if !p.Enabled || p.Schedule == "" {
			continue
		}

		last, err := s.Store.LastFinished(ctx, p.ID, nil, "")
		if err != nil {
			continue // never ran: wait for the schedule
		}

		started, err := time.Parse(time.RFC3339, last.QueuedAt)
		if err != nil {
			continue
		}

		next := Next(p.Schedule, started)
		if !next.IsZero() && next.Before(now) && Next(p.Schedule, next).Before(now.Add(time.Minute)) {
			s.Log.Info("catching up missed run", "policy", p.Name)
			s.runPolicy(p.ID)
		}
	}
}

// paused is set after a config restore until an admin reviews and enables.
func (s *Scheduler) paused(ctx context.Context) bool {
	v, _ := s.Store.Setting(ctx, "paused")
	return v == "1"
}

func (s *Scheduler) runPolicy(id int64) {
	ctx := context.Background()
	if s.paused(ctx) {
		return
	}

	p, err := s.Store.Policy(ctx, id)
	if err != nil || !p.Enabled {
		return
	}

	ids, err := s.Jobs.EnqueuePolicy(ctx, p, "schedule", false)
	if err != nil {
		s.Log.Error("scheduled policy not started", "policy", p.Name, "err", err)
		return
	}

	s.Log.Info("scheduled policy queued", "policy", p.Name, "jobs", len(ids))
}

func (s *Scheduler) maintenance() {
	ctx := context.Background()
	if s.paused(ctx) {
		return
	}

	repos, err := s.Store.Repos(ctx)
	if err != nil {
		return
	}

	for _, r := range repos {
		if r.Archive || r.Status != "connected" {
			continue
		}

		rid, tid := r.ID, r.TenantID
		_, _ = s.Jobs.Enqueue(ctx, store.Job{
			Kind: jobs.KindMaintenance, RepoID: &rid, TenantID: &tid, Label: "maintenance: " + r.Name, Trigger: "schedule",
		}, "complete")
	}
}

func (s *Scheduler) discovery() {
	ctx := context.Background()
	if s.paused(ctx) {
		return
	}

	ts, err := s.Store.Tenants(ctx)
	if err != nil {
		return
	}

	for _, t := range ts {
		tid := t.ID
		_, _ = s.Jobs.Enqueue(ctx, store.Job{Kind: jobs.KindDiscovery, TenantID: &tid, Label: "discovery: " + t.Name, Trigger: "schedule"}, "")
	}
}

func (s *Scheduler) bundle() {
	if s.Bundle == nil || s.paused(context.Background()) {
		return
	}

	if err := s.Bundle(context.Background()); err != nil {
		s.Log.Error("nightly config bundle failed", "err", err)
	}
}

// pruneExports deletes export folders older than the retention setting.
func (s *Scheduler) pruneExports() {
	ctx := context.Background()

	days, _ := strconv.Atoi(s.setting(ctx, "exports.retention_days", "7"))
	if days < 1 {
		days = 7
	}

	dir := s.Jobs.Cfg.ExportsDir()
	cutoff := time.Now().AddDate(0, 0, -days)

	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if fi, err := e.Info(); err == nil && e.IsDir() && fi.ModTime().Before(cutoff) {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}

// rotateLogs deletes unpinned job logs older than the retention setting and
// compresses nothing (logs are small text; compression comes later).
func (s *Scheduler) rotateLogs() {
	ctx := context.Background()

	days, _ := strconv.Atoi(s.setting(ctx, "logs.retention_days", "30"))
	if days < 1 {
		days = 30
	}

	paths, err := s.Store.OldLogs(ctx, time.Now().AddDate(0, 0, -days))
	if err != nil {
		return
	}

	for _, p := range paths {
		_ = os.Remove(p)
		_ = os.Remove(p[:len(p)-len(filepath.Ext(p))] + ".engine.log")
		s.Store.ClearLogPath(ctx, p)
	}
}
