package playerd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"central-station/internal/player"
	"central-station/internal/queue"
)

// Version is reported to the API in the hello message.
var Version = "dev"

// Agent connects to the API and reconciles mpv with the desired state.
type Agent struct {
	APIURL string // e.g. http://api:8080
	Token  string
	Name   string
	Logger *slog.Logger
	MPV    *MPV
	// StartMPV creates a fresh mpv. It is used to recover from audio output
	// failures: once mpv's output has failed it will not open again in the
	// same process, so the retry restarts mpv.
	StartMPV func(ctx context.Context) (*MPV, error)
	// YTDL downloads the tracks mpv plays.
	YTDL *YTDL

	ProgressInterval time.Duration
	// DeviceRefresh is how often the output list is re-read from mpv, since
	// hot-plug events are not delivered by every backend. Default 6s.
	DeviceRefresh time.Duration
	// AudioArgs are passed to the second mpv used for announcements (--ao, --audio-device).
	AudioArgs []string
	// DefaultDevice is the node's configured output (MPV_AUDIO_DEVICE). It is
	// what "auto" resolves to, so a zone with no explicit choice keeps using
	// the device the node was set up with instead of mpv's own autoselect
	// (which has no usable default in ALSA mode inside a container).
	DefaultDevice string
	// TempDir holds downloaded announcement clips (default os.TempDir()).
	TempDir string

	// state owned by the run loop
	loadedItem *queue.Item
	stream     *Stream // the download behind loadedItem
	paused     bool
	volume     int // last level applied to mpv; -1 until the first state
	// requestedDevice is what the API asked for ("auto" = OS default);
	// devices is mpv's current list; deviceMissing is set when the request
	// could not be honoured and auto is in use instead.
	requestedDevice string
	devices         []player.AudioDevice
	deviceMissing   bool
	// outputFailed is set after mpv could not open the audio output; the
	// current item is retried on every device poll until it plays.
	outputFailed bool
	lastState    *player.DesiredState
	nextRetry    time.Time
	retryDelay   time.Duration
	broadcast    *player.BroadcastCommand
	bcQueue      []*player.BroadcastCommand
	bcDone       chan broadcastResult
}

type broadcastResult struct {
	id  string
	err error
}

