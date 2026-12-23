package crawl

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"domains.lst/sub-preprocessor/internal/sourceoutcome"
)

const (
	outcomeUsefulRow  = `{"source_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","name":"gh-useful-2","feed":"github","managed":true,"useful_nodes":2,"complete":false,"state":"useful"}`
	outcomeZeroRow    = `{"source_id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","name":"zero","feed":"github","managed":true,"useful_nodes":0,"complete":true,"state":"zero"}`
	outcomeUnknownRow = `{"source_id":"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc","name":"unknown","feed":"","managed":false,"useful_nodes":0,"complete":false,"state":"unknown"}`
	outcomeJSON       = `{"schema_version":1,"generation":"cycle-1","config_generation":"config-1","started_at":"2026-12-23T10:00:00Z","completed_at":"2026-12-23T10:01:00Z","complete":true,"source_count":3,"sources":[` + outcomeUsefulRow + `,` + outcomeZeroRow + `,` + outcomeUnknownRow + `]}`
)

func outcomeFixture(t *testing.T, body string, status int) (*sourceoutcome.Snapshot, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return fetchOutcomes(t.Context(), srv.Client(), srv.URL)
}

func TestFetchSourceOutcomesStrict(t *testing.T) {
	t.Run("valid useful zero unknown", func(t *testing.T) {
		got, err := outcomeFixture(t, outcomeJSON, http.StatusOK)
		if err != nil {
			t.Fatal(err)
		}
		want := &sourceoutcome.Snapshot{
			SchemaVersion: 1, Generation: "cycle-1", ConfigGeneration: "config-1",
			StartedAt:   time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC),
			CompletedAt: time.Date(2026, 12, 23, 10, 1, 0, 0, time.UTC),
			Complete:    true, SourceCount: 3,
			Sources: []sourceoutcome.SourceOutcome{
				{SourceID: strings.Repeat("a", 64), Name: "gh-useful-2", Feed: "github", Managed: true, UsefulNodes: 2, Complete: false, State: sourceoutcome.Useful},
				{SourceID: strings.Repeat("b", 64), Name: "zero", Feed: "github", Managed: true, UsefulNodes: 0, Complete: true, State: sourceoutcome.Zero},
				{SourceID: strings.Repeat("c", 64), Name: "unknown", Feed: "", Managed: false, UsefulNodes: 0, Complete: false, State: sourceoutcome.Unknown},
			},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("snapshot = %+v, want %+v", got, want)
		}
	})

	for _, status := range []int{http.StatusServiceUnavailable, http.StatusNotFound, http.StatusBadRequest, http.StatusMultipleChoices} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			got, err := outcomeFixture(t, outcomeJSON, status)
			if got != nil || !errors.Is(err, errOutcomesStatus) {
				t.Fatalf("snapshot = %+v, error = %v; want nil and status error", got, err)
			}
		})
	}

	for name, body := range map[string]string{
		"old metrics":          "stable_last_success_timestamp_seconds 1798020060\nstable_source_valid_nodes{source=\"zero\"} 0\n",
		"empty":                "",
		"truncated":            outcomeJSON[:len(outcomeJSON)-1],
		"duplicate root key":   strings.Replace(outcomeJSON, `"schema_version":1`, `"schema_version":1,"schema_version":1`, 1),
		"duplicate row key":    strings.Replace(outcomeJSON, `"name":"zero"`, `"name":"zero","name":"zero"`, 1),
		"duplicate row":        strings.Replace(outcomeJSON, outcomeUnknownRow, outcomeZeroRow, 1),
		"missing complete":     strings.Replace(outcomeJSON, `"complete":true,`, "", 1),
		"missing row complete": strings.Replace(outcomeJSON, `"complete":false,`, "", 1),
		"null":                 `null`,
		"null complete":        strings.Replace(outcomeJSON, `"complete":true`, `"complete":null`, 1),
		"wrong version":        strings.Replace(outcomeJSON, `"schema_version":1`, `"schema_version":2`, 1),
		"wrong count":          strings.Replace(outcomeJSON, `"source_count":3`, `"source_count":2`, 1),
		"negative count":       strings.Replace(outcomeJSON, `"useful_nodes":2`, `"useful_nodes":-1`, 1),
		"fraction count":       strings.Replace(outcomeJSON, `"source_count":3`, `"source_count":3.5`, 1),
		"trailing JSON":        outcomeJSON + `{}`,
		"unfinished":           strings.Replace(outcomeJSON, `"complete":true`, `"complete":false`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			got, err := outcomeFixture(t, body, http.StatusOK)
			if got != nil || err == nil {
				t.Fatalf("snapshot = %+v, error = %v; want nil and rejection", got, err)
			}
		})
	}

	t.Run("oversized body", func(t *testing.T) {
		// Valid JSON followed only by whitespace still exceeds the shared bound.
		body := outcomeJSON + strings.Repeat(" ", sourceoutcome.MaxSnapshotBytes+1-len(outcomeJSON))
		got, err := outcomeFixture(t, body, http.StatusOK)
		if got != nil || err == nil {
			t.Fatalf("snapshot = %+v, error = %v; want nil and size error", got, err)
		}
	})
}

