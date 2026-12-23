package library

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Postgres stores saved playlists in the saved_playlists table.
type Postgres struct{ pool *pgxpool.Pool }

// NewPostgres wraps a connection pool.
func NewPostgres(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const cols = `id, user_id, provider, source_id, url, title, thumbnail_url, track_count, created_at`

func scan(row pgx.Row) (*Playlist, error) {
	p := &Playlist{}
	err := row.Scan(&p.ID, &p.UserID, &p.Provider, &p.SourceID, &p.URL, &p.Title, &p.ThumbnailURL, &p.TrackCount, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return p, err
}

func (s *Postgres) List(ctx context.Context, userID string) ([]*Playlist, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+cols+` FROM saved_playlists WHERE user_id = $1 ORDER BY created_at DESC, id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Playlist{}
	for rows.Next() {
		p, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

const refreshSQL = `UPDATE saved_playlists SET title = $4, thumbnail_url = $5, track_count = $6
	WHERE user_id = $1 AND provider = $2 AND source_id = $3`

func (s *Postgres) Save(ctx context.Context, p *Playlist) (saved *Playlist, created bool, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// One save at a time per person, so the cap and the uniqueness hold.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, p.UserID); err != nil {
			return err
		}
		var err error
		saved, err = scan(tx.QueryRow(ctx, refreshSQL+` RETURNING `+cols, p.UserID, p.Provider, p.SourceID, p.Title, p.ThumbnailURL, p.TrackCount))
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM saved_playlists WHERE user_id = $1`, p.UserID).Scan(&n); err != nil {
			return err
		}
		if n >= MaxPerUser {
			return ErrFull
		}
		created = true
		saved, err = scan(tx.QueryRow(ctx, `INSERT INTO saved_playlists (`+cols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING `+cols,
			p.ID, p.UserID, p.Provider, p.SourceID, p.URL, p.Title, p.ThumbnailURL, p.TrackCount, p.CreatedAt))
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return saved, created, nil
}

func (s *Postgres) Refresh(ctx context.Context, p *Playlist) error {
	_, err := s.pool.Exec(ctx, refreshSQL, p.UserID, p.Provider, p.SourceID, p.Title, p.ThumbnailURL, p.TrackCount)
	return err
}

func (s *Postgres) Delete(ctx context.Context, userID, id string) error {
	if uuid.Validate(id) != nil {
		return ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM saved_playlists WHERE id = $1 AND user_id = $2`, id, userID)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}
