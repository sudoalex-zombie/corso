package api

import (
	"bufio"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/sudoalex-zombie/corso/server/internal/jobs"
	"github.com/sudoalex-zombie/corso/server/internal/store"
)

func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	pid, _ := strconv.ParseInt(q.Get("policy"), 10, 64)
	rid, _ := strconv.ParseInt(q.Get("repo"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))

	js, err := s.Store.Jobs(r.Context(), store.JobFilter{State: q.Get("state"), PolicyID: pid, RepoID: rid, Kind: q.Get("kind"), Limit: limit})
	if err != nil {
		s.fail(w, err)
		return
	}

	if js == nil {
		js = []store.Job{}
	}

	writeJSON(w, 200, js)
}

func (s *Server) handleJob(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}

	j, err := s.Store.Job(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return
	}

	writeJSON(w, 200, map[string]any{"job": j, "hasLog": j.LogPath != ""})
}

// handleJobLog returns the job's terminal log (or its engine detail log with
// ?engine=1). ?download=1 sends it as a file.
func (s *Server) handleJobLog(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}

	j, err := s.Store.Job(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return
	}

	if j.LogPath == "" {
		writeErr(w, 404, "no log for this job (not started yet, or removed by log rotation)")
		return
	}

	path := j.LogPath
	name := fmt.Sprintf("job-%d.log", j.ID)

	if r.URL.Query().Get("engine") == "1" {
		path = path[:len(path)-len(".log")] + ".engine.log"
		name = fmt.Sprintf("job-%d.engine.log", j.ID)
	}

	f, err := os.Open(path)
	if err != nil {
		writeErr(w, 404, "log file is gone (log rotation?)")
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")

	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	}

	http.ServeContent(w, r, name, time.Time{}, f)
}

// handleJobStream sends the log so far, then live lines, as Server-Sent
// Events. The stream ends with an "end" event when the job finishes.
func (s *Server) handleJobStream(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}

	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, 500, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")

	send := func(event, data string) {
		if event != "" {
			fmt.Fprintf(w, "event: %s\n", event)
		}

		fmt.Fprintf(w, "data: %s\n\n", data)
	}

	// Subscribe first so no line is lost between the file read and live lines
	// (a line may appear twice at the seam; harmless).
	ch, unsub, running := s.Jobs.Subscribe(id)
	defer unsub()

	// Wait briefly for a just-queued job to start.
	if !running {
		for i := 0; i < 20 && !running; i++ {
			j, err := s.Store.Job(r.Context(), id)
			if err != nil || (j.State != "queued" && j.State != "running") {
				break
			}

			if j.State == "queued" {
				send("state", "queued")
				fl.Flush()
			}

			select {
			case <-r.Context().Done():
				return
			case <-time.After(3 * time.Second):
			}

			ch, unsub, running = s.Jobs.Subscribe(id)
			defer unsub()
		}
	}

	if j, err := s.Store.Job(r.Context(), id); err == nil && j.LogPath != "" {
		if f, err := os.Open(j.LogPath); err == nil {
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 64*1024), 16*1024*1024)

			for sc.Scan() {
				send("", sc.Text())
			}

			f.Close()
		}
	}

	fl.Flush()

	if !running {
		send("end", "done")
		fl.Flush()

		return
	}

	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case line, ok := <-ch:
			if !ok {
				send("end", "done")
				fl.Flush()

				return
			}

			send("", time.Now().UTC().Format("15:04:05")+" "+line)
			fl.Flush()
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
		}
	}
}

func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}

	if err := s.Jobs.Cancel(r.Context(), id); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handlePinJob(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}

	var body struct {
		Pinned bool `json:"pinned"`
	}

	if err := readJSON(r, &body); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	if err := s.Store.SetJobPinned(r.Context(), id, body.Pinned); err != nil {
		s.fail(w, err)
		return
	}

	writeJSON(w, 200, map[string]any{"ok": true})
}

// ---------------------------------------------------------------------------
// backups
// ---------------------------------------------------------------------------

func (s *Server) handleBackups(w http.ResponseWriter, r *http.Request) {
	rid, _ := strconv.ParseInt(r.URL.Query().Get("repo"), 10, 64)

	bs, err := s.Store.Backups(r.Context(), rid, r.URL.Query().Get("resource"))
	if err != nil {
		s.fail(w, err)
		return
	}

	if bs == nil {
		bs = []store.Backup{}
	}

	writeJSON(w, 200, bs)
}

func (s *Server) handleDeleteBackup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	id, err := idParam(r, "id")
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}

	bid := r.URL.Query().Get("confirm")
	backupID := chiParam(r, "backupId")

	if bid != backupID {
		writeErr(w, 400, "confirm by passing the backup ID again")
		return
	}

	rp, err := s.Store.Repo(ctx, id)
	if err != nil {
		s.fail(w, err)
		return
	}

	var svc string
	if err := s.Store.DB.QueryRowContext(ctx, `SELECT service FROM backups WHERE repo_id = ? AND backup_id = ?`, id, backupID).Scan(&svc); err != nil {
		writeErr(w, 404, "backup not in the index; refresh the backup list first")
		return
	}

	tid := rp.TenantID

	jid, err := s.Jobs.Enqueue(ctx, store.Job{Kind: jobs.KindDeleteBackup, RepoID: &id, TenantID: &tid, Label: "delete backup " + backupID + " (" + rp.Name + ")"}, svc+":"+backupID)
	if err != nil {
		s.fail(w, err)
		return
	}

	s.logChange(r, fmt.Sprintf("repo %q: delete of backup %s requested", rp.Name, backupID))
	writeJSON(w, 200, map[string]any{"jobId": jid})
}
