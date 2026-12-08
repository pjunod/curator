package notify

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// SystemIO implements ports.SystemIOSource: Cinema's GET /api/v1/system/io,
// the same shape Curator publishes (ADR 0032). The body is returned as read;
// the caller decodes it. Bounded to 5 s: a slow Cinema is reported as
// unknown, never waited on.
func (p *Plurx) SystemIO(ctx context.Context) ([]byte, error) {
	if p.URL == "" || p.APIKey == "" {
		return nil, fmt.Errorf("plurx: url and apiKey required")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p.URL, "/")+"/api/v1/system/io", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.APIKey)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach Cinema: %s", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized:
		return nil, fmt.Errorf("the Cinema key cannot read disk activity (%d); allow system:read for it in Cinema Settings → API keys", resp.StatusCode)
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("this Cinema does not report disk activity yet (404); it needs a release with GET /api/v1/system/io")
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("Cinema returned %d: %s", resp.StatusCode, summarize(raw))
	}
	return raw, nil
}
