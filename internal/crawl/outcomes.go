package crawl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"domains.lst/sub-preprocessor/internal/sourceoutcome"
)

const (
	outcomesTimeout = 10 * time.Second
	outcomesMaxAge  = 3 * time.Hour
)

var errOutcomesStatus = errors.New("outcomes: non-2xx status")

func fetchOutcomes(ctx context.Context, client *http.Client, url string) (*sourceoutcome.Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, outcomesTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build outcomes request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch outcomes: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("%w: %s", errOutcomesStatus, resp.Status)
	}

	snapshot, err := sourceoutcome.Decode(resp.Body)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("read outcomes body: %w", ctxErr)
	}
	if err != nil {
		return nil, fmt.Errorf("decode outcomes body: %w", err)
	}
	return snapshot, nil
}
