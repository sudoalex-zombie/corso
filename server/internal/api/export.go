package api

import (
	"archive/zip"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"

	"github.com/sudoalex-zombie/corso/server/internal/jobs"
	"github.com/sudoalex-zombie/corso/server/internal/store"
)

// handleExportBackup queues an export of one backup to files on the server.
func (s *Server) handleExportBackup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	id, err := idParam(r, "id")
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}

	backupID := chiParam(r, "backupId")

	rp, err := s.Store.Repo(ctx, id)
	if err != nil {
		s.fail(w, err)
		return
	}

	var svc, resource string
	if err := s.Store.DB.QueryRowContext(ctx, `SELECT service, resource FROM backups WHERE repo_id = ? AND backup_id = ?`, id, backupID).
		Scan(&svc, &resource); err != nil {
		writeErr(w, 404, "backup not in the index; refresh the backup list first")
		return
	}

	tid := rp.TenantID

	jid, err := s.Jobs.Enqueue(ctx, store.Job{
		Kind: jobs.KindExport, RepoID: &id, TenantID: &tid, Trigger: "manual",
		Label: fmt.Sprintf("export %s: %s", svc, resource),
	}, svc+":"+backupID)
	if err != nil {
		s.fail(w, err)
		return
	}

	s.logChange(r, fmt.Sprintf("export of %s backup %s (%s) requested", svc, backupID, resource))
	writeJSON(w, 200, map[string]any{"jobId": jid})
}

// handleDownloadExport sends an export job's files: the archive itself when
// there is one file, otherwise a zip of the folder.
func (s *Server) handleDownloadExport(w http.ResponseWriter, r *http.Request) {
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

	if j.Kind != jobs.KindExport || j.State != "succeeded" {
		writeErr(w, 400, "this job has no finished export")
		return
	}

	dir := s.Jobs.ExportDir(id)

	var files []string

	_ = filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			files = append(files, p)
		}

		return nil
	})

	if len(files) == 0 {
		writeErr(w, 404, "the export files are gone (exports are removed after a few days); run the export again")
		return
	}

	s.logChange(r, "downloaded export from job "+strconv.FormatInt(id, 10))

	if len(files) == 1 {
		name := fmt.Sprintf("librearca-export-%d-%s", id, filepath.Base(files[0]))
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
		http.ServeFile(w, r, files[0])

		return
	}

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="librearca-export-%d.zip"`, id))

	zw := zip.NewWriter(w)
	defer zw.Close()

	for _, p := range files {
		rel, _ := filepath.Rel(dir, p)

		f, err := os.Open(p)
		if err != nil {
			continue
		}

		zf, err := zw.Create(filepath.ToSlash(rel))
		if err == nil {
			_, _ = io.Copy(zf, f)
		}

		f.Close()
	}
}
