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
	addr        string // listen address, e.g. ":8080"
	password    string // APP_PASSWORD; empty disables auth (not recommended)
	dataDir     string // persistent dir for cookies.txt
	workDir     string // scratch dir for in-progress downloads
	translateSh string // path to translate_srt.py
}

func loadConfig() config {
	c := config{
		addr:        ":" + envOr("PORT", "8080"),
		password:    os.Getenv("APP_PASSWORD"),
		dataDir:     envOr("DATA_DIR", "/data"),
		workDir:     envOr("WORK_DIR", filepath.Join(os.TempDir(), "yws-jobs")),
		translateSh: envOr("TRANSLATE_SCRIPT", "translate_srt.py"),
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
	// Clear any leftover job dirs from a previous run.
	if entries, err := os.ReadDir(cfg.workDir); err == nil {
		for _, e := range entries {
			_ = os.RemoveAll(filepath.Join(cfg.workDir, e.Name()))
		}
	}

	if cfg.password == "" {
		log.Println("WARNING: APP_PASSWORD is unset - the server is open to anyone who finds the URL.")
	}

	srv := newServer(cfg)
	go srv.cleanupLoop()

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
	id      string
	dir     string // scratch dir for this job
	created time.Time
	state   jobState
	file    string // final mp4 path once done
	errMsg  string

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

// cleanupLoop periodically removes finished jobs (their scratch dir and the
// in-memory record) once they age past a TTL, so the work dir and the jobs map
// don't grow without bound. The TTL leaves a comfortable window for the browser
// to fetch the finished file.
func (s *server) cleanupLoop() {
	const (
		interval = 10 * time.Minute
		ttl      = time.Hour
	)
	for {
		time.Sleep(interval)
		cutoff := time.Now().Add(-ttl)
		s.mu.Lock()
		for id, j := range s.jobs {
			j.mu.Lock()
			finished := j.state == jobDone || j.state == jobError
			j.mu.Unlock()
			if finished && j.created.Before(cutoff) {
				_ = os.RemoveAll(j.dir)
				delete(s.jobs, id)
			}
		}
		s.mu.Unlock()
	}
}

// ---------------------------------------------------------------------------
// Auth
// ---------------------------------------------------------------------------

func (s *server) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Unauthenticated liveness check for platform health probes (Render,
		// etc.), which expect a 2xx and can't supply Basic-Auth credentials.
		if r.URL.Path == "/healthz" {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "ok")
			return
		}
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
		url:       url,
		subLang:   strOr(strings.TrimSpace(r.FormValue("lang")), "iw"),
		quality:   strOr(strings.TrimSpace(r.FormValue("quality")), "720"),
		burnIn:    r.FormValue("burnIn") == "true",
		keepCodec: r.FormValue("keepCodec") == "true",
		noSubs:    r.FormValue("noSubs") == "true",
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
		created:   time.Now(),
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
	quality   string // max resolution height: "1080", "720", "480", or "best"
	burnIn    bool
	keepCodec bool
	noSubs    bool
}

func (s *server) runJob(j *job, opts downloadOpts) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()

	// Step 1: download the video on its own. This is reliable - the failures
	// we see are isolated to the subtitle endpoint, so keeping subtitles out
	// of this command means the video always lands.
	file, err := s.downloadVideo(ctx, j, opts)
	if err != nil {
		j.publish("ERROR: " + err.Error())
		j.finish(jobError, "", err.Error())
		return
	}

	if opts.noSubs {
		j.publish("Done: " + filepath.Base(file))
		j.finish(jobDone, file, "")
		return
	}

	// Step 2: fetch subtitles separately, with our own retry/backoff - yt-dlp
	// does not retry subtitle downloads itself, and YouTube's subtitle endpoint
	// 429s readily from server IPs. If they never arrive, we still deliver the
	// video rather than failing the whole job.
	srt, serr := s.fetchSubtitles(ctx, j, opts)
	if serr != nil || srt == "" {
		j.publish("WARNING: subtitles unavailable (" + subErrReason(serr) + ") - delivering the video without subtitles. Try again shortly to get subs.")
		j.publish("Done (no subs): " + filepath.Base(file))
		j.finish(jobDone, file, "")
		return
	}

	// Step 3: combine subtitles with the video.
	var out string
	if opts.burnIn {
		out, err = s.burnIn(ctx, j, file, srt)
	} else {
		out, err = s.embedSubs(ctx, j, file, srt, opts.subLang)
	}
	if err != nil {
		// Combining failed - still hand back the plain video.
		j.publish("WARNING: could not attach subtitles (" + err.Error() + ") - delivering video without them.")
		j.publish("Done (no subs): " + filepath.Base(file))
		j.finish(jobDone, file, "")
		return
	}

	j.publish("Done: " + filepath.Base(out))
	j.finish(jobDone, out, "")
}

