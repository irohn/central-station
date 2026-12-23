package playerd

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareYTDLCookiesCopiesToWritableFile(t *testing.T) {
	src := filepath.Join(t.TempDir(), "cookies.txt")
	body := "# Netscape HTTP Cookie File\n.youtube.com\tTRUE\t/\tTRUE\t0\tSID\tx\n"
	if err := os.WriteFile(src, []byte(body), 0o400); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	got, err := PrepareYTDLCookies(src, dir)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "ytdl-cookies.txt")
	if got != dst {
		t.Fatalf("path = %q, want %q", got, dst)
	}
	data, err := os.ReadFile(dst)
	if err != nil || string(data) != body {
		t.Fatalf("copy = %q, %v", data, err)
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
}
