package nzbd

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/pjunod/monarr/internal/ports"
)

// Subscribe implements ports.Subscriber over nzbd's `GET /api/v1/events`
// SSE stream.
//
// Written against a raw HTTP client rather than an EventSource library for
// one blunt reason: the stream needs an `Authorization` header, and the
// EventSource standard has no way to set one. The protocol is small enough
// that the parser below is shorter than the shim would be.
//
// The contract this implements (nzbd/docs/INTEGRATION_PLAN.md §N2):
//
//   - Every engine frame carries `id: <boot>-<seq>`. It is opaque — echo
//     it back verbatim in `Last-Event-ID` and the daemon replays exactly
//     what was missed.
//   - `event: reset` means the gap could not be covered (away longer than
//     the daemon's buffer, or it restarted). Poll before trusting the
//     stream again.
//   - `event: lagged` means events were dropped. Same remedy.
//   - `tick`, `hb` and `log` are the stream's own views, carry no id, and
//     are not resumable. Only `tick` is used here, for progress.
//
// Reconnection is internal and indefinite: a subscriber that gives up
// after N tries turns a nzbd restart into "push silently stopped working",
// which is the failure mode this whole channel exists to remove.
func (c *Client) Subscribe(ctx context.Context) (<-chan ports.ClientEvent, error) {
	return c.SubscribeWithConnection(ctx, func(error) {})
}

func (c *Client) SubscribeWithConnection(ctx context.Context, connection func(error)) (<-chan ports.ClientEvent, error) {
	out := make(chan ports.ClientEvent, 64)
	go func() {
		defer close(out)
		var lastID string
		var reconnect bool
		backoff := time.Second
		for {
			if ctx.Err() != nil {
				return
			}
			started := time.Now()
			resumed, err := c.stream(ctx, lastID, reconnect, out, connection)
			if resumed != lastID || time.Since(started) >= 30*time.Second {
				backoff = time.Second
			}
			if resumed != "" {
				lastID = resumed
			}
			if ctx.Err() != nil {
				return
			}
			connection(err)
			reconnect = err != nil
			select {
			case <-ctx.Done():
				return
			case <-time.After(jitter(backoff)):
			}
			// 1s → 60s. Fast enough that a daemon restart is invisible,
			// slow enough that a daemon that is down does not get hammered
			// by every Monarr on the network.
			if backoff < 60*time.Second {
				backoff *= 2
			}
		}
	}()
	return out, nil
}

// jitter spreads reconnects so several clients recovering from the same
// outage do not retry in lockstep.
func jitter(d time.Duration) time.Duration {
	return d/2 + time.Duration(rand.Int63n(int64(d/2)+1)) //nolint:gosec // spread, not secrecy
}

// stream holds one connection open, translating frames until it ends.
// Returns the last event id seen (for resuming) and the error that ended
// it, if any.
func (c *Client) stream(ctx context.Context, lastID string, reconnect bool, out chan<- ports.ClientEvent, connection func(error)) (string, error) {
	const idleTimeout = 45 * time.Second
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle := time.AfterFunc(idleTimeout, cancel)
	defer idle.Stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(c.cfg.URL, "/")+"/api/v1/events", nil)
	if err != nil {
		return lastID, err
	}
	c.authorize(req)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("X-Nzbd-Client", clientHeader())
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}

	// The idle timer tracks heartbeats without imposing a maximum lifetime
	// on a healthy stream.
	resp, err := (&http.Client{}).Do(req) //nolint:bodyclose // closed below
	if err != nil {
		return lastID, fmt.Errorf("nzbd: events: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return lastID, fmt.Errorf("nzbd: events: unexpected status %d", resp.StatusCode)
	}
	idle.Reset(idleTimeout)
	connection(nil)
	if reconnect {
		// Reconcile once Runner is reachable again. Reading history while
		// the connection is still down can leave a gap until the next poll.
		select {
		case out <- ports.ClientEvent{Kind: ports.EventReset}:
		case <-ctx.Done():
			return lastID, ctx.Err()
		}
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20) // a tick frame carries the whole queue
	var id, name string
	var data strings.Builder
	for sc.Scan() {
		idle.Reset(idleTimeout)
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" { // end of frame
			if name != "" {
				if id != "" {
					lastID = id
				}
				for _, ev := range translate(name, data.String(), id) {
					select {
					case out <- ev:
					case <-ctx.Done():
						return lastID, nil
					}
				}
			}
			id, name = "", ""
			data.Reset()
			continue
		}
		field, value, found := strings.Cut(line, ":")
		if !found {
			continue // a comment keep-alive
		}
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "id":
			id = value
		case "event":
			name = value
		case "data":
			// The SSE spec concatenates repeated data: lines with a
			// newline. nzbd sends one line today, but a parser that
			// overwrites would silently keep only the LAST fragment of a
			// wrapped payload — decoding garbage rather than failing.
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(value)
		}
	}
	if err := sc.Err(); err != nil {
		return lastID, fmt.Errorf("nzbd: events: %w", err)
	}
	return lastID, io.EOF // the daemon closed the stream; reconnect
}

