package nzbd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/pjunod/monarr/internal/ports"
)

// Scheduler priority after admission (ports.JobPrioritizer): Runner's
// existing `GET /api/v1/jobs/{id}` reports a queued job's priority and
// `PUT /api/v1/jobs/{id}/priority` changes it. Binge plans use both (ADR 0033
// §9): the read is how Curator sees that a person changed a job's priority by
// hand, so it never overwrites one.

var _ ports.JobPrioritizer = (*Client)(nil)

func jobID(h ports.Handle) (int64, error) {
	id, err := strconv.ParseInt(string(h), 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("nzbd: bad handle %q", h)
	}
	return id, nil
}

func notFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

// JobPriority reads a queued job's scheduler priority. found is false when
// the job has left the queue.
func (c *Client) JobPriority(ctx context.Context, h ports.Handle) (int, bool, error) {
	id, err := jobID(h)
	if err != nil {
		return 0, false, err
	}
	var out struct {
		Priority *int `json:"priority"`
	}
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/jobs/%d", id), &out); err != nil {
		if notFound(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	if out.Priority == nil {
		return 0, false, fmt.Errorf("nzbd: job %d reported no priority", id)
	}
	return *out.Priority, true, nil
}

// SetJobPriority changes a queued job's scheduler priority. A job that has
// left the queue meanwhile is not an error: there is nothing left to order.
func (c *Client) SetJobPriority(ctx context.Context, h ports.Handle, priority int) error {
	id, err := jobID(h)
	if err != nil {
		return err
	}
	body, err := json.Marshal(struct {
		Priority int `json:"priority"`
	}{priority})
	if err != nil {
		return err
	}
	var out struct {
		OK bool `json:"ok"`
	}
	err = c.doBody(ctx, http.MethodPut, fmt.Sprintf("/api/v1/jobs/%d/priority", id), bytes.NewReader(body), &out)
	if notFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !out.OK {
		return fmt.Errorf("nzbd: priority change for job %d was not acknowledged", id)
	}
	return nil
}