// Run connects (and reconnects with backoff) until ctx is cancelled or mpv dies.
func (a *Agent) Run(ctx context.Context) error {
	if a.ProgressInterval == 0 {
		a.ProgressInterval = 2 * time.Second
	}
	if a.DeviceRefresh == 0 {
		a.DeviceRefresh = 6 * time.Second
	}
	a.volume = -1
	backoff := time.Second
	for {
		err := a.session(ctx)
		if ctx.Err() != nil {
			return nil
		}
		select {
		case <-a.MPV.Done():
			return errors.New("mpv exited")
		default:
		}
		a.Logger.Warn("api session ended; reconnecting", "err", err, "in", backoff)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return nil
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (a *Agent) wsURL() string {
	u := strings.TrimRight(a.APIURL, "/") + "/api/v1/player/ws"
	if strings.HasPrefix(u, "https://") {
		return "wss://" + strings.TrimPrefix(u, "https://")
	}
	return "ws://" + strings.TrimPrefix(u, "http://")
}

func (a *Agent) session(ctx context.Context) error {
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	c, res, err := websocket.Dial(dialCtx, a.wsURL(), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + a.Token}},
	})
	cancel()
	if err != nil {
		if res != nil {
			return errors.New("connect: HTTP " + res.Status)
		}
		return err
	}
	defer c.Close(websocket.StatusNormalClosure, "")
	a.Logger.Info("connected to api", "url", a.wsURL())

	sctx, stop := context.WithCancel(ctx)
	defer stop()

	send := func(m player.ClientMessage) {
		wctx, cancel := context.WithTimeout(sctx, 5*time.Second)
		defer cancel()
		if err := wsjson.Write(wctx, c, m); err != nil {
			a.Logger.Debug("ws write", "err", err)
		}
	}
	send(player.ClientMessage{Type: "hello", Name: a.Name, Version: Version})
	a.refreshDevices(sctx)
	send(a.devicesMessage(sctx))

	// Reader goroutine: desired states and announcements from the server.
	states := make(chan player.DesiredState, 8)
	broadcasts := make(chan *player.BroadcastCommand, 8)
	readErr := make(chan error, 1)
	go func() {
		for {
			var m player.ServerMessage
			if err := wsjson.Read(sctx, c, &m); err != nil {
				readErr <- err
				return
			}
			switch {
			case m.Type == "state" && m.State != nil:
				states <- *m.State
			case m.Type == "broadcast" && m.Broadcast != nil:
				broadcasts <- m.Broadcast
			}
		}
	}()
	if a.bcDone == nil {
		a.bcDone = make(chan broadcastResult, 4)
	}

	ticker := time.NewTicker(a.ProgressInterval)
	defer ticker.Stop()
	devTicker := time.NewTicker(a.DeviceRefresh)
	defer devTicker.Stop()

	for {
		select {
		case <-sctx.Done():
			return sctx.Err()
		case err := <-readErr:
			return err
		case <-a.MPV.Done():
			return errors.New("mpv exited")
		case st := <-states:
			a.reconcile(sctx, st)
		case b := <-broadcasts:
			a.bcQueue = append(a.bcQueue, b)
			a.startBroadcast(sctx)
		case res := <-a.bcDone:
			if a.broadcast != nil && a.broadcast.ID == res.id {
				a.broadcast = nil
				// Restore the music level.
				if err := a.MPV.SetVolume(sctx, a.volume); err != nil {
					a.Logger.Warn("restore volume", "err", err)
				}
				msg := player.ClientMessage{Type: "broadcast_ended", BroadcastID: res.id, Reason: "done"}
				if res.err != nil {
					a.Logger.Error("broadcast failed", "id", res.id, "err", res.err)
					msg.Reason, msg.Error = "error", res.err.Error()
				} else {
					a.Logger.Info("broadcast finished", "id", res.id)
				}
				send(msg)
			}
			a.startBroadcast(sctx)
		case ev := <-a.MPV.Events:
			if msg, ok := a.handleMPVEvent(ev); ok {
				send(msg)
			}
			if ev.Event == "property-change" && ev.Name == "current-ao" && a.outputFailed {
				var ao string
				if json.Unmarshal(ev.Data, &ao) == nil && ao != "" {
					a.outputFailed = false
					a.retryDelay = 0
					a.Logger.Info("audio output is back", "ao", ao)
					send(player.ClientMessage{Type: "output_ok"})
					send(a.devicesMessage(sctx))
				}
			}
			if ev.Event == "property-change" && (ev.Name == "audio-device-list" || ev.Name == "audio-device") {
				if ev.Name == "audio-device-list" {
					a.refreshDevices(sctx)
					a.applyDevice(sctx) // a missing device may have (re)appeared
				}
				send(a.devicesMessage(sctx))
			}
		case <-devTicker.C:
			// Poll for plugged/unplugged outputs; some backends never emit hot-plug events.
			before := append([]player.AudioDevice(nil), a.devices...)
			a.refreshDevices(sctx)
			if !devicesEqual(before, a.devices) {
				a.Logger.Info("audio devices changed", "count", len(a.devices))
				a.applyDevice(sctx)
				send(a.devicesMessage(sctx))
			}
			if a.outputFailed && a.lastState != nil && a.lastState.Current != nil && a.loadedItem == nil && !time.Now().Before(a.nextRetry) {
				// Retry the current item with a fresh mpv; success shows up as
				// current-ao becoming set. Back off up to a minute between tries.
				if a.retryDelay == 0 {
					a.retryDelay = a.DeviceRefresh
				}
				a.nextRetry = time.Now().Add(a.retryDelay)
				if a.retryDelay < time.Minute {
					a.retryDelay *= 2
				}
				a.Logger.Info("retrying playback after audio output failure", "nextRetryIn", a.retryDelay)
				if err := a.restartMPV(sctx); err != nil {
					a.Logger.Error("restart mpv", "err", err)
					continue
				}
				a.refreshDevices(sctx)
				a.reconcile(sctx, *a.lastState)
			}
		case <-ticker.C:
			if a.loadedItem != nil {
				send(player.ClientMessage{
					Type:     "progress",
					ItemID:   a.loadedItem.ID,
					Position: a.MPV.GetFloat(sctx, "time-pos"),
					Duration: a.duration(sctx),
				})
			} else {
				// Heartbeat so the server's read deadline is not hit while idle.
				send(player.ClientMessage{Type: "progress"})
			}
		}
	}
}

