package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/sudoalex-zombie/corso/server/internal/store"
)

// ServiceKind maps a service to the resource kind it protects.
var ServiceKind = map[string]string{
	"exchange":   "user",
	"onedrive":   "user",
	"sharepoint": "site",
	"groups":     "group",
}

// ---------------------------------------------------------------------------
// test mode: guardrails while testing against a production tenant
// ---------------------------------------------------------------------------

type TestMode struct {
	Enabled bool `json:"enabled"`
	// Allowlist holds resource IDs that may be backed up.
	Allowlist []int64 `json:"allowlist"`
	// RestoreTargets holds resource IDs that restores may write into (M2).
	RestoreTargets []int64 `json:"restoreTargets"`
	// Blackout is "HH:MM-HH:MM" in server local time; no backups start inside it.
	Blackout string `json:"blackout"`
}

func LoadTestMode(ctx context.Context, s *store.Store) TestMode {
	var tm TestMode

	v, _ := s.Setting(ctx, "testmode")
	if v != "" {
		_ = json.Unmarshal([]byte(v), &tm)
	}

	return tm
}

func SaveTestMode(ctx context.Context, s *store.Store, tm TestMode) error {
	if tm.Blackout != "" {
		if _, _, err := parseWindow(tm.Blackout); err != nil {
			return err
		}
	}

	b, _ := json.Marshal(tm)

	return s.SetSetting(ctx, "testmode", string(b))
}

// CheckPolicy validates a policy against test mode before it is saved or run.
func CheckPolicy(ctx context.Context, s *store.Store, p store.Policy) error {
	tm := LoadTestMode(ctx, s)
	if !tm.Enabled {
		return nil
	}

	if p.Mode == "all" {
		return errors.New("test mode is on: policies covering all resources are not allowed; pick resources from the allowlist")
	}

	ids, err := PolicyResourceIDs(p)
	if err != nil {
		return err
	}

	allowed := map[int64]bool{}
	for _, id := range tm.Allowlist {
		allowed[id] = true
	}

	for _, id := range ids {
		if !allowed[id] {
			return fmt.Errorf("test mode is on: resource %d is not on the test allowlist", id)
		}
	}

	return nil
}

// CheckTestMode is the last check before a backup job runs.
func CheckTestMode(ctx context.Context, s *store.Store, p store.Policy, r *store.Resource) error {
	tm := LoadTestMode(ctx, s)
	if !tm.Enabled {
		return nil
	}

	for _, id := range tm.Allowlist {
		if id == r.ID {
			return nil
		}
	}

	return fmt.Errorf("test mode is on: %q is not on the test allowlist", r.Name)
}

func parseWindow(w string) (start, end int, err error) {
	a, b, ok := strings.Cut(strings.TrimSpace(w), "-")
	if !ok {
		return 0, 0, fmt.Errorf("blackout window %q must look like 22:00-06:00", w)
	}

	parse := func(s string) (int, error) {
		t, err := time.Parse("15:04", strings.TrimSpace(s))
		if err != nil {
			return 0, fmt.Errorf("blackout window time %q must be HH:MM", s)
		}

		return t.Hour()*60 + t.Minute(), nil
	}

	if start, err = parse(a); err != nil {
		return
	}

	end, err = parse(b)

	return
}

// InBlackout reports whether backups should wait because of the window.
func InBlackout(ctx context.Context, s *store.Store, now time.Time) bool {
	tm := LoadTestMode(ctx, s)
	if !tm.Enabled || tm.Blackout == "" {
		return false
	}

	start, end, err := parseWindow(tm.Blackout)
	if err != nil {
		return false
	}

	m := now.Hour()*60 + now.Minute()
	if start <= end {
		return m >= start && m < end
	}

	return m >= start || m < end // window crosses midnight
}

// ---------------------------------------------------------------------------
// policies
// ---------------------------------------------------------------------------

func PolicyResourceIDs(p store.Policy) ([]int64, error) {
	var ids []int64
	if strings.TrimSpace(p.ResourceIDs) == "" {
		return nil, nil
	}

	if err := json.Unmarshal([]byte(p.ResourceIDs), &ids); err != nil {
		return nil, fmt.Errorf("policy resource list is malformed: %w", err)
	}

	return ids, nil
}

// PolicyResources resolves the resources a policy covers.
func PolicyResources(ctx context.Context, s *store.Store, p store.Policy) ([]store.Resource, error) {
	repo, err := s.Repo(ctx, p.RepoID)
	if err != nil {
		return nil, fmt.Errorf("loading repo: %w", err)
	}

	kind := ServiceKind[p.Service]

	if p.Mode == "all" {
		all, err := s.Resources(ctx, repo.TenantID, kind, "")
		if err != nil {
			return nil, err
		}

		out := all[:0]

		for _, r := range all {
			if !r.Excluded && !r.Gone {
				out = append(out, r)
			}
		}

		return out, nil
	}

	ids, err := PolicyResourceIDs(p)
	if err != nil {
		return nil, err
	}

	var out []store.Resource

	for _, id := range ids {
		r, err := s.Resource(ctx, id)
		if err != nil {
			continue
		}

		if r.TenantID == repo.TenantID && !r.Excluded {
			out = append(out, r)
		}
	}

	return out, nil
}

// EnqueuePolicy fans a policy out into one backup job per resource.
// Resources that already have a queued or running job for this policy are
// skipped so a slow run is never stacked.
func (m *Manager) EnqueuePolicy(ctx context.Context, p store.Policy, trigger string, debug bool) ([]int64, error) {
	if err := CheckPolicy(ctx, m.Store, p); err != nil {
		return nil, err
	}

	repo, err := m.Store.Repo(ctx, p.RepoID)
	if err != nil {
		return nil, err
	}

	if repo.Archive {
		return nil, errors.New("this policy's repo is an archive (read-only)")
	}

	res, err := PolicyResources(ctx, m.Store, p)
	if err != nil {
		return nil, err
	}

	if len(res) == 0 {
		return nil, errors.New("this policy covers no resources yet: run discovery and pick resources")
	}

	active, err := m.Store.Jobs(ctx, store.JobFilter{State: "queued,running", PolicyID: p.ID, Limit: 10000})
	if err != nil {
		return nil, err
	}

	busy := map[int64]bool{}

	for _, j := range active {
		if j.ResourceID != nil {
			busy[*j.ResourceID] = true
		}
	}

	var ids []int64

	for _, r := range res {
		if busy[r.ID] {
			continue
		}

		pid, rid, tid, resID := p.ID, repo.ID, repo.TenantID, r.ID

		id, err := m.Enqueue(ctx, store.Job{
			Kind: KindBackup, PolicyID: &pid, RepoID: &rid, TenantID: &tid, ResourceID: &resID,
			Label:   p.Service + ": " + firstNonEmpty(r.Email, r.URL, r.Name) + " (" + p.Name + ")",
			Trigger: trigger, Debug: debug,
		}, "")
		if err != nil {
			return ids, err
		}

		ids = append(ids, id)
	}

	return ids, nil
}

// Itoa is a small helper for labels.
func Itoa(i int64) string { return strconv.FormatInt(i, 10) }
