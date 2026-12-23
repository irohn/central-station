package v1

import "testing"

func TestSavedPlaylists(t *testing.T) {
	a := newTestAPI(t)
	lis, _ := a.login("l@example.com", "listener")
	ann, _ := a.login("ann@example.com", "collaborator")
	bob, _ := a.login("bob@example.com", "collaborator")
	link := map[string]any{"input": "https://www.youtube.com/playlist?list=PL1"}
	count := func(token string) int {
		t.Helper()
		r := a.do("GET", "/me/playlists", token, nil)
		if r.Status != 200 {
			t.Fatalf("list: %d %v", r.Status, r.Body)
		}
		return len(r.Body["playlists"].([]any))
	}

	if r := a.do("GET", "/me/playlists", "", nil); r.Status != 401 {
		t.Fatalf("anonymous: %d", r.Status)
	}
	if r := a.do("POST", "/me/playlists", lis, link); r.Status != 403 {
		t.Fatalf("listener: %d %v", r.Status, r.Body)
	}
	if n := count(ann); n != 0 {
		t.Fatalf("starts with %d", n)
	}
	r := a.do("POST", "/me/playlists", ann, link)
	if r.Status != 201 || r.Body["created"] != true {
		t.Fatalf("save: %d %v", r.Status, r.Body)
	}
	pl := r.Body["playlist"].(map[string]any)
	if pl["title"] != "list PL1" || pl["trackCount"].(float64) != 3 || pl["url"] != link["input"] {
		t.Fatalf("saved: %v", pl)
	}
	if r := a.do("POST", "/me/playlists", ann, link); r.Status != 200 || r.Body["created"] != false {
		t.Fatalf("save again: %d %v", r.Status, r.Body)
	}
	if count(ann) != 1 || count(bob) != 0 {
		t.Fatalf("ann has %d, bob has %d", count(ann), count(bob))
	}

	for input, code := range map[string]string{
		"":                                    "invalid_input",
		"daft punk":                           "invalid_url",
		"https://www.youtube.com/watch?v=abc": "not_a_playlist",
		"https://vimeo.com/1":                 "unsupported_provider",
	} {
		if r := a.do("POST", "/me/playlists", ann, map[string]any{"input": input}); r.Status != 400 || errCode(r) != code {
			t.Fatalf("%q: %d %v", input, r.Status, r.Body)
		}
	}

	// The saved link queues like a pasted one.
	if r := a.do("POST", "/queue", ann, map[string]any{"input": pl["url"]}); r.Status != 201 || r.Body["kind"] != "playlist" {
		t.Fatalf("queue: %d %v", r.Status, r.Body)
	}

	path := "/me/playlists/" + pl["id"].(string)
	if r := a.do("DELETE", path, bob, nil); r.Status != 404 || errCode(r) != "playlist_not_found" {
		t.Fatalf("bob deletes ann's: %d %v", r.Status, r.Body)
	}
	if r := a.do("DELETE", path, ann, nil); r.Status != 204 {
		t.Fatalf("delete: %d %v", r.Status, r.Body)
	}
	if n := count(ann); n != 0 {
		t.Fatalf("%d left", n)
	}
}