type outcomeTransportFunc func(*http.Request) (*http.Response, error)

func (f outcomeTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestFetchSourceOutcomesTransport(t *testing.T) {
	t.Run("interrupted body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "9999")
			_, _ = io.WriteString(w, outcomeJSON)
		}))
		defer srv.Close()
		got, err := fetchOutcomes(t.Context(), srv.Client(), srv.URL)
		if got != nil || err == nil {
			t.Fatalf("snapshot = %+v, error = %v; want nil and read error", got, err)
		}
	})
	t.Run("connection failure", func(t *testing.T) {
		refused := errors.New("connection refused")
		client := &http.Client{Transport: outcomeTransportFunc(func(*http.Request) (*http.Response, error) {
			return nil, refused
		})}
		got, err := fetchOutcomes(t.Context(), client, "http://outcomes.invalid/source-outcomes.json")
		if got != nil || !errors.Is(err, refused) {
			t.Fatalf("snapshot = %+v, error = %v; want nil and transport error", got, err)
		}
	})
	t.Run("invalid URL", func(t *testing.T) {
		got, err := fetchOutcomes(t.Context(), http.DefaultClient, "://invalid")
		if got != nil || err == nil {
			t.Fatalf("snapshot = %+v, error = %v; want nil and request error", got, err)
		}
	})
	t.Run("bounded request deadline", func(t *testing.T) {
		before := time.Now()
		client := &http.Client{Transport: outcomeTransportFunc(func(r *http.Request) (*http.Response, error) {
			deadline, ok := r.Context().Deadline()
			if !ok || deadline.Before(before) || deadline.After(time.Now().Add(outcomesTimeout)) {
				t.Errorf("request deadline = %v, present = %v; want bounded deadline", deadline, ok)
			}
			return nil, context.DeadlineExceeded
		})}
		got, err := fetchOutcomes(t.Context(), client, "http://outcomes.invalid/source-outcomes.json")
		if got != nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("snapshot = %+v, error = %v; want nil and deadline error", got, err)
		}
	})
}

func TestFetchSourceOutcomesCancellation(t *testing.T) {
	for _, stage := range []string{"before headers", "during body", "after JSON before EOF"} {
		t.Run(stage, func(t *testing.T) {
			entered := make(chan struct{})
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				serveBlockedOutcome(t, w, r, stage, entered, release)
			}))
			defer srv.Close()
			defer close(release)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			type result struct {
				snapshot *sourceoutcome.Snapshot
				err      error
			}
			done := make(chan result, 1)
			go func() {
				s, err := fetchOutcomes(ctx, srv.Client(), srv.URL)
				done <- result{s, err}
			}()
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("request did not reach blocked server")
			}
			cancel()
			select {
			case got := <-done:
				if got.snapshot != nil || !errors.Is(got.err, context.Canceled) {
					t.Fatalf("snapshot = %+v, error = %v; want nil and cancellation", got.snapshot, got.err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("cancellation did not promptly stop fetch")
			}
		})
	}
}

func serveBlockedOutcome(t *testing.T, w http.ResponseWriter, r *http.Request, stage string, entered, release chan struct{}) {
	t.Helper()
	if stage != "before headers" {
		body := outcomeJSON
		if stage == "during body" {
			body = body[:len(body)-1]
		}
		_, _ = io.WriteString(w, body)
		w.(http.Flusher).Flush()
	}
	close(entered)
	select {
	case <-r.Context().Done():
	case <-release:
	}
}
