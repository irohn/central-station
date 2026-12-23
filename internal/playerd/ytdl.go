package playerd

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// YTDL downloads tracks with yt-dlp and serves them to mpv on a loopback URL.
//
// mpv's own yt-dlp hook only asks yt-dlp for the media URL and fetches it
// itself; YouTube answers those fetches with 403 for signed-in sessions, while
// yt-dlp's downloader is let through. So yt-dlp does the downloading. The
// response cannot be seeked, which the player never does.
type YTDL struct {
	logger  *slog.Logger
	bin     string
	cookies string // writable cookies.txt, or ""
	ln      net.Listener

	mu      sync.Mutex
	current *Stream
}

// Stream is one track being loaded into mpv.
type Stream struct {
	URL    string // what mpv opens
	source string // what yt-dlp downloads
	path   string

	mu       sync.Mutex
	err      error
	duration float64
}

// Duration is the track's length in seconds as yt-dlp knows it, or 0.
func (s *Stream) Duration() float64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.duration
}

// Err is why yt-dlp could not deliver the whole track, or nil. It is set before
// mpv sees the end of the stream.
func (s *Stream) Err() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *Stream) setErr(err error) {
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
}

// StartYTDL starts the loopback server; it stops when ctx is cancelled.
// cookies is the path from PrepareYTDLCookies, or "".
func StartYTDL(ctx context.Context, logger *slog.Logger, bin, cookies string) (*YTDL, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("yt-dlp stream server: %w", err)
	}
	y := &YTDL{logger: logger, bin: bin, cookies: cookies, ln: ln}
	srv := &http.Server{
		Handler:           y,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	go func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			logger.Error("yt-dlp stream server", "err", err)
		}
	}()
	context.AfterFunc(ctx, func() { srv.Close() })
	return y, nil
}

// Open registers source as the track to serve, replacing the previous one.
// yt-dlp starts when mpv opens the URL and is stopped when mpv closes it.
func (y *YTDL) Open(source string) *Stream {
	path := "/" + rand.Text() // unguessable: other local users can reach the port
	s := &Stream{URL: "http://" + y.ln.Addr().String() + path, path: path, source: source}
	y.mu.Lock()
	y.current = s
	y.mu.Unlock()
	return s
}

const durationPrefix = "track-duration="

func (y *YTDL) args(source string) []string {
	args := []string{
		"--ignore-config", "--quiet", "--no-progress", "--no-playlist",
		// YouTube asks blocked addresses to sign in on every client but the
		// embedded player; the default clients cover videos that cannot be
		// embedded.
		"--extractor-args", "youtube:player_client=default,web_embedded",
		// The embedded player has audio only together with video: 360p carries
		// the same audio as 1080p at a fraction of the size.
		"--format", "bestaudio/best[height<=480]/best",
		"--print", "before_dl:" + durationPrefix + "%(duration)s", // to stderr, as stdout is the audio
		"--output", "-",
	}
	if y.cookies != "" {
		args = append(args, "--cookies", y.cookies)
	}
	return append(args, "--", source)
}

func (y *YTDL) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	y.mu.Lock()
	s := y.current
	y.mu.Unlock()
	if s == nil || r.URL.Path != s.path || r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	s.setErr(nil)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	// Segmented downloads keep their pieces in the working directory.
	dir, err := os.MkdirTemp("", "ytdl-")
	if err != nil {
		s.setErr(fmt.Errorf("yt-dlp work directory: %w", err))
		http.Error(w, "no work directory", http.StatusBadGateway)
		return
	}
	defer os.RemoveAll(dir)
	cmd := exec.CommandContext(ctx, y.bin, y.args(s.source)...)
	cmd.Dir = dir
	// yt-dlp runs a JavaScript runtime as a child: stop the whole group.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	stderr := &tailBuffer{max: 16 << 10, onLine: func(line string) {
		if v, ok := strings.CutPrefix(line, durationPrefix); ok {
			if d, err := strconv.ParseFloat(v, 64); err == nil { // "NA" for live streams
				s.mu.Lock()
				s.duration = d
				s.mu.Unlock()
			}
		}
	}}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		s.setErr(fmt.Errorf("start yt-dlp: %w", err))
		http.Error(w, "yt-dlp did not start", http.StatusBadGateway)
		return
	}

	// The status line waits for the first bytes, so a track with no stream is a
	// failed open rather than an empty file.
	n, copyErr := io.Copy(flushWriter{w}, stdout)
	if copyErr != nil {
		cancel() // mpv went away; do not leave yt-dlp blocked on a full pipe
	}
	err = cmd.Wait()
	if r.Context().Err() != nil || copyErr != nil {
		return // mpv closed the stream: stopped, skipped or shutting down
	}
	if err == nil && n > 0 {
		return
	}
	y.logger.Error("yt-dlp failed", "url", s.source, "bytes", n, "err", err, "output", strings.TrimSpace(stderr.String()))
	s.setErr(ytdlError(stderr.String()))
	if n == 0 {
		http.Error(w, "yt-dlp delivered no audio", http.StatusBadGateway)
		return
	}
	panic(http.ErrAbortHandler) // cut the response short so mpv does not see a complete file
}

// ytdlError turns yt-dlp's output into the message shown in the app.
func ytdlError(output string) error {
	msg := "no error reported"
	for _, line := range strings.Split(output, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "ERROR: "); ok {
			msg = rest
		}
	}
	switch {
	case strings.Contains(output, "Error running deno process"):
		// yt-dlp goes on to blame a sign-in; the solver being killed is the cause.
		return errors.New("yt-dlp's JavaScript runtime failed (is the player short of memory?)")
	case strings.Contains(output, "cookies are no longer valid"):
		return errors.New("YouTube no longer accepts the player's cookies: export fresh ones (YTDL_COOKIES)")
	case strings.Contains(msg, "not a bot"):
		return errors.New("YouTube asks this player to sign in: give it cookies (YTDL_COOKIES)")
	}
	if r := []rune(msg); len(r) > 200 {
		msg = string(r[:200]) + "…"
	}
	return errors.New("yt-dlp: " + msg)
}

// flushWriter sends each chunk on at once, so playback starts early.
type flushWriter struct{ w http.ResponseWriter }

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if err == nil {
		err = http.NewResponseController(f.w).Flush()
	}
	return n, err
}

// tailBuffer keeps the last max bytes written to it and reports each line.
type tailBuffer struct {
	max    int
	onLine func(string)
	b      []byte
	line   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.line = append(t.line, p...)
	for {
		i := bytes.IndexByte(t.line, '\n')
		if i < 0 {
			break
		}
		t.onLine(string(t.line[:i]))
		t.line = t.line[i+1:]
	}
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append([]byte(nil), t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.b) }