// duration is the loaded track's length: yt-dlp's, or else mpv's. For a
// segmented stream mpv only knows how much has arrived so far.
func (a *Agent) duration(ctx context.Context) float64 {
	if d := a.stream.Duration(); d > 0 {
		return d
	}
	return a.MPV.GetFloat(ctx, "duration")
}

// refreshDevices re-reads mpv's output list.
func (a *Agent) refreshDevices(ctx context.Context) {
	list, err := a.MPV.Devices(ctx)
	if err != nil {
		a.Logger.Warn("list audio devices", "err", err)
		return
	}
	a.devices = filterDevices(list)
}

// filterDevices keeps real outputs from mpv's list: entries like "auto" and
// bare backend names ("alsa", "jack", "sdl": the backend's own default) are
// dropped because "auto" already covers them.
func filterDevices(list []AudioDevice) []player.AudioDevice {
	out := make([]player.AudioDevice, 0, len(list))
	for _, d := range list {
		if d.Name == player.AutoDevice || !strings.Contains(d.Name, "/") {
			continue
		}
		out = append(out, player.AudioDevice{ID: d.Name, Name: d.Description})
	}
	return out
}

func devicesEqual(a, b []player.AudioDevice) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// devicesMessage reports the outputs and which one is in use.
func (a *Agent) devicesMessage(ctx context.Context) player.ClientMessage {
	active := a.MPV.GetString(ctx, "audio-device")
	if active == "" {
		active = player.AutoDevice
	}
	return player.ClientMessage{Type: "devices", Devices: append([]player.AudioDevice(nil), a.devices...), ActiveDevice: active, DeviceMissing: a.deviceMissing}
}

// chooseDevice decides what to hand mpv for a requested output: the request
// itself when it is auto or present in devices, otherwise auto with missing=true.
func chooseDevice(requested string, devices []player.AudioDevice) (id string, missing bool) {
	if requested == "" || requested == player.AutoDevice {
		return player.AutoDevice, false
	}
	for _, d := range devices {
		if d.ID == requested {
			return requested, false
		}
	}
	return player.AutoDevice, true
}

// resolveTarget maps the chosen output id to what mpv should be given:
// "auto" becomes the node's configured default device when there is one.
func (a *Agent) resolveTarget(id string) string {
	if id == player.AutoDevice && a.DefaultDevice != "" {
		return a.DefaultDevice
	}
	return id
}

// applyDevice makes mpv use the requested output (or the default when it is absent).
func (a *Agent) applyDevice(ctx context.Context) {
	id, missing := chooseDevice(a.requestedDevice, a.devices)
	target := a.resolveTarget(id)
	current := a.MPV.GetString(ctx, "audio-device")
	if current == "" {
		current = player.AutoDevice
	}
	if missing && !a.deviceMissing {
		a.Logger.Warn("requested audio device not found; using the default output", "device", a.requestedDevice, "default", target)
	}
	a.deviceMissing = missing
	if current == target {
		return
	}
	if err := a.MPV.SetAudioDevice(ctx, target); err != nil {
		a.Logger.Error("set audio device", "device", target, "err", err)
		return
	}
	a.Logger.Info("audio device", "device", target)
}

