package playerd

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// PrepareYTDLCookies makes a cookies.txt (Netscape format, as exported from a
// signed-in browser) available to yt-dlp and returns the path to give it. YouTube asks some addresses to "sign in to confirm you're not a
// bot"; with no cookies every track then fails.
//
// The file is copied into dir first: yt-dlp writes the jar back when it
// finishes, and a mounted Secret is read-only.
func PrepareYTDLCookies(src, dir string) (string, error) {
	data, err := os.ReadFile(src)
	if err != nil {
		return "", fmt.Errorf("read yt-dlp cookies: %w", err)
	}
	if err := checkNetscapeCookies(data); err != nil {
		return "", fmt.Errorf("yt-dlp cookies %s: %w", src, err)
	}
	dst := filepath.Join(dir, "ytdl-cookies.txt")
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		return "", fmt.Errorf("copy yt-dlp cookies: %w", err)
	}
	return dst, nil
}

// checkNetscapeCookies rejects what yt-dlp would refuse, so a wrong file is
// reported at start-up rather than as every track failing.
func checkNetscapeCookies(data []byte) error {
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "# Netscape HTTP Cookie File") || strings.HasPrefix(line, "# HTTP Cookie File") {
			return nil
		}
		return errors.New(`not a Netscape cookies file (the first line must be "# Netscape HTTP Cookie File")`)
	}
	return errors.New("file is empty")
}
