// Command you-with-sub is a small web server that downloads YouTube videos with
// embedded (or burned-in) subtitles, producing a QuickTime-compatible MP4.
//
// It shells out to yt-dlp and ffmpeg, which must be on PATH (the Docker image
// installs both). It is meant for personal use behind a password.
package main

import (
	"bufio"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// config holds runtime configuration sourced from the environment.
type config struct {
	addr     string // listen address, e.g. ":8080"
	password string // APP_PASSWORD; empty disables auth (not recommended)
	dataDir  string // persistent dir for cookies.txt
	workDir  string // scratch dir for in-progress downloads
}

func loadConfig() config {
	c := config{
		addr:     ":" + envOr("PORT", "8080"),
		password: os.Getenv("APP_PASSWORD"),
		dataDir:  envOr("DATA_DIR", "/data"),
		workDir:  envOr("WORK_DIR", filepath.Join(os.TempDir(), "yws-jobs")),
	}
	return c
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	cfg := loadConfig()

	if err := os.MkdirAll(cfg.dataDir, 0o755); err != nil {
		log.Fatalf("create data dir: %v", err)
	}
	if err := os.MkdirAll(cfg.workDir, 0o755); err != nil {
		log.Fatalf("create work dir: %v", err)
	}

	if cfg.password == "" {
		log.Println("WARNING: APP_PASSWORD is unset - the server is open to anyone who finds the URL.")
	}

	srv := newServer(cfg)
	httpSrv := &http.Server{
		Addr:    cfg.addr,
		Handler: srv.routes(),
	}

	log.Printf("you-with-sub listening on %s (data=%s)", cfg.addr, cfg.dataDir)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

// ---------------------------------------------------------------------------
// Server + job tracking
// ---------------------------------------------------------------------------

type jobState string

const (
	jobRunning jobState = "running"
	jobDone    jobState = "done"
	jobError   jobState = "error"
)

// job is a single download in flight. Progress lines are fanned out to any
// connected SSE listeners.
type job struct {
	id    string
	dir   string // scratch dir for this job
	state jobState
	file  string // final mp4 path once done
	errMsg string

	mu        sync.Mutex
	lines     []string             // buffered progress lines (for late subscribers)
	listeners map[chan string]struct{}
	done      chan struct{}
}

func (j *job) publish(line string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.lines = append(j.lines, line)
	for ch := range j.listeners {
		select {
		case ch <- line:
		default: // drop if a slow listener can't keep up
		}
	}
}

func (j *job) subscribe() (<-chan string, []string, func()) {
	j.mu.Lock()
	defer j.mu.Unlock()
	ch := make(chan string, 64)
	j.listeners[ch] = struct{}{}
	backlog := append([]string(nil), j.lines...)
	cancel := func() {
		j.mu.Lock()
		defer j.mu.Unlock()
		delete(j.listeners, ch)
		close(ch)
	}
	return ch, backlog, cancel
}

func (j *job) finish(state jobState, file, errMsg string) {
	j.mu.Lock()
	j.state = state
	j.file = file
	j.errMsg = errMsg
	j.mu.Unlock()
	close(j.done)
}

type server struct {
	cfg  config
	mu   sync.Mutex
	jobs map[string]*job
	seq  int
}

func newServer(cfg config) *server {
	return &server{cfg: cfg, jobs: make(map[string]*job)}
}

func (s *server) cookiesPath() string {
	return filepath.Join(s.cfg.dataDir, "cookies.txt")
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.handleIndex)
	mux.HandleFunc("POST /api/jobs", s.handleStartJob)
	mux.HandleFunc("GET /api/jobs/{id}/events", s.handleJobEvents)
	mux.HandleFunc("GET /api/jobs/{id}/file", s.handleJobFile)
	mux.HandleFunc("POST /api/cookies", s.handleUploadCookies)
	mux.HandleFunc("GET /api/cookies", s.handleCookiesStatus)
	return s.withAuth(mux)
}

// ---------------------------------------------------------------------------
// Auth
// ---------------------------------------------------------------------------

func (s *server) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.password == "" {
			next.ServeHTTP(w, r)
			return
		}
		_, pass, ok := r.BasicAuth()
		if !ok || subtle.ConstantTimeCompare([]byte(pass), []byte(s.cfg.password)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="you-with-sub"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

func (s *server) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, indexHTML)
}

func (s *server) handleCookiesStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if fi, err := os.Stat(s.cookiesPath()); err == nil {
		fmt.Fprintf(w, `{"present":true,"size":%d,"modified":%q}`, fi.Size(), fi.ModTime().UTC().Format(time.RFC3339))
		return
	}
	_, _ = io.WriteString(w, `{"present":false}`)
}

