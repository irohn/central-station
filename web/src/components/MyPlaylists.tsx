import { useCallback, useEffect, useState } from "react";
import { api, ApiError } from "../api";
import type { QueuedPlaylist, QueueState, SavedPlaylist } from "../types";
import { useZone } from "../zone";
import { ListMusic, Plus, Trash } from "./Icons";

/** How many playlists show before "Show all". */
const SHORT = 5;

function explain(e: unknown): string {
  if (!(e instanceof ApiError)) return String(e);
  switch (e.code) {
    case "not_a_playlist":
    case "invalid_url":
      return "That isn't a playlist link. Open the playlist on YouTube and copy its address (it contains list=…). Mixes can't be saved.";
    case "track_not_found":
      return "Can't open that playlist. It may be private, empty or deleted. If it's yours, set it to Unlisted on YouTube and try again.";
    default:
      return e.message;
  }
}

/** The signed-in person's saved playlists: paste a link once, queue it with one click. */
export function MyPlaylists({ onQueued }: { onQueued: (q: QueueState) => void }) {
  const { zapi } = useZone();
  const [lists, setLists] = useState<SavedPlaylist[] | null>(null);
  const [input, setInput] = useState("");
  /** What is in progress: "save" or a playlist id. */
  const [busy, setBusy] = useState<string | null>(null);
  const [showAll, setShowAll] = useState(false);
  const [msg, setMsg] = useState<{ ok?: string; error?: string } | null>(null);

  const load = useCallback(
    () => api<{ playlists: SavedPlaylist[] }>("GET", "/me/playlists").then((r) => setLists(r.playlists)),
    [],
  );
  useEffect(() => { load().catch((e) => setMsg({ error: explain(e) })); }, [load]);

  async function run(what: string, fn: () => Promise<string | null>) {
    setBusy(what);
    setMsg(null);
    try {
      const ok = await fn();
      if (ok) setMsg({ ok });
    } catch (e) {
      setMsg({ error: explain(e) });
    } finally {
      setBusy(null);
    }
  }

  const save = (e: React.FormEvent) => {
    e.preventDefault();
    const link = input.trim();
    if (!link) return;
    void run("save", async () => {
      const r = await api<{ playlist: SavedPlaylist; created: boolean }>("POST", "/me/playlists", { input: link });
      setInput("");
      await load();
      return r.created ? `Saved: ${r.playlist.title}` : `Already saved: ${r.playlist.title}`;
    });
  };
  const queue = (p: SavedPlaylist) => run(p.id, async () => {
    const r = await zapi<{ playlist?: QueuedPlaylist; queue: QueueState }>("POST", "/queue", { input: p.url });
    onQueued(r.queue);
    // Queueing reads the playlist again, so its title and count may be new.
    // It is queued either way: a failed reload is not worth an error.
    await load().catch(() => {});
    return `Queued: ${r.playlist?.title ?? p.title} (${r.playlist?.trackCount ?? p.trackCount} tracks)`;
  });
  const remove = (p: SavedPlaylist) => run(p.id, async () => {
    await api("DELETE", `/me/playlists/${p.id}`);
    setLists((l) => l?.filter((x) => x.id !== p.id) ?? null);
    return null;
  });

  const shown = showAll ? lists : lists?.slice(0, SHORT);

  return (
    <section className="card">
      <div className="queue-head">
        <h2>My playlists</h2>
        <form className="add-inline" onSubmit={save}>
          <input
            aria-label="Playlist link to save"
            placeholder="Paste a YouTube playlist link to keep…"
            value={input}
            onChange={(e) => setInput(e.target.value)}
            disabled={busy !== null}
            autoComplete="off"
            inputMode="url"
            enterKeyHint="done"
          />
          <button className="btn" type="submit" disabled={busy !== null || !input.trim()}>{busy === "save" ? "Saving…" : "Save"}</button>
        </form>
      </div>
      <div role="status">
        {msg?.ok && <p className="ok small">{msg.ok}</p>}
        {msg?.error && <p className="error small">{msg.error}</p>}
      </div>

      {lists?.length === 0 && (
        <p className="muted small">Save your public or unlisted YouTube playlists here, then queue them with one click. Only you see this list.</p>
      )}
      {!!shown?.length && (
        <ul className="queue">
          {shown.map((p) => (
            <li key={p.id} className="track-row saved-row">
              {p.thumbnailUrl ? <img className="thumb small" src={p.thumbnailUrl} alt="" /> : <ListMusic className="muted" />}
              <div className="track-meta">
                <a className="title" href={p.url} target="_blank" rel="noreferrer">{p.title}</a>
                <div className="muted small">{p.trackCount} {p.trackCount === 1 ? "track" : "tracks"}</div>
              </div>
              <div className="row actions">
                <button className="btn with-icon" type="button" disabled={busy !== null} aria-label={`Queue ${p.title}`} onClick={() => queue(p)}>
                  <Plus width={16} height={16} /> {busy === p.id ? "Working…" : "Queue"}
                </button>
                <button className="btn icon danger" type="button" disabled={busy !== null} title="Remove from my playlists" aria-label={`Remove ${p.title} from my playlists`} onClick={() => remove(p)}>
                  <Trash width={16} height={16} />
                </button>
              </div>
            </li>
          ))}
        </ul>
      )}
      {lists && lists.length > SHORT && (
        <button className="btn link" type="button" onClick={() => setShowAll((s) => !s)}>{showAll ? "Show fewer" : `Show all ${lists.length}`}</button>
      )}
    </section>
  );
}
