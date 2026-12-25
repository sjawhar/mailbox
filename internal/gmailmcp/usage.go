package gmailmcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // Pacific dates must not depend on system tzdata.

	"github.com/sjawhar/mailbox/internal/paths"
)

// UsageRecorder adds the daily request cost of one Gmail MCP POST for an
// account.
type UsageRecorder interface {
	Add(account string, cost int, at time.Time) error
}

const (
	usageFileName     = "mcp-usage.json"
	usageLockFileName = "mcp-usage.lock"
	// usageRetentionDays bounds the file; mailbox promises at least 30 days.
	usageRetentionDays = 60
)

// pacific is Google's quota day boundary for the Gmail MCP request count.
var pacific = sync.OnceValue(func() *time.Location { return mustLoadLocation("America/Los_Angeles") })

func mustLoadLocation(name string) *time.Location {
	location, err := time.LoadLocation(name)
	if err != nil {
		panic(fmt.Sprintf("gmailmcp: load %s: %v", name, err))
	}
	return location
}

// PacificDate returns t's date in America/Los_Angeles as YYYY-MM-DD.
func PacificDate(t time.Time) string {
	return t.In(pacific()).Format(time.DateOnly)
}

// Usage is the Gmail MCP request-cost file, mcp-usage.json, holding
// {account: {YYYY-MM-DD: cost}} by Pacific date. Dir names its directory; an
// empty Dir resolves mailbox's state directory on each use.
type Usage struct {
	Dir string
}

type usageCounts map[string]map[string]int

func (u *Usage) dir() (string, error) {
	if u.Dir != "" {
		return u.Dir, nil
	}
	dir, err := paths.StateDir()
	if err != nil {
		return "", fmt.Errorf("resolve mailbox state directory: %w", err)
	}
	return dir, nil
}

// Add adds cost to account's count for at's Pacific date and drops dates
// older than the retention window. Processes serialize on an exclusive flock
// of a sibling lock file and replace the file by rename, so concurrent mailbox
// processes lose no increment and a reader never sees a partial file.
func (u *Usage) Add(account string, cost int, at time.Time) error {
	dir, err := u.dir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create state directory %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("set state directory mode %s: %w", dir, err)
	}
	lockPath := filepath.Join(dir, usageLockFileName)
	lock, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("open usage lock %s: %w", lockPath, err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock usage file %s: %w", lockPath, err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	path := filepath.Join(dir, usageFileName)
	counts, err := readUsage(path)
	if err != nil {
		return err
	}
	date := PacificDate(at)
	if counts[account] == nil {
		counts[account] = make(map[string]int)
	}
	counts[account][date] += cost
	cutoff := at.In(pacific()).AddDate(0, 0, -usageRetentionDays).Format(time.DateOnly)
	for name, dates := range counts {
		for day := range dates {
			if day < cutoff {
				delete(dates, day)
			}
		}
		if len(dates) == 0 {
			delete(counts, name)
		}
	}
	return writeUsage(dir, path, counts)
}

// Count returns account's request cost for a Pacific date (YYYY-MM-DD).
func (u *Usage) Count(account, date string) (int, error) {
	dir, err := u.dir()
	if err != nil {
		return 0, err
	}
	counts, err := readUsage(filepath.Join(dir, usageFileName))
	if err != nil {
		return 0, err
	}
	return counts[account][date], nil
}

func readUsage(path string) (usageCounts, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return usageCounts{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read usage file %s: %w", path, err)
	}
	counts := usageCounts{}
	if err := json.Unmarshal(data, &counts); err != nil {
		return nil, fmt.Errorf("decode usage file %s: %w", path, err)
	}
	return counts, nil
}

func writeUsage(dir, path string, counts usageCounts) error {
	data, err := json.Marshal(counts)
	if err != nil {
		return fmt.Errorf("encode usage file %s: %w", path, err)
	}
	temp, err := os.CreateTemp(dir, ".mcp-usage-*.json")
	if err != nil {
		return fmt.Errorf("create usage file in %s: %w", dir, err)
	}
	tempPath := temp.Name()
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		_ = os.Remove(tempPath)
		return fmt.Errorf("write usage file %s: %w", tempPath, err)
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("close usage file %s: %w", tempPath, err)
	}
	if err := os.Chmod(tempPath, 0o600); err != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("set usage file mode %s: %w", tempPath, err)
	}
	if err := os.Rename(tempPath, path); err != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("replace usage file %s: %w", path, err)
	}
	return nil
}