// baseArgs are the flags every yt-dlp invocation shares.
func (s *server) baseArgs(j *job) []string {
	args := []string{
		"--newline",
		"--no-playlist",
		// node solves YouTube's player JS challenges; without a supported
		// runtime extraction is degraded. It is not enabled by default, so
		// name it explicitly. Harmless if node is absent (yt-dlp warns only).
		"--js-runtimes", "node",
		// Allow yt-dlp to fetch its EJS challenge-solver script from GitHub
		// when a video needs it. Recommended by yt-dlp; without it some
		// videos drop formats or fail the "n" challenge.
		"--remote-components", "ejs:github",
		// Back off and retry on rate limits.
		"--extractor-retries", "5",
		"--retry-sleep", "http:exp=1:30",
	}
	if _, err := os.Stat(s.cookiesPath()); err == nil {
		args = append(args, "--cookies", s.cookiesPath())
		j.publish("Using uploaded cookies.txt")
	} else {
		j.publish("No cookies.txt uploaded - expect 429 / bot-check on a server IP.")
	}
	return args
}

func (s *server) downloadVideo(ctx context.Context, j *job, opts downloadOpts) (string, error) {
	format := videoFormat(opts)

	args := append(s.baseArgs(j),
		"-f", format,
		"--merge-output-format", "mp4",
		"-o", filepath.Join(j.dir, "%(title)s [%(id)s].%(ext)s"),
		"--no-mtime",
		"--restrict-filenames",
		opts.url,
	)

	j.publish("Downloading video...")
	if err := runStreaming(ctx, j, "", "yt-dlp", args); err != nil {
		return "", err
	}
	return newestMP4(j.dir)
}

// videoFormat builds the yt-dlp -f selector, capping resolution to opts.quality
// and (unless keepCodec) preferring H.264 for QuickTime compatibility. A final
// bare "b" fallback guarantees we get *something* even if no stream matches.
func videoFormat(opts downloadOpts) string {
	h := ""
	switch opts.quality {
	case "", "best":
		h = "" // no cap
	default:
		h = "[height<=" + opts.quality + "]"
	}
	if opts.keepCodec {
		return "bv*" + h + "+ba/b" + h + "/bv*+ba/b"
	}
	avc := "bv*[vcodec^=avc1]" + h
	return avc + "+ba[ext=m4a]/" + avc + "+ba/b[ext=mp4]" + h + "/b" + h + "/b"
}

// fetchSubtitles obtains a subtitle in opts.subLang as an .srt.
//
// YouTube blocks on-the-fly *translation* (the tlang= endpoint) with HTTP 429,
// while native-language captions download fine. So we never ask YouTube to
// translate: we download the video's native captions and, if their language
// differs from the target, translate the .srt ourselves. Returns ("", nil)
// when no usable subtitle exists.
func (s *server) fetchSubtitles(ctx context.Context, j *job, opts downloadOpts) (string, error) {
	src := s.detectLang(ctx, j, opts.url)
	j.publish("Source caption language: " + src)

	// Download the native caption only (no translation -> no 429).
	args := append(s.baseArgs(j),
		"--skip-download",
		"--write-subs",
		"--write-auto-subs",
		"--sub-langs", src,
		"--convert-subs", "srt",
		"-o", filepath.Join(j.dir, "%(title)s [%(id)s].%(ext)s"),
		opts.url,
	)
	j.publish("Downloading native subtitles...")
	err := runStreaming(ctx, j, "", "yt-dlp", args)
	srt := newestExt(j.dir, ".srt")
	if srt == "" {
		if isRateLimited(err) {
			j.publish("NOTE: YouTube is rate-limiting this video's captions right now. The video is fine - wait a while and re-run to get subtitles.")
		}
		return "", err
	}

	// Always post-process: the cleaner collapses YouTube's rolling auto-caption
	// format (duplicated lines + phantom cues) that otherwise looks unsynced,
	// and it translates to the target language when the source differs.
	if sameLang(src, opts.subLang) {
		j.publish("Cleaning subtitles...")
	} else {
		j.publish(fmt.Sprintf("Cleaning and translating subtitles %s -> %s...", src, opts.subLang))
	}
	out := strings.TrimSuffix(srt, filepath.Ext(srt)) + ".clean.srt"
	terr := runStreaming(ctx, j, "", "python3", []string{s.cfg.translateSh, srt, out, opts.subLang, src})
	if terr != nil {
		j.publish("WARNING: subtitle post-processing failed (" + terr.Error() + ") - using the raw subtitles instead.")
		return srt, nil
	}
	return out, nil
}