func (s *server) handleUploadCookies(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		http.Error(w, "bad form: "+err.Error(), http.StatusBadRequest)
		return
	}
	f, _, err := r.FormFile("cookies")
	if err != nil {
		http.Error(w, "missing cookies file", http.StatusBadRequest)
		return
	}
	defer f.Close()

	dst, err := os.Create(s.cookiesPath())
	if err != nil {
		http.Error(w, "save failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	defer dst.Close()
	if _, err := io.Copy(dst, f); err != nil {
		http.Error(w, "save failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleStartJob(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	url := strings.TrimSpace(r.FormValue("url"))
	if url == "" {
		http.Error(w, "url is required", http.StatusBadRequest)
		return
	}
	opts := downloadOpts{
		url:            url,
		subLang:        strOr(strings.TrimSpace(r.FormValue("lang")), "iw"),
		burnIn:         r.FormValue("burnIn") == "true",
		keepCodec:      r.FormValue("keepCodec") == "true",
		noSubs:         r.FormValue("noSubs") == "true",
	}

	s.mu.Lock()
	s.seq++
	id := fmt.Sprintf("%d-%d", time.Now().UnixNano(), s.seq)
	s.mu.Unlock()

	jobDir := filepath.Join(s.cfg.workDir, id)
	if err := os.MkdirAll(jobDir, 0o755); err != nil {
		http.Error(w, "cannot create job dir", http.StatusInternalServerError)
		return
	}

	j := &job{
		id:        id,
		dir:       jobDir,
		state:     jobRunning,
		listeners: make(map[chan string]struct{}),
		done:      make(chan struct{}),
	}
	s.mu.Lock()
	s.jobs[id] = j
	s.mu.Unlock()

	go s.runJob(j, opts)

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"id":%q}`, id)
}

func (s *server) handleJobEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.mu.Lock()
	j := s.jobs[id]
	s.mu.Unlock()
	if j == nil {
		http.Error(w, "no such job", http.StatusNotFound)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch, backlog, cancel := j.subscribe()
	defer cancel()

	sendEvent := func(event, data string) {
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, strings.ReplaceAll(data, "\n", "\\n"))
		flusher.Flush()
	}

	for _, line := range backlog {
		sendEvent("progress", line)
	}
	// If the job already finished before we subscribed, report immediately.
	select {
	case <-j.done:
		s.sendTerminal(j, sendEvent)
		return
	default:
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case line, ok := <-ch:
			if !ok {
				return
			}
			sendEvent("progress", line)
		case <-j.done:
			// Drain any buffered lines, then terminal.
			for {
				select {
				case line := <-ch:
					sendEvent("progress", line)
					continue
				default:
				}
				break
			}
			s.sendTerminal(j, sendEvent)
			return
		}
	}
}

func (s *server) sendTerminal(j *job, sendEvent func(event, data string)) {
	j.mu.Lock()
	state, errMsg := j.state, j.errMsg
	j.mu.Unlock()
	if state == jobDone {
		sendEvent("done", "/api/jobs/"+j.id+"/file")
	} else {
		sendEvent("error", errMsg)
	}
}

func (s *server) handleJobFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.mu.Lock()
	j := s.jobs[id]
	s.mu.Unlock()
	if j == nil {
		http.Error(w, "no such job", http.StatusNotFound)
		return
	}
	j.mu.Lock()
	state, file := j.state, j.file
	j.mu.Unlock()
	if state != jobDone || file == "" {
		http.Error(w, "job not finished", http.StatusConflict)
		return
	}
	name := filepath.Base(file)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename*=UTF-8''%s", urlEncode(name)))
	http.ServeFile(w, r, file)
}

// ---------------------------------------------------------------------------
// Download pipeline
// ---------------------------------------------------------------------------

type downloadOpts struct {
	url       string
	subLang   string
	burnIn    bool
	keepCodec bool
	noSubs    bool
}

func (s *server) runJob(j *job, opts downloadOpts) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()

	file, err := s.download(ctx, j, opts)
	if err != nil {
		j.publish("ERROR: " + err.Error())
		j.finish(jobError, "", err.Error())
		return
	}

	if opts.burnIn && !opts.noSubs {
		burned, berr := s.burnIn(ctx, j, file)
		if berr != nil {
			j.publish("ERROR (burn-in): " + berr.Error())
			j.finish(jobError, "", berr.Error())
			return
		}
		file = burned
	}

	j.publish("Done: " + filepath.Base(file))
	j.finish(jobDone, file, "")
}

func (s *server) download(ctx context.Context, j *job, opts downloadOpts) (string, error) {
	format := "bv*[vcodec^=avc1]+ba[ext=m4a]/bv*[vcodec^=avc1]+ba/b[ext=mp4]/b"
	if opts.keepCodec {
		format = "bestvideo+bestaudio/best"
	}

	args := []string{
		"-f", format,
		"--merge-output-format", "mp4",
		"-o", filepath.Join(j.dir, "%(title)s [%(id)s].%(ext)s"),
		"--no-mtime",
		"--newline",
		"--no-playlist",
		"--restrict-filenames",
		// node solves YouTube's player JS challenges; without a supported
		// runtime extraction is degraded. It is not enabled by default, so
		// name it explicitly. Harmless if node is absent (yt-dlp warns only).
		"--js-runtimes", "node",
		// Allow yt-dlp to fetch its EJS challenge-solver script from GitHub
		// when a video needs it. Recommended by yt-dlp; without it some
		// videos drop formats or fail the "n" challenge.
		"--remote-components", "ejs:github",
		// Back off and retry on rate limits (the subtitle endpoint 429s
		// readily from server IPs). Combined with browser impersonation
		// (curl_cffi) this clears most transient 429s.
		"--extractor-retries", "5",
		"--retry-sleep", "http:exp=1:30",
	}

	if !opts.noSubs {
		// Native language plus any machine-translated variant (iw-en, ...).
		subPattern := opts.subLang + "," + opts.subLang + "-.*"
		args = append(args,
			"--write-subs",
			"--write-auto-subs",
			"--sub-langs", subPattern,
			"--convert-subs", "srt",
			"--embed-subs",
		)
	}

	if _, err := os.Stat(s.cookiesPath()); err == nil {
		args = append(args, "--cookies", s.cookiesPath())
		j.publish("Using uploaded cookies.txt")
	} else {
		j.publish("No cookies.txt uploaded - expect 429 / bot-check on a server IP.")
	}

	args = append(args, opts.url)

	j.publish("Running: yt-dlp " + strings.Join(args, " "))
	if err := runStreaming(ctx, j, "", "yt-dlp", args); err != nil {
		return "", err
	}

	return newestMP4(j.dir)
}

func (s *server) burnIn(ctx context.Context, j *job, mp4 string) (string, error) {
	// Extract the first embedded subtitle track to a fixed, simple filename
	// inside the job dir. Using a plain ASCII basename (and running ffmpeg with
	// its working dir set to the job dir) sidesteps the subtitles-filter path
	// escaping trap entirely - colons, spaces, brackets and Windows drive
	// letters all break the filtergraph mini-language otherwise.
	const subsName = "subs.srt"
	srt := filepath.Join(j.dir, subsName)
	j.publish("Extracting embedded subtitles for burn-in...")
	if err := runStreaming(ctx, j, j.dir, "ffmpeg", []string{"-y", "-i", mp4, "-map", "0:s:0", srt}); err != nil {
		return "", fmt.Errorf("no embedded subtitle track to burn in: %w", err)
	}
	defer os.Remove(srt)

	out := strings.TrimSuffix(mp4, filepath.Ext(mp4)) + ".burned.mp4"

	j.publish("Burning subtitles into video (re-encode)...")
	err := runStreaming(ctx, j, j.dir, "ffmpeg", []string{
		"-y", "-i", mp4,
		"-vf", "subtitles=" + subsName,
		"-c:v", "libx264", "-preset", "medium", "-crf", "20",
		"-c:a", "aac",
		"-movflags", "+faststart",
		filepath.Base(out),
	})
	if err != nil {
		if isMissingSubtitlesFilter(err) {
			return "", errors.New("this ffmpeg build lacks the 'subtitles' filter (no libass) - burn-in unavailable; use soft subtitles instead")
		}
		return "", err
	}
	return out, nil
}

// isMissingSubtitlesFilter reports whether an ffmpeg failure is due to the
// subtitles filter being absent (ffmpeg compiled without libass).
func isMissingSubtitlesFilter(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "No such filter") || strings.Contains(msg, "Filter not found")
}

// runStreaming runs a command (with its working dir set to dir, if non-empty)
// and publishes each stdout/stderr line to the job. On failure the returned
// error includes the last few output lines so callers can classify it.
func runStreaming(ctx context.Context, j *job, dir, name string, args []string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}

	if err := cmd.Start(); err != nil {
		return err
	}

	var (
		tailMu sync.Mutex
		tail   []string // last few lines, for error context
	)
	var wg sync.WaitGroup
	scan := func(r io.Reader) {
		defer wg.Done()
		if r == nil {
			return
		}
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for sc.Scan() {
			line := sc.Text()
			j.publish(line)
			tailMu.Lock()
			tail = append(tail, line)
			if len(tail) > 8 {
				tail = tail[len(tail)-8:]
			}
			tailMu.Unlock()
		}
	}
	wg.Add(2)
	go scan(stdout)
	go scan(stderr)
	wg.Wait()

	if err := cmd.Wait(); err != nil {
		tailMu.Lock()
		tailMsg := strings.Join(tail, " | ")
		tailMu.Unlock()
		return fmt.Errorf("%s failed: %w: %s", name, err, tailMsg)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func newestMP4(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var best string
	var bestMod time.Time
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".mp4") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().After(bestMod) {
			bestMod = info.ModTime()
			best = filepath.Join(dir, e.Name())
		}
	}
	if best == "" {
		return "", errors.New("no mp4 produced")
	}
	return best, nil
}

var nonToken = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// urlEncode percent-encodes a filename for the RFC 5987 Content-Disposition form.
func urlEncode(s string) string {
	var b strings.Builder
	for _, r := range []byte(s) {
		if nonToken.MatchString(string(r)) {
			fmt.Fprintf(&b, "%%%02X", r)
		} else {
			b.WriteByte(r)
		}
	}
	return b.String()
}

func strOr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
