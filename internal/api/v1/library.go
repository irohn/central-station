package v1

import (
	"errors"
	"net/http"

	"central-station/internal/auth"
	"central-station/internal/httpx"
	"central-station/internal/library"
)

// GET /me/playlists  (the caller's saved playlists, newest first)
func (a *api) listSavedPlaylists(w http.ResponseWriter, r *http.Request) error {
	lists, err := a.Library.List(r.Context(), auth.MustUser(r).ID)
	if err != nil {
		return err
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"playlists": lists})
	return nil
}

// POST /me/playlists  {"input": "https://www.youtube.com/playlist?list=..."}
//
// Answers 201, or 200 with the refreshed entry when it was already saved.
func (a *api) savePlaylist(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Input string `json:"input"`
	}
	if err := httpx.Decode(r, &body, false); err != nil {
		return err
	}
	pl, err := a.Providers.ResolvePlaylist(r.Context(), body.Input)
	if err != nil {
		return providerError(err)
	}
	saved, created, err := a.Library.Save(r.Context(), library.From(auth.MustUser(r).ID, pl))
	if errors.Is(err, library.ErrFull) {
		return httpx.NewError(http.StatusConflict, "library_full", "you can save up to %d playlists; remove one first", library.MaxPerUser)
	}
	if err != nil {
		return err
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	httpx.JSON(w, status, map[string]any{"playlist": saved, "created": created})
	return nil
}

// DELETE /me/playlists/{id}  (only the caller's own)
func (a *api) deleteSavedPlaylist(w http.ResponseWriter, r *http.Request) error {
	err := a.Library.Delete(r.Context(), auth.MustUser(r).ID, r.PathValue("id"))
	if errors.Is(err, library.ErrNotFound) {
		return httpx.NotFound("playlist_not_found", "saved playlist not found")
	}
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