// detectLang returns the video's native caption language code (e.g. "en"),
// defaulting to "en" when YouTube does not report one.
func (s *server) detectLang(ctx context.Context, j *job, url string) string {
	args := append(s.baseArgs(j), "--skip-download", "--print", "%(language)s", url)
	cmd := exec.CommandContext(ctx, "yt-dlp", args...)
	out, err := cmd.Output()
	lang := strings.TrimSpace(string(out))
	if err != nil || lang == "" || lang == "NA" || lang == "none" {
		return "en"
	}
	// %(language)s can be a BCP-47 tag like "en-US"; keep the base.
	if i := strings.IndexAny(lang, "-_"); i > 0 {
		lang = lang[:i]
	}
	return lang
}

// sameLang reports whether two subtitle codes refer to the same language,
// accounting for the iw/he Hebrew alias.
func sameLang(a, b string) bool {
	norm := func(c string) string {
		if c == "he" {
			return "iw"
		}
		return c
	}
	return norm(a) == norm(b)
}

// embedSubs muxes an .srt into the mp4 as a soft (mov_text) track.
func (s *server) embedSubs(ctx context.Context, j *job, mp4, srt, lang string) (string, error) {
	out := strings.TrimSuffix(mp4, filepath.Ext(mp4)) + ".subbed.mp4"
	j.publish("Embedding subtitles...")
	args := []string{
		"-y", "-i", mp4, "-i", srt,
		"-c", "copy", "-c:s", "mov_text",
		"-metadata:s:s:0", "language=" + iso639_2(lang),
		"-movflags", "+faststart",
		out,
	}
	if err := runStreaming(ctx, j, "", "ffmpeg", args); err != nil {
		return "", err
	}
	return out, nil
}

func (s *server) burnIn(ctx context.Context, j *job, mp4, srt string) (string, error) {
	// Copy the subtitle to a fixed, simple basename inside the job dir and run
	// ffmpeg with its working dir set there. A plain ASCII basename sidesteps
	// the subtitles-filter path escaping trap entirely - colons, spaces,
	// brackets and Windows drive letters all break the filtergraph otherwise.
	const subsName = "burn.srt"
	if err := copyFile(srt, filepath.Join(j.dir, subsName)); err != nil {
		return "", err
	}
	defer os.Remove(filepath.Join(j.dir, subsName))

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

// isRateLimited reports whether an error looks like an HTTP 429 from YouTube.
func isRateLimited(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "429") || strings.Contains(msg, "Too Many Requests")
}

func subErrReason(err error) string {
	if err == nil {
		return "none found in this language"
	}
	if isRateLimited(err) {
		return "YouTube rate limit (429)"
	}
	return "download failed"
}

// iso639_2 maps a few common subtitle language codes to the 3-letter codes
// MP4 metadata expects. Falls back to the input unchanged.
func iso639_2(code string) string {
	switch code {
	case "iw", "he":
		return "heb"
	case "en":
		return "eng"
	case "ar":
		return "ara"
	case "ru":
		return "rus"
	case "es":
		return "spa"
	case "fr":
		return "fra"
	default:
		return code
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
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
	if f := newestExt(dir, ".mp4"); f != "" {
		return f, nil
	}
	return "", errors.New("no mp4 produced")
}

// newestExt returns the most recently modified file in dir with the given
// extension, or "" if none.
func newestExt(dir, ext string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var best string
	var bestMod time.Time
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ext) {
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
	return best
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
