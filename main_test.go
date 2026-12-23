package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"domains.lst/sub-preprocessor/internal/crawl"
)

func clearReserveEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{"CRAWL_RESERVE_INTERVAL", "CRAWL_TRIAL_MAX_CONCURRENT", "CRAWL_TRIAL_BUDGET", "CRAWL_TRIAL_LEASE", "CRAWL_PROBATION", "CRAWL_OUTCOMES"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCrawlReserveOptions(t *testing.T) {
	clearReserveEnv(t)
	opts, err := crawlOptions()
	if err != nil {
		t.Fatal(err)
	}
	if opts.ReserveInterval != 24*time.Hour || opts.TrialMaxConcurrent != 2 || opts.TrialBudget != 0 || opts.TrialLease != 3*time.Hour || opts.OutcomesURL != "http://sub-preprocessor:9090/source-outcomes" {
		t.Fatal("unexpected reserve defaults")
	}
	t.Setenv("CRAWL_RESERVE_INTERVAL", "48h")
	t.Setenv("CRAWL_TRIAL_MAX_CONCURRENT", "4")
	t.Setenv("CRAWL_TRIAL_BUDGET", "2")
	t.Setenv("CRAWL_TRIAL_LEASE", "90m")
	t.Setenv("CRAWL_PROBATION", "0")
	t.Setenv("CRAWL_OUTCOMES", "http://localhost/source-outcomes")
	opts, err = crawlOptions()
	if err != nil {
		t.Fatal(err)
	}
	if opts.ReserveInterval != 48*time.Hour || opts.TrialMaxConcurrent != 4 || opts.TrialBudget != 2 || opts.TrialLease != 90*time.Minute || opts.Probation != 0 || opts.OutcomesURL != "http://localhost/source-outcomes" {
		t.Fatal("explicit reserve options lost")
	}
}

func TestCrawlReserveOptionsRejectInvalid(t *testing.T) {
	for _, key := range []string{"CRAWL_RESERVE_INTERVAL", "CRAWL_TRIAL_LEASE", "CRAWL_TRIAL_MAX_CONCURRENT", "CRAWL_TRIAL_BUDGET"} {
		values := []string{"", "invalid", "-1"}
		if key == "CRAWL_RESERVE_INTERVAL" || key == "CRAWL_TRIAL_LEASE" {
			values = append(values, "-1h", "0", "0s")
		}
		for _, value := range values {
			t.Run(key+"="+value, func(t *testing.T) {
				clearReserveEnv(t)
				t.Setenv(key, value)
				if _, err := crawlOptions(); err == nil || !strings.Contains(err.Error(), key) {
					t.Fatalf("invalid option not rejected with key: %v", err)
				}
			})
		}
	}
	t.Run("admission-needs-cap", func(t *testing.T) {
		clearReserveEnv(t)
		t.Setenv("CRAWL_TRIAL_MAX_CONCURRENT", "0")
		t.Setenv("CRAWL_TRIAL_BUDGET", "1")
		if _, err := crawlOptions(); err == nil {
			t.Fatal("admission accepted with zero cap")
		}
	})
	t.Run("cleanup-without-admission", func(t *testing.T) {
		clearReserveEnv(t)
		t.Setenv("CRAWL_TRIAL_MAX_CONCURRENT", "0")
		t.Setenv("CRAWL_TRIAL_BUDGET", "0")
		t.Setenv("CRAWL_PROBATION", "0")
		if _, err := crawlOptions(); err != nil {
			t.Fatalf("cleanup-only configuration rejected: %v", err)
		}
	})
}

func TestCrawlReserveProgrammaticValidation(t *testing.T) {
	valid := crawl.Options{ReserveInterval: 24 * time.Hour, TrialMaxConcurrent: 2, TrialLease: 3 * time.Hour}
	for _, tc := range []struct {
		name   string
		change func(*crawl.Options)
	}{
		{"zero-interval", func(o *crawl.Options) { o.ReserveInterval = 0 }},
		{"negative-interval", func(o *crawl.Options) { o.ReserveInterval = -time.Hour }},
		{"zero-lease", func(o *crawl.Options) { o.TrialLease = 0 }},
		{"negative-lease", func(o *crawl.Options) { o.TrialLease = -time.Hour }},
		{"negative-cap", func(o *crawl.Options) { o.TrialMaxConcurrent = -1 }},
		{"negative-budget", func(o *crawl.Options) { o.TrialBudget = -1 }},
		{"admission-without-cap", func(o *crawl.Options) { o.TrialBudget = 1; o.TrialMaxConcurrent = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := valid
			tc.change(&opts)
			if err := opts.ValidateReserve(); err == nil {
				t.Fatal("invalid programmatic reserve options accepted")
			}
			if c, err := crawl.New(opts, zerolog.Nop()); err == nil || c != nil {
				t.Fatal("constructor accepted invalid reserve options")
			}
		})
	}
	valid.TrialMaxConcurrent = 0
	if _, err := crawl.New(valid, zerolog.Nop()); err != nil {
		t.Fatalf("cleanup-only constructor rejected: %v", err)
	}
}

func TestCrawlRecoverCommand(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CRAWL_PRIVATE", filepath.Join(dir, "private.yaml"))
	t.Setenv("CRAWL_STATE", filepath.Join(dir, "state.json"))
	t.Setenv("CRAWL_CURATED", " ")
	if err := os.WriteFile(filepath.Join(dir, "private.yaml"), []byte("subscriptions:\n  sources: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(manifest, []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{"missing-arg", nil, 2}, {"extra-arg", []string{manifest, "synthetic-secret"}, 2}, {"missing-file", []string{filepath.Join(dir, "synthetic-secret")}, 1}, {"valid", []string{manifest}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runCrawlRecover(context.Background(), tc.args, &stdout, &stderr)
			if code != tc.want {
				t.Fatalf("exit=%d want=%d", code, tc.want)
			}
			if strings.Contains(stdout.String()+stderr.String(), dir) || strings.Contains(stdout.String()+stderr.String(), "synthetic-secret") {
				t.Fatal("private detail emitted")
			}
			if code == 0 && stdout.String() != "imported=0 already-present=0 unresolved=0 conflicting=0\n" {
				t.Fatalf("unexpected report %q", stdout.String())
			}
		})
	}
	if err := os.WriteFile(manifest, []byte("[{\"synthetic-secret\":true}]"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if runCrawlRecover(context.Background(), []string{manifest}, &stdout, &stderr) != 1 || strings.Contains(stderr.String(), "synthetic-secret") {
		t.Fatal("invalid manifest accepted or leaked")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if runCrawlRecover(ctx, []string{manifest}, &stdout, &stderr) != 1 {
		t.Fatal("cancelled command succeeded")
	}
}
