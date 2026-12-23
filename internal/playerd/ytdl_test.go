package playerd

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"central-station/internal/player"
	"central-station/internal/provider"
	"central-station/internal/queue"
)

// fakeYTDL serves tracks from a shell script standing in for yt-dlp.
func fakeYTDL(t *testing.T, cookies, script string) *YTDL {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "yt-dlp")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	y, err := StartYTDL(t.Context(), slog.New(slog.DiscardHandler), bin, cookies)
	if err != nil {
		t.Fatal(err)
	}
	return y
}

func get(t *testing.T, url string) (int, string, error) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return res.StatusCode, string(b), err
}

func TestYTDLStreamsOutput(t *testing.T) {
	y := fakeYTDL(t, "/tmp/c.txt", `echo "$@"`)
	s := y.Open("https://www.youtube.com/watch?v=x")
	code, body, err := get(t, s.URL)
	if code != 200 || err != nil || s.Err() != nil {
		t.Fatalf("code %d, read %v, stream %v", code, err, s.Err())
	}
	if !strings.HasSuffix(body, "--output - --cookies /tmp/c.txt -- https://www.youtube.com/watch?v=x\n") {
		t.Errorf("yt-dlp args = %q", body)
	}
	y.Open("https://www.youtube.com/watch?v=y")
	if code, _, _ := get(t, s.URL); code != 404 {
		t.Errorf("replaced stream: code %d, want 404", code)
	}
}

func TestYTDLDuration(t *testing.T) {
	for out, want := range map[string]float64{"212": 212, "61.5": 61.5, "NA": 0} {
		y := fakeYTDL(t, "", `echo "track-duration=`+out+`" >&2; echo audio`)
		s := y.Open("u")
		get(t, s.URL)
		if s.Duration() != want {
			t.Errorf("%s: duration %v, want %v", out, s.Duration(), want)
		}
	}
}

func TestYTDLWorkDirectory(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	y := fakeYTDL(t, "", `echo piece > ./--Frag1.part && pwd`)
	_, body, _ := get(t, y.Open("u").URL)
	dir := strings.TrimSpace(body)
	if !strings.HasPrefix(dir, os.Getenv("TMPDIR")) {
		t.Fatalf("yt-dlp ran in %q", dir)
	}
	for range 50 { // removed just after the response ends
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("%s left behind", dir)
}

func TestYTDLReportsFailures(t *testing.T) {
	y := fakeYTDL(t, "", `echo "ERROR: [youtube] x: Video unavailable" >&2; exit 1`)
	s := y.Open("u")
	if code, _, _ := get(t, s.URL); code != 502 {
		t.Errorf("no audio: code %d, want 502", code)
	}
	if err := s.Err(); err == nil || err.Error() != "yt-dlp: [youtube] x: Video unavailable" {
		t.Errorf("no audio: err = %v", err)
	}

	y = fakeYTDL(t, "", `echo partial; echo "ERROR: HTTP Error 403: Forbidden" >&2; exit 1`)
	s = y.Open("u")
	if _, _, err := get(t, s.URL); err == nil {
		t.Error("broken download looked complete")
	}
	if s.Err() == nil {
		t.Error("broken download: no error recorded")
	}
}

func TestYTDLStopsWhenClientLeaves(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	y := fakeYTDL(t, "", `echo $$ > `+pidFile+`; echo data; sleep 60 & wait`)
	s := y.Open("u")
	ctx, cancel := context.WithCancel(t.Context())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	cancel()
	pid, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	for range 50 {
		if exec.Command("sh", "-c", "kill -0 "+strings.TrimSpace(string(pid))).Run() != nil {
			if s.Err() != nil {
				t.Errorf("a skip was recorded as a failure: %v", s.Err())
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("yt-dlp still running after the client left")
}

func TestYTDLErrorHints(t *testing.T) {
	for out, want := range map[string]string{
		"ERROR: [youtube] x: Sign in to confirm you’re not a bot.":                                                       "sign in",
		"WARNING: The provided YouTube account cookies are no longer valid.\nERROR: Sign in to confirm you're not a bot": "fresh ones",
		"WARNING: Error running deno process (returncode: -9).\nERROR: Sign in to confirm you're not a bot":              "short of memory",
		"": "no error reported",
	} {
		if got := ytdlError(out).Error(); !strings.Contains(got, want) {
			t.Errorf("ytdlError(%q) = %q, want %q in it", out, got, want)
		}
	}
}

// TestPlayThroughMPV drives a real mpv. PLAYERD_TEST_URL plays that URL with
// the real yt-dlp instead of a generated tone.
func TestPlayThroughMPV(t *testing.T) {
	if _, err := exec.LookPath("mpv"); err != nil {
		t.Skip("mpv not installed")
	}
	log := slog.New(slog.NewTextHandler(t.Output(), nil))
	play := func(t *testing.T, y *YTDL, url string) player.ClientMessage {
		m, err := StartMPV(t.Context(), log, filepath.Join(t.TempDir(), "mpv.sock"), "--ao=null", "--length=3")
		if err != nil {
			t.Fatal(err)
		}
		defer m.Close()
		a := &Agent{MPV: m, YTDL: y, Logger: log, volume: -1}
		a.reconcile(t.Context(), player.DesiredState{Status: queue.StatusPlaying, Volume: 50,
			Current: &queue.Item{ID: "i", Track: &provider.Track{URL: url, ID: "t"}}})
		timeout := time.After(60 * time.Second)
		for {
			select {
			case ev := <-m.Events:
				if ev.Event == "playback-restart" {
					t.Logf("playing; duration %.1f", a.duration(t.Context()))
				}
				if msg, ok := a.handleMPVEvent(ev); ok {
					return msg
				}
			case <-timeout:
				t.Fatal("no end-file")
			}
		}
	}
	if url := os.Getenv("PLAYERD_TEST_URL"); url != "" {
		y, err := StartYTDL(t.Context(), log, "yt-dlp", os.Getenv("PLAYERD_TEST_COOKIES"))
		if err != nil {
			t.Fatal(err)
		}
		if msg := play(t, y, url); msg.Reason != "eof" {
			t.Errorf("got %+v", msg)
		}
		return
	}
	// One second of silent 8 kHz mono WAV.
	wav := `printf 'RIFF\244\076\000\000WAVEfmt \020\000\000\000\001\000\001\000\100\037\000\000\200\076\000\000\002\000\020\000data\200\076\000\000'; head -c 16000 /dev/zero`
	if msg := play(t, fakeYTDL(t, "", wav), "u"); msg.Reason != "eof" {
		t.Errorf("good track: %+v", msg)
	}
	if msg := play(t, fakeYTDL(t, "", `echo "ERROR: gone" >&2; exit 1`), "u"); msg.Error != "yt-dlp: gone" {
		t.Errorf("no stream: %+v", msg)
	}
	if msg := play(t, fakeYTDL(t, "", wav+`; echo "ERROR: broke off" >&2; exit 1`), "u"); msg.Error != "yt-dlp: broke off" {
		t.Errorf("broken download: %+v", msg)
	}
}