// translate turns one nzbd frame into zero or more Monarr events.
//
// Zero for the frames that carry no decision (`hb`, `log`, and any event
// about the queue as a whole). One for the rest. A `tick` carries the
// entire queue, so it fans out into a progress event per job.
func translate(name, data, id string) []ports.ClientEvent {
	seq := seqOf(id)
	switch name {
	case "reset", "lagged":
		// Both mean "you may have missed something". The consumer's job
		// is identical either way: reconcile by polling.
		return []ports.ClientEvent{{Kind: ports.EventReset, Seq: seq}}

	case "job_control_changed":
		var f struct {
			Job     int64                  `json:"job"`
			Control *ports.DownloadControl `json:"control"`
		}
		if json.Unmarshal([]byte(data), &f) != nil || f.Control == nil {
			return nil
		}
		state := ports.StateDownloading
		if f.Control.Held() {
			state = ports.StateQueued
		}
		st := ports.DownloadStatus{Handle: handleOf(f.Job), State: state, Control: f.Control, Message: f.Control.Message, Stage: f.Control.Stage}
		if f.Control.Held() {
			st.OperationalState = "held"
		}
		return []ports.ClientEvent{{Handle: handleOf(f.Job), Kind: ports.EventProgress, Seq: seq, Status: st, Fact: statusFact(st, seq)}}

	case "job_status_changed":
		ev, ok := statusChangedFact([]byte(data), seq)
		if !ok {
			return nil
		}
		return []ports.ClientEvent{ev}

	case "job_publication_ready":
		f, ok := publicationReadyFact([]byte(data), seq)
		if !ok {
			return nil
		}
		return []ports.ClientEvent{{Handle: f.Handle, Kind: ports.EventStage, Seq: seq, Fact: &f,
			Status: ports.DownloadStatus{Handle: f.Handle, Transfer: f.Transfer, State: ports.StateFailed}}}

	case "job_pp_stage":
		var f struct {
			Job   int64  `json:"job"`
			Name  string `json:"name"`
			Stage string `json:"stage"`
		}
		if json.Unmarshal([]byte(data), &f) != nil {
			return nil
		}
		st := ports.DownloadStatus{
			Handle: handleOf(f.Job), Name: f.Name,
			State:   ports.StateDownloading,
			Message: "post-processing: " + strings.ReplaceAll(f.Stage, "_", " "),
			Stage:   f.Stage,
		}
		fact := statusFact(st, seq)
		fact.ProgressOnly = true
		return []ports.ClientEvent{{
			Handle: handleOf(f.Job), Kind: ports.EventStage, Seq: seq,
			Stage: f.Stage, Status: st, Fact: fact,
		}}

	case "job_pp_finished":
		var f struct {
			Control *ports.DownloadControl `json:"control"`
			Job     int64                  `json:"job"`
			Name    string                 `json:"name"`
			Params  [][2]string            `json:"params"`
		}
		if json.Unmarshal([]byte(data), &f) != nil {
			return nil
		}
		// This is the event the whole integration is for: post-processing
		// is done, the history row is already written, and the publication
		// is attached. It is the difference between importing now and
		// importing up to 30 seconds from now. The terminal is the typed
		// one; an event without it (or a completion without its
		// publication) is not actionable and the ordered history reader
		// delivers the terminal instead.
		fact, ok := ppFinishedFact([]byte(data), seq)
		if !ok {
			return nil
		}
		st := statusOfTerminal(f.Job, f.Name, f.Params, f.Control, *fact.Terminal)
		kind := ports.EventCompleted
		switch st.State {
		case ports.StateCompleted:
		default:
			kind = ports.EventFailed
		}
		return []ports.ClientEvent{{Handle: st.Handle, Kind: kind, Seq: seq, Status: st, Fact: &fact}}

	case "job_deleted":
		var f struct {
			Job int64 `json:"job"`
		}
		if json.Unmarshal([]byte(data), &f) != nil {
			return nil
		}
		// The same mapping the history path uses, on purpose. This branch
		// used to produce a plain StateFailed with no Blameless, so which of
		// the two channels delivered a deletion decided whether the release
		// got blocklisted — push banned it, poll did not. Two channels for
		// one fact must not disagree about what the fact means.
		return []ports.ClientEvent{{
			Handle: handleOf(f.Job), Kind: ports.EventRemoved, Seq: seq,
			Status: ports.DownloadStatus{
				Handle: handleOf(f.Job), State: ports.StateRemoved,
				Message: "removed in nzbd", Blameless: true,
			},
		}}

	case "tick":
		// The 1 Hz read model. Progress only — `job_finished` fires when
		// the DOWNLOAD ends, before post-processing, so treating anything
		// here as completion would import a folder that is still being
		// unpacked.
		var f struct {
			Jobs []job `json:"jobs"`
		}
		if json.Unmarshal([]byte(data), &f) != nil {
			return nil
		}
		evs := make([]ports.ClientEvent, 0, len(f.Jobs))
		for _, j := range f.Jobs {
			// job_pp_finished owns the terminal transition. A later queue tick
			// can still carry the finalized row until nzbd retires it; emitting
			// progress for that row would move downloaded/imported backward.
			if j.downloadComplete() && (j.Ready || j.PPDone) {
				continue
			}
			state, msg, stage := j.state()
			if state == ports.StateCompleted {
				continue // not ours to declare; wait for job_pp_finished
			}
			progress := 0.0
			if j.SizeBytes > 0 {
				progress = float64(j.DownloadedBytes) / float64(j.SizeBytes)
			}
			st := ports.DownloadStatus{
				Control: j.Control,
				Handle:  handleOf(j.ID), Name: j.Name, State: state,
				Transfer: paramValue(j.Params, TransferParam),
				Progress: progress, Message: msg, Stage: stage,
			}
			if state == ports.StateFailed {
				continue // the terminal arrives on job_pp_finished
			}
			if j.StatusProjected == "held" {
				st.OperationalState = "held"
			}
			fact := statusFact(st, seq)
			fact.ProgressOnly = j.Control == nil && j.StatusProjected == ""
			evs = append(evs, ports.ClientEvent{
				Handle: handleOf(j.ID), Kind: ports.EventProgress, Seq: seq,
				Status: st, Fact: fact,
			})
		}
		return evs
	}
	return nil
}

func handleOf(id int64) ports.Handle { return ports.Handle(strconv.FormatInt(id, 10)) }

// seqOf pulls the sequence half out of an `<boot>-<seq>` event id. The id
// is opaque for resuming; the seq is only for saying which event a trace
// entry came from.
func seqOf(id string) uint64 {
	_, s, found := strings.Cut(id, "-")
	if !found {
		return 0
	}
	n, _ := strconv.ParseUint(s, 10, 64)
	return n
}
