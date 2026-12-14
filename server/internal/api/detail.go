package api

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// handleJobDetail streams a readable view of the engine's detail log while a
// job runs: each folder as it starts, item counts, and warnings. Nothing is
// written to the job log; it reads the engine log the engine keeps anyway.
// ?all=1 streams every engine line unfiltered.
func (s *Server) handleJobDetail(w http.ResponseWriter, r *http.Request) {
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

	all := r.URL.Query().Get("all") == "1"

	send := func(event, data string) {
		if event != "" {
			fmt.Fprintf(w, "event: %s\n", event)
		}

		fmt.Fprintf(w, "data: %s\n\n", data)
		fl.Flush()
	}

	var (
		f       *os.File
		rd      *bufio.Reader
		partial string
		lastChk time.Time
		done    bool
	)

	defer func() {
		if f != nil {
			f.Close()
		}
	}()

	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	for {
		if time.Since(lastChk) > 3*time.Second || f == nil {
			lastChk = time.Now()

			j, err := s.Store.Job(r.Context(), id)
			if err != nil {
				send("end", "gone")
				return
			}

			done = j.State != "running" && j.State != "queued"

			if f == nil && j.LogPath != "" {
				if f, err = os.Open(strings.TrimSuffix(j.LogPath, ".log") + ".engine.log"); err == nil {
					// Start near the end of a long log.
					if fi, err := f.Stat(); err == nil && fi.Size() > 256<<10 {
						_, _ = f.Seek(fi.Size()-256<<10, io.SeekStart)
						partial = "\x00" // drop the first, cut line
					}

					rd = bufio.NewReaderSize(f, 64<<10)
				} else {
					f = nil
				}
			}
		}

		if rd != nil {
			for {
				line, err := rd.ReadString('\n')
				if err != nil {
					partial += line
					break
				}

				line = partial + line
				if strings.HasPrefix(line, "\x00") {
					partial = ""
					continue
				}

				partial = ""

				out := strings.TrimRight(line, "\r\n")
				if !all {
					out = readableDetail(out)
				}

				if out != "" {
					send("", out)
				}
			}
		}

		if done {
			send("end", "done")
			return
		}

		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
		}
	}
}

// readableDetail turns one engine log line (zap console format:
// time<TAB>LEVEL<TAB>caller<TAB>message<TAB>{fields}) into a short line, or
// "" for lines that aren't interesting.
func readableDetail(line string) string {
	parts := strings.Split(line, "\t")
	if len(parts) < 4 {
		return ""
	}

	ts, level, msg := parts[0], parts[1], parts[3]

	fields := map[string]any{}
	if len(parts) > 4 {
		_ = json.Unmarshal([]byte(parts[len(parts)-1]), &fields)
	}

	str := func(k string) string {
		switch v := fields[k].(type) {
		case nil:
			return ""
		case string:
			return v
		case float64:
			return fmt.Sprintf("%.0f", v)
		default:
			b, _ := json.Marshal(v)
			return string(b)
		}
	}

	if t, err := time.Parse("2006-01-02T15:04:05.000Z0700", ts); err == nil {
		ts = t.Local().Format("15:04:05")
	} else if len(ts) >= 19 {
		ts = ts[11:19]
	}

	where := strings.TrimSpace(str("category") + " " + str("dir"))

	switch {
	case msg == "Collecting Directory":
		return ts + "  ▶ " + where
	case msg == "uploading":
		return ts + "    " + where + ": " + str("count_items") + " items so far"
	case strings.HasPrefix(msg, "done - Collecting Directory"):
		return ts + "  ✓ " + where + ": " + str("count_items") + " items"
	case level == "WARN" || level == "ERROR":
		e := str("error")
		if e == "" {
			e = str("err")
		}

		if e != "" {
			e = " (" + e + ")"
		}

		return ts + "  ! " + msg + e
	}

	for _, keep := range []string{"Backing Up", "Discovering items", "Backing up data", "Finalizing storage", "produced collections", "Exporting"} {
		if strings.HasPrefix(msg, keep) {
			return ts + "  " + msg
		}
	}

	return ""
}
