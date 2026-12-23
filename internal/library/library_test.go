package library

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"central-station/internal/db"
	"central-station/internal/provider"
	"central-station/internal/rbac"
	"central-station/internal/store"
)

func saved(userID, sourceID, title string, at time.Time) *Playlist {
	p := From(userID, &provider.Playlist{
		Provider: "youtube", ID: sourceID, URL: "https://example.com/" + sourceID, Title: title,
		Tracks: []*provider.Track{{ID: "a"}, {ID: "b", ThumbnailURL: "https://example.com/b.jpg"}},
	})
	p.CreatedAt = at
	return p
}

func conformance(t *testing.T, s Store, ann, bob string) {
	t.Helper()
	ctx := context.Background()
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	if l, err := s.List(ctx, ann); err != nil || l == nil || len(l) != 0 {
		t.Fatalf("empty list: %v %v", l, err)
	}
	first, created, err := s.Save(ctx, saved(ann, "PL1", "One", t0))
	if err != nil || !created || first.TrackCount != 2 || first.ThumbnailURL != "https://example.com/b.jpg" {
		t.Fatalf("save: %+v %v %v", first, created, err)
	}
	if _, _, err := s.Save(ctx, saved(ann, "PL2", "Two", t0.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	// Two people can save the same playlist.
	if _, created, err := s.Save(ctx, saved(bob, "PL1", "One", t0)); err != nil || !created {
		t.Fatalf("bob: %v %v", created, err)
	}
	// Saving again updates the entry in place.
	again, created, err := s.Save(ctx, saved(ann, "PL1", "One, renamed", t0.Add(time.Hour)))
	if err != nil || created || again.ID != first.ID || again.Title != "One, renamed" || !again.CreatedAt.Equal(t0) {
		t.Fatalf("save again: %+v %v %v", again, created, err)
	}
	if err := s.Refresh(ctx, saved(ann, "PL2", "Two, renamed", t0)); err != nil {
		t.Fatal(err)
	}
	if err := s.Refresh(ctx, saved(ann, "PL3", "Never saved", t0)); err != nil {
		t.Fatal(err)
	}
	l, err := s.List(ctx, ann)
	if err != nil || len(l) != 2 || l[0].Title != "Two, renamed" || l[1].Title != "One, renamed" {
		t.Fatalf("newest first, refreshed: %+v %v", l, err)
	}
	if l, _ := s.List(ctx, bob); len(l) != 1 || l[0].Title != "One" {
		t.Fatalf("bob's copy changed: %+v", l)
	}

	for _, id := range []string{"nope", uuid.NewString()} {
		if err := s.Delete(ctx, ann, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("delete %s: %v", id, err)
		}
	}
	if err := s.Delete(ctx, bob, first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob deleted ann's playlist: %v", err)
	}
	if err := s.Delete(ctx, ann, first.ID); err != nil {
		t.Fatal(err)
	}

	for i := 1; i < MaxPerUser; i++ {
		if _, _, err := s.Save(ctx, saved(ann, fmt.Sprintf("fill-%d", i), "x", t0)); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.Save(ctx, saved(ann, "over", "x", t0)); !errors.Is(err, ErrFull) {
		t.Fatalf("over the cap: %v", err)
	}
	if _, created, err := s.Save(ctx, saved(ann, "PL2", "Two", t0)); err != nil || created {
		t.Fatalf("saving a kept one again when full: %v %v", created, err)
	}
}

func TestMemory(t *testing.T) { conformance(t, NewMemory(), uuid.NewString(), uuid.NewString()) }

func TestPostgres(t *testing.T) {
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	// Other packages empty the users table of the same database while this
	// runs, so work in a schema of our own.
	admin, err := db.Connect(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	if _, err := admin.Exec(ctx, `DROP SCHEMA IF EXISTS library_test CASCADE; CREATE SCHEMA library_test`); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", "library_test")
	u.RawQuery = q.Encode()
	pool, err := db.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	users := store.NewPostgres(pool)
	person := func(email string) string {
		p, err := users.Upsert(ctx, &store.User{Email: email, Name: email, Role: rbac.RoleCollaborator})
		if err != nil {
			t.Fatal(err)
		}
		return p.ID
	}
	ann := person("ann@example.com")
	s := NewPostgres(pool)
	conformance(t, s, ann, person("bob@example.com"))

	// Removing a person removes what they saved.
	if _, err := pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, ann); err != nil {
		t.Fatal(err)
	}
	if l, err := s.List(ctx, ann); err != nil || len(l) != 0 {
		t.Fatalf("left behind: %d %v", len(l), err)
	}
}