// broadcastAudioArgs are the output flags for the announcement mpv: the
// configured defaults plus the selected device, if any.
func (a *Agent) broadcastAudioArgs() []string {
	args := append([]string(nil), a.AudioArgs...)
	if id, missing := chooseDevice(a.requestedDevice, a.devices); !missing && id != player.AutoDevice {
		args = append(args, "--audio-device="+id)
	}
	return args
}

// restartMPV replaces the mpv process (see StartMPV) and resets the local
// playback state so the next reconcile re-applies volume, device and track.
func (a *Agent) restartMPV(ctx context.Context) error {
	if a.StartMPV == nil {
		return errors.New("no StartMPV configured")
	}
	old := a.MPV
	fresh, err := a.StartMPV(ctx)
	if err != nil {
		return err
	}
	a.MPV = fresh
	a.loadedItem = nil
	a.paused = false
	a.volume = -1
	a.requestedDevice = "" // force applyDevice on the next reconcile
	if old != nil {
		go old.Close()
	}
	return nil
}

// isOutputError reports whether an mpv end-file error means the audio output
// could not be opened (as opposed to the track being unplayable).
func isOutputError(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "audio output") || strings.Contains(m, "audio device")
}

// reconcile makes mpv match the desired state.
func (a *Agent) reconcile(ctx context.Context, st player.DesiredState) {
	cp := st
	a.lastState = &cp
	if dev := st.AudioDevice; dev == "" {
		dev = player.AutoDevice
		if dev != a.requestedDevice {
			a.requestedDevice = dev
			a.applyDevice(ctx)
		}
	} else if dev != a.requestedDevice {
		a.requestedDevice = dev
		a.applyDevice(ctx)
	}
	if st.Volume >= 0 && st.Volume <= 100 && st.Volume != a.volume {
		a.volume = st.Volume
		if a.broadcast == nil { // while announcing, the ducked level stays until it ends
			if err := a.MPV.SetVolume(ctx, st.Volume); err != nil {
				a.Logger.Warn("set volume", "err", err)
			} else {
				a.Logger.Info("volume", "level", st.Volume)
			}
		}
	}
	switch {
	case st.Current == nil:
		if a.loadedItem != nil {
			a.Logger.Info("stopping", "item", a.loadedItem.ID)
			if err := a.MPV.Stop(ctx); err != nil {
				a.Logger.Warn("stop", "err", err)
			}
			a.loadedItem = nil
		}
		return
	case a.loadedItem == nil || a.loadedItem.ID != st.Current.ID:
		a.Logger.Info("loading", "item", st.Current.ID, "title", st.Current.Track.Title, "url", st.Current.Track.URL)
		a.stream = a.YTDL.Open(st.Current.Track.URL)
		if err := a.MPV.LoadURL(ctx, a.stream.URL); err != nil {
			a.Logger.Error("loadfile", "err", err)
		}
		a.loadedItem = st.Current
		a.paused = false
	}
	wantPause := st.Status == queue.StatusPaused
	if wantPause != a.paused {
		if err := a.MPV.SetPause(ctx, wantPause); err != nil {
			a.Logger.Warn("set pause", "err", err)
		} else {
			a.paused = wantPause
		}
	}
}

// startBroadcast plays the next queued announcement if none is playing:
// duck the music, then run a second mpv in the background.
func (a *Agent) startBroadcast(ctx context.Context) {
	if a.broadcast != nil || len(a.bcQueue) == 0 {
		return
	}
	b := a.bcQueue[0]
	a.bcQueue = a.bcQueue[1:]
	a.broadcast = b
	duck := a.volume * b.DuckPercent / 100
	if err := a.MPV.SetVolume(ctx, duck); err != nil {
		a.Logger.Warn("duck volume", "err", err)
	}
	a.Logger.Info("broadcast starting", "id", b.ID, "loops", b.Loops, "chime", b.ChimeURL != "")
	go func() {
		a.bcDone <- broadcastResult{id: b.ID, err: a.playBroadcast(ctx, b)}
	}()
}

