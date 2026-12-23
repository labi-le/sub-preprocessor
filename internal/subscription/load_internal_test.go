package subscription

import (
	"context"
	"errors"
	"testing"

	"domains.lst/sub-preprocessor/internal/fetch"
)

// The package-global fetch seam cannot be swapped by parallel tests.
func TestLoadEvidencePreservesHWIDAndFetchError(t *testing.T) {
	original := fetchBytes
	t.Cleanup(func() { fetchBytes = original })
	fetchErr := errors.New("fetch failed")
	for _, tc := range []struct {
		name  string
		body  string
		err   error
		state DecodeState
	}{
		{"empty-200", "", nil, DecodeEmpty},
		{"partial-original", `{"outbounds":[` + evidenceOutbound + `,{"protocol":"unsupported"}]}`, nil, DecodeIncomplete},
		{"fetch-error", "", fetchErr, DecodeInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			fetchBytes = func(_ context.Context, rawURL fetch.SubscriptionURL, limit int64, fileType fetch.FileType, hwid string) ([]byte, error) {
				calls++
				if rawURL != "https://example.com/sub" || limit != MaxSubscriptionSize || fileType != fetch.FileTypeRaw || hwid != " exact HWID " {
					t.Fatal("request settings changed")
				}
				return []byte(tc.body), tc.err
			}
			for _, load := range []func(context.Context, fetch.SubscriptionURL, string) ([]byte, DecodeEvidence, error){LoadWithEvidence, LoadForParsing} {
				calls = 0
				out, ev, err := load(t.Context(), "https://example.com/sub", " exact HWID ")
				checkLoadedEvidence(t, out, ev, err, tc.err, tc.state, calls)
			}
		})
	}
}

func checkLoadedEvidence(t *testing.T, out []byte, evidence DecodeEvidence, err, wantErr error, state DecodeState, calls int) {
	t.Helper()
	if !errors.Is(err, wantErr) || evidence.State != state || calls != 1 {
		t.Fatalf("error=%v evidence=%+v calls=%d", err, evidence, calls)
	}
	if wantErr != nil && out != nil {
		t.Fatal("failed fetch returned a body")
	}
	if state == DecodeIncomplete && evidence.Unknown < 1 {
		t.Fatal("original conversion loss disappeared")
	}
}

func TestLoadForwardsTheHWIDToFetch(t *testing.T) {
	original := fetchBytes
	t.Cleanup(func() { fetchBytes = original })

	var got struct {
		url      fetch.SubscriptionURL
		limit    int64
		fileType fetch.FileType
		hwid     string
		calls    int
	}
	fetchBytes = func(
		_ context.Context, rawURL fetch.SubscriptionURL, limit int64, fileType fetch.FileType, h string,
	) ([]byte, error) {
		got.url, got.limit, got.fileType, got.hwid = rawURL, limit, fileType, h
		got.calls++
		return []byte("vless://u@192.0.2.1:443#n\n"), nil
	}

	for _, hwid := range []string{"abcdef0123456789", ""} {
		got.calls = 0

		body, err := Load(t.Context(), "https://example.com/sub", hwid)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got.calls != 1 {
			t.Fatalf("fetch calls = %d, want 1", got.calls)
		}
		if got.hwid != hwid {
			t.Errorf("hwid = %q, want %q", got.hwid, hwid)
		}
		if got.url != "https://example.com/sub" {
			t.Errorf("url = %q", got.url)
		}
		if got.limit != MaxSubscriptionSize || got.fileType != fetch.FileTypeRaw {
			t.Errorf("limit/fileType = %d/%q", got.limit, got.fileType)
		}
		if string(body) != "vless://u@192.0.2.1:443#n" {
			t.Errorf("Normalize must still run over a fetched body; got %q", body)
		}
	}
}
