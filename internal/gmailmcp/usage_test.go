package gmailmcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func mustTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestUsageAddsCostPerAccountAndDate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	usage := &Usage{Dir: dir}
	at := mustTime(t, "2026-12-22T18:00:00Z")
	for _, add := range []usageAdd{{"work", 10}, {"work", 1}, {"home", 1}} {
		if err := usage.Add(add.account, add.cost, at); err != nil {
			t.Fatal(err)
		}
	}
	for account, want := range map[string]int{"work": 11, "home": 1, "absent": 0} {
		got, err := usage.Count(account, "2026-12-22")
		if err != nil || got != want {
			t.Fatalf("Count(%s) = %d, %v; want %d", account, got, err, want)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "mcp-usage.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]map[string]int
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	if want := map[string]map[string]int{"work": {"2026-12-22": 11}, "home": {"2026-12-22": 1}}; !reflect.DeepEqual(stored, want) {
		t.Fatalf("file = %v, want %v", stored, want)
	}
	assertMode(t, filepath.Join(dir, "mcp-usage.json"), 0o600)
	assertMode(t, dir, 0o700)
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %04o, want %04o", path, got, want)
	}
}

func TestUsageCountsByPacificDate(t *testing.T) {
	cases := []struct {
		at   string
		date string
	}{
		{"2026-12-23T07:59:00Z", "2026-12-22"},
		{"2026-12-23T08:00:00Z", "2026-12-23"},
		{"2026-07-01T06:59:00Z", "2026-06-30"}, // daylight time is UTC-7
		{"2026-07-01T07:00:00Z", "2026-07-01"},
	}
	usage := &Usage{Dir: t.TempDir()}
	for _, tc := range cases {
		at := mustTime(t, tc.at)
		if got := PacificDate(at); got != tc.date {
			t.Fatalf("PacificDate(%s) = %s, want %s", tc.at, got, tc.date)
		}
		before, err := usage.Count("work", tc.date)
		if err != nil {
			t.Fatal(err)
		}
		if err := usage.Add("work", 1, at); err != nil {
			t.Fatal(err)
		}
		if after, err := usage.Count("work", tc.date); err != nil || after != before+1 {
			t.Fatalf("%s counted on %s: %d -> %d, %v", tc.at, tc.date, before, after, err)
		}
	}
}

func TestUsagePrunesDatesOlderThanRetention(t *testing.T) {
	usage := &Usage{Dir: t.TempDir()}
	add := func(account, at string) {
		t.Helper()
		if err := usage.Add(account, 1, mustTime(t, at)); err != nil {
			t.Fatal(err)
		}
	}
	add("work", "2026-10-01T18:00:00Z")
	add("old", "2026-10-01T18:00:00Z")
	add("work", "2026-10-02T18:00:00Z")
	add("work", "2026-11-30T18:00:00Z") // 60 days after 2026-10-01: kept
	if got, _ := usage.Count("work", "2026-10-01"); got != 1 {
		t.Fatalf("2026-10-01 count = %d after 60 days, want it kept", got)
	}
	add("work", "2026-12-01T18:00:00Z") // 61 days after 2026-10-01: dropped
	data, err := os.ReadFile(filepath.Join(usage.Dir, "mcp-usage.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]map[string]int
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]int{"work": {"2026-10-02": 1, "2026-11-30": 1, "2026-12-01": 1}}
	if !reflect.DeepEqual(stored, want) {
		t.Fatalf("file = %v, want %v", stored, want)
	}
}

func TestUsageConcurrentAddsLoseNothing(t *testing.T) {
	dir := t.TempDir()
	at := mustTime(t, "2026-12-22T18:00:00Z")
	const workers, adds = 16, 25
	var wg sync.WaitGroup
	errs := make(chan error, workers*adds)
	for worker := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			usage := &Usage{Dir: dir} // each worker stands in for one process
			account := "work"
			if worker%2 == 1 {
				account = "home"
			}
			for range adds {
				errs <- usage.Add(account, 1, at)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	usage := &Usage{Dir: dir}
	for _, account := range []string{"work", "home"} {
		if got, err := usage.Count(account, "2026-12-22"); err != nil || got != workers/2*adds {
			t.Fatalf("Count(%s) = %d, %v; want %d", account, got, err, workers/2*adds)
		}
	}
}

func TestUsageDefaultsToStateDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	t.Setenv("MAILBOX_STATE_DIR", dir)
	if err := (&Usage{}).Add("work", 10, mustTime(t, "2026-12-22T18:00:00Z")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "mcp-usage.json")); err != nil {
		t.Fatalf("usage file not under MAILBOX_STATE_DIR: %v", err)
	}
}

func TestUsageCorruptFileIsAnError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "mcp-usage.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	usage := &Usage{Dir: dir}
	if err := usage.Add("work", 1, time.Now()); err == nil {
		t.Fatal("Add accepted a corrupt usage file")
	}
	if _, err := usage.Count("work", "2026-12-22"); err == nil {
		t.Fatal("Count accepted a corrupt usage file")
	}
}