// playBroadcast downloads the audio and plays chime + clip×loops to completion.
func (a *Agent) playBroadcast(ctx context.Context, b *player.BroadcastCommand) error {
	dir := a.TempDir
	if dir == "" {
		dir = os.TempDir()
	}
	var files []string
	cleanup := func() {
		for _, f := range files {
			os.Remove(f)
		}
	}
	defer cleanup()
	var args []string
	if b.ChimeURL != "" {
		f, err := a.download(ctx, b.ChimeURL, filepath.Join(dir, "chime-"+b.ID))
		if err != nil {
			return fmt.Errorf("chime: %w", err)
		}
		files = append(files, f)
		args = append(args, f)
	}
	clip, err := a.download(ctx, b.ClipURL, filepath.Join(dir, "clip-"+b.ID))
	if err != nil {
		return fmt.Errorf("clip: %w", err)
	}
	files = append(files, clip)
	loops := b.Loops
	if loops < 1 {
		loops = 1
	}
	for i := 0; i < loops; i++ {
		args = append(args, clip)
	}
	cmdArgs := append([]string{"--no-video", "--no-config", "--no-terminal", "--really-quiet", "--volume=100", "--keep-open=no"}, a.broadcastAudioArgs()...)
	cmdArgs = append(cmdArgs, args...)
	cmd := exec.CommandContext(ctx, "mpv", cmdArgs...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mpv: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// download fetches an API path with the player token into base+ext.
func (a *Agent) download(ctx context.Context, path, base string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(a.APIURL, "/")+path, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+a.Token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", res.StatusCode)
	}
	ext := map[string]string{"audio/mp4": ".m4a", "audio/aac": ".aac", "audio/webm": ".webm", "audio/ogg": ".ogg", "audio/opus": ".opus", "audio/wav": ".wav", "audio/mpeg": ".mp3"}[strings.SplitN(res.Header.Get("Content-Type"), ";", 2)[0]]
	if ext == "" {
		ext = ".bin"
	}
	name := base + ext
	f, err := os.Create(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := io.Copy(f, io.LimitReader(res.Body, 20<<20)); err != nil {
		return "", err
	}
	return name, nil
}

// trackFailed drops the loaded item and reports it as unplayable.
func (a *Agent) trackFailed(msg string) player.ClientMessage {
	id := a.loadedItem.ID
	a.loadedItem = nil
	a.Logger.Error("playback error", "item", id, "err", msg)
	return player.ClientMessage{Type: "ended", ItemID: id, Reason: "error", Error: msg}
}

// handleMPVEvent converts mpv events into protocol messages.
func (a *Agent) handleMPVEvent(ev MPVEvent) (player.ClientMessage, bool) {
	switch ev.Event {
	case "end-file":
		if a.loadedItem == nil {
			return player.ClientMessage{}, false
		}
		switch ev.Reason {
		case "eof":
			if err := a.stream.Err(); err != nil {
				return a.trackFailed(err.Error()), true // the download broke off part-way
			}
			a.Logger.Info("finished", "item", a.loadedItem.ID)
			id := a.loadedItem.ID
			a.loadedItem = nil
			return player.ClientMessage{Type: "ended", ItemID: id, Reason: "eof"}, true
		case "error":
			msg := ev.FileErr
			if msg == "" {
				msg = "mpv could not play this item"
			}
			if isOutputError(msg) {
				id := a.loadedItem.ID
				a.loadedItem = nil
				if !a.outputFailed {
					a.Logger.Error("audio output unavailable; holding playback", "item", id, "err", msg)
				}
				a.outputFailed = true
				return player.ClientMessage{Type: "output_error", ItemID: id, Error: msg + " (device unplugged or no sound server?)"}, true
			}
			if err := a.stream.Err(); err != nil {
				msg = err.Error() // the cause; mpv only knows the open failed
			}
			return a.trackFailed(msg), true
		}
		// "stop" / "redirect" / "quit": caused by us, ignore.
	case "property-change":
		if ev.Name == "pause" {
			var p bool
			if json.Unmarshal(ev.Data, &p) == nil {
				a.paused = p
			}
		}
	}
	return player.ClientMessage{}, false
}
