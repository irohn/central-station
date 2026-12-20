package playerd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrepareYTDLCookiesCopiesToWritableFile(t *testing.T) {
	src := filepath.Join(t.TempDir(), "cookies.txt")
	body := "# Netscape HTTP Cookie File\n.youtube.com\tTRUE\t/\tTRUE\t0\tSID\tx\n"
	if err := os.WriteFile(src, []byte(body), 0o400); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	args, err := PrepareYTDLCookies(src, dir)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "ytdl-cookies.txt")
	if len(args) != 1 || args[0] != "--ytdl-raw-options-append=cookies="+dst {
		t.Fatalf("args = %q", args)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != body {
		t.Fatalf("copy = %q, %v", got, err)
	}
	if fi, _ := os.Stat(dst); fi.Mode().Perm() != 0o600 {
		t.Fatalf("copy mode = %v, want 0600", fi.Mode().Perm())
	}
}

func TestPrepareYTDLCookiesRejectsBadFiles(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"empty": "\n\n",
		"json":  `[{"name":"SID","value":"x"}]`,
	} {
		src := filepath.Join(dir, name)
		if err := os.WriteFile(src, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := PrepareYTDLCookies(src, t.TempDir()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := PrepareYTDLCookies(filepath.Join(dir, "missing"), t.TempDir()); err == nil {
		t.Error("missing file accepted")
	}
	if _, err := PrepareYTDLCookies(filepath.Join(dir, "json"), filepath.Join(dir, "a,b")); err == nil || !strings.Contains(err.Error(), "Netscape") {
		t.Errorf("want the format error first, got %v", err)
	}
}

func TestExplainPlayError(t *testing.T) {
	yt := "https://www.youtube.com/watch?v=k2C5TjS2sh4"
	if got := explainPlayError("unrecognized file format", yt); !strings.Contains(got, "YTDL_COOKIES") {
		t.Errorf("youtube: %q", got)
	}
	if got := explainPlayError("unrecognized file format", "/clips/a.bin"); got != "unrecognized file format" {
		t.Errorf("local file rewritten: %q", got)
	}
	if got := explainPlayError("loading failed", yt); got != "loading failed" {
		t.Errorf("other error rewritten: %q", got)
	}
}
