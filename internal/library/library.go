// Package library keeps each person's saved playlists.
package library

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"

	"central-station/internal/provider"
)

// MaxPerUser caps how many playlists one person can save.
const MaxPerUser = 100

var (
	ErrNotFound = errors.New("saved playlist not found")
	ErrFull     = errors.New("too many saved playlists")
)

// Playlist is a playlist one person saved.
type Playlist struct {
	ID           string    `json:"id"`
	UserID       string    `json:"-"`
	Provider     string    `json:"provider"`
	SourceID     string    `json:"sourceId"`
	URL          string    `json:"url"`
	Title        string    `json:"title"`
	ThumbnailURL string    `json:"thumbnailUrl,omitempty"`
	TrackCount   int       `json:"trackCount"`
	CreatedAt    time.Time `json:"createdAt"`
}

// From describes a resolved playlist as saved by userID.
func From(userID string, pl *provider.Playlist) *Playlist {
	p := &Playlist{
		ID: uuid.NewString(), UserID: userID, Provider: pl.Provider, SourceID: pl.ID,
		URL: pl.URL, Title: pl.Title, TrackCount: len(pl.Tracks), CreatedAt: time.Now().UTC(),
	}
	for _, t := range pl.Tracks {
		if t.ThumbnailURL != "" {
			p.ThumbnailURL = t.ThumbnailURL
			break
		}
	}
	return p
}

// Store persists saved playlists. Every call is scoped to one person.
type Store interface {
	// List returns the person's playlists, newest first.
	List(ctx context.Context, userID string) ([]*Playlist, error)
	// Save adds p, or updates the title, thumbnail and count when the person
	// already has that playlist. It returns what is stored and whether it is
	// new, or ErrFull at MaxPerUser.
	Save(ctx context.Context, p *Playlist) (saved *Playlist, created bool, err error)
	// Refresh updates the title, thumbnail and count if the person has saved
	// that playlist, and does nothing otherwise.
	Refresh(ctx context.Context, p *Playlist) error
	// Delete removes one of the person's playlists, or returns ErrNotFound.
	Delete(ctx context.Context, userID, id string) error
}

// Memory is a Store that is lost on restart.
type Memory struct {
	mu    sync.Mutex
	lists []*Playlist
}

// NewMemory returns an empty Memory.
func NewMemory() *Memory { return &Memory{} }

func (m *Memory) List(_ context.Context, userID string) ([]*Playlist, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []*Playlist{}
	for _, p := range m.lists {
		if p.UserID == userID {
			cp := *p
			out = append(out, &cp)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// refresh updates the stored copy of p and returns it, or nil. m.mu is held.
func (m *Memory) refresh(p *Playlist) *Playlist {
	for _, x := range m.lists {
		if x.UserID == p.UserID && x.Provider == p.Provider && x.SourceID == p.SourceID {
			x.Title, x.ThumbnailURL, x.TrackCount = p.Title, p.ThumbnailURL, p.TrackCount
			cp := *x
			return &cp
		}
	}
	return nil
}

func (m *Memory) Save(_ context.Context, p *Playlist) (*Playlist, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if x := m.refresh(p); x != nil {
		return x, false, nil
	}
	n := 0
	for _, x := range m.lists {
		if x.UserID == p.UserID {
			n++
		}
	}
	if n >= MaxPerUser {
		return nil, false, ErrFull
	}
	stored, out := *p, *p
	m.lists = append(m.lists, &stored)
	return &out, true, nil
}

func (m *Memory) Refresh(_ context.Context, p *Playlist) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refresh(p)
	return nil
}

func (m *Memory) Delete(_ context.Context, userID, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, p := range m.lists {
		if p.ID == id && p.UserID == userID {
			m.lists = append(m.lists[:i], m.lists[i+1:]...)
			return nil
		}
	}
	return ErrNotFound
}
