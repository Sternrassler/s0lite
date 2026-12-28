package stats

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Counter holds aggregated, content-free usage metrics for a single target.
type Counter struct {
	Count      int64  `json:"count"`
	Errors     int64  `json:"errors,omitempty"`
	DurationMs int64  `json:"duration_ms,omitempty"`
	LastUsedAt string `json:"last_used_at,omitempty"`
}

// Bucket maps "<kind>:<name>" (e.g. "tool:terminal", "plugin:s0lite/voice", "mcp:server/tool") to its Counter.
type Bucket map[string]Counter

// StoreData is persisted under <S0LITE_HOME>/stats/counters.json (0600).
// Completed months are rolled up into Monthly["YYYY-MM"]; completed years are rolled up into Yearly["YYYY"].
type StoreData struct {
	Version int               `json:"version"`
	Monthly map[string]Bucket `json:"monthly,omitempty"`
	Yearly  map[string]Bucket `json:"yearly,omitempty"`
}

// Store manages thread-safe access and atomic persistence for usage counters.
type Store struct {
	mu   sync.Mutex
	path string
	now  func() time.Time
	data StoreData
}

// NewStore creates a Store backed by path. Call Load() or let Record() load lazily.
func NewStore(path string) *Store {
	return &Store{
		path: path,
		now:  time.Now,
		data: StoreData{
			Version: 1,
			Monthly: make(map[string]Bucket),
			Yearly:  make(map[string]Bucket),
		},
	}
}

func (s *Store) loadLocked() error {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			s.data = StoreData{
				Version: 1,
				Monthly: make(map[string]Bucket),
				Yearly:  make(map[string]Bucket),
			}
			return nil
		}
		return err
	}
	var loaded StoreData
	if err := json.Unmarshal(raw, &loaded); err != nil {
		return fmt.Errorf("parse stats store %s: %w", s.path, err)
	}
	if loaded.Monthly == nil {
		loaded.Monthly = make(map[string]Bucket)
	}
	if loaded.Yearly == nil {
		loaded.Yearly = make(map[string]Bucket)
	}
	if loaded.Version == 0 {
		loaded.Version = 1
	}
	s.data = loaded
	return nil
}

func (s *Store) withFileLock(fn func() error) error {
	if s.path == "" {
		return fn()
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	lockPath := s.path + ".lock"
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = lf.Close() }()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	f, err := os.CreateTemp(dir, "counters-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, s.path)
}

func mergeBucket(dst, src Bucket) {
	for k, v := range src {
		cur := dst[k]
		cur.Count += v.Count
		cur.Errors += v.Errors
		cur.DurationMs += v.DurationMs
		if v.LastUsedAt > cur.LastUsedAt {
			cur.LastUsedAt = v.LastUsedAt
		}
		dst[k] = cur
	}
}

// rollupLocked folds any months from prior years into Yearly["YYYY"].
func (s *Store) rollupLocked(now time.Time) bool {
	currentYear := now.Format("2006")
	changed := false
	for mk, bucket := range s.data.Monthly {
		if len(mk) >= 4 && mk[:4] < currentYear {
			yr := mk[:4]
			if s.data.Yearly[yr] == nil {
				s.data.Yearly[yr] = make(Bucket)
			}
			mergeBucket(s.data.Yearly[yr], bucket)
			delete(s.data.Monthly, mk)
			changed = true
		}
	}
	return changed
}

// Record increments the counter for kind:name in the current month and rolls up prior years.
func (s *Store) Record(kind, name string, ok bool, dur time.Duration) error {
	kind = strings.TrimSpace(strings.ToLower(kind))
	name = strings.TrimSpace(name)
	if kind == "" || name == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.withFileLock(func() error {
		if err := s.loadLocked(); err != nil {
			return err
		}
		now := s.now().UTC()
		s.rollupLocked(now)

		mk := now.Format("2006-01")
		if s.data.Monthly[mk] == nil {
			s.data.Monthly[mk] = make(Bucket)
		}
		key := kind + ":" + name
		cur := s.data.Monthly[mk][key]
		cur.Count++
		if !ok {
			cur.Errors++
		}
		if dur > 0 {
			cur.DurationMs += dur.Milliseconds()
		}
		cur.LastUsedAt = now.Format(time.RFC3339)
		s.data.Monthly[mk][key] = cur
		return s.saveLocked()
	})
}

// Reset clears all stored monthly and yearly counters.
func (s *Store) Reset() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.withFileLock(func() error {
		s.data = StoreData{
			Version: 1,
			Monthly: make(map[string]Bucket),
			Yearly:  make(map[string]Bucket),
		}
		return s.saveLocked()
	})
}

// Row is a single flattened statistics entry for display or JSON output.
type Row struct {
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Count      int64  `json:"count"`
	Errors     int64  `json:"errors"`
	DurationMs int64  `json:"duration_ms"`
	LastUsedAt string `json:"last_used_at,omitempty"`
}

// Query returns aggregated rows for the requested period specification:
//   - ""            -> current month ("YYYY-MM")
//   - "YYYY-MM"     -> specific month
//   - "YYYY"        -> specific year (from Yearly or summed from Monthly)
//   - "START..END"  -> inclusive range of months ("YYYY-MM..YYYY-MM") or years ("YYYY..YYYY")
func (s *Store) Query(period, kindFilter string) (label string, rows []Row, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var qLabel string
	var qRows []Row
	lockErr := s.withFileLock(func() error {
		if err := s.loadLocked(); err != nil {
			return err
		}
		now := s.now().UTC()
		if s.rollupLocked(now) {
			_ = s.saveLocked()
		}

		kindFilter = strings.TrimSpace(strings.ToLower(kindFilter))
		period = strings.TrimSpace(period)
		if period == "" {
			period = now.Format("2006-01")
		}

		agg, resolvedLabel, err := s.aggregatePeriodLocked(period)
		if err != nil {
			return err
		}
		qLabel = resolvedLabel
		qRows = buildSortedRows(agg, kindFilter)
		return nil
	})
	if lockErr != nil {
		return "", nil, lockErr
	}
	return qLabel, qRows, nil
}

func (s *Store) aggregatePeriodLocked(period string) (Bucket, string, error) {
	agg := make(Bucket)
	switch {
	case strings.Contains(period, ".."):
		label, err := s.aggregateRangeLocked(agg, period)
		return agg, label, err
	case len(period) == 4:
		if b, ok := s.data.Yearly[period]; ok {
			mergeBucket(agg, b)
		}
		for mk, b := range s.data.Monthly {
			if strings.HasPrefix(mk, period+"-") {
				mergeBucket(agg, b)
			}
		}
		return agg, period, nil
	case len(period) == 7 && period[4] == '-':
		if b, ok := s.data.Monthly[period]; ok {
			mergeBucket(agg, b)
		} else if _, rolled := s.data.Yearly[period[:4]]; rolled {
			return nil, "", fmt.Errorf("month %s has already been rolled up into year %s; query %s instead", period, period[:4], period[:4])
		}
		return agg, period, nil
	default:
		return nil, "", fmt.Errorf("invalid period %q (expected YYYY-MM, YYYY, or START..END)", period)
	}
}

func (s *Store) aggregateRangeLocked(agg Bucket, period string) (string, error) {
	parts := strings.SplitN(period, "..", 2)
	start, end := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	isYearRange := len(start) == 4 && len(end) == 4
	isMonthRange := len(start) == 7 && start[4] == '-' && len(end) == 7 && end[4] == '-'
	if (!isYearRange && !isMonthRange) || start > end {
		return "", fmt.Errorf("invalid range %q (expected YYYY-MM..YYYY-MM or YYYY..YYYY)", period)
	}
	for mk, b := range s.data.Monthly {
		cmp := mk
		if isYearRange {
			cmp = mk[:4]
		}
		if cmp >= start && cmp <= end {
			mergeBucket(agg, b)
		}
	}
	if isYearRange {
		for yr, b := range s.data.Yearly {
			if yr >= start && yr <= end {
				mergeBucket(agg, b)
			}
		}
		return start + ".." + end, nil
	}
	for yr := range s.data.Yearly {
		if yr >= start[:4] && yr <= end[:4] {
			return "", fmt.Errorf("month range %s includes rolled-up year %s; query year range %s..%s instead", period, yr, start[:4], end[:4])
		}
	}
	return start + ".." + end, nil
}

func buildSortedRows(agg Bucket, kindFilter string) []Row {
	rows := make([]Row, 0, len(agg))
	for key, c := range agg {
		kind, name, _ := strings.Cut(key, ":")
		if kindFilter != "" && kind != kindFilter {
			continue
		}
		rows = append(rows, Row{
			Kind:       kind,
			Name:       name,
			Count:      c.Count,
			Errors:     c.Errors,
			DurationMs: c.DurationMs,
			LastUsedAt: c.LastUsedAt,
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Count != rows[j].Count {
			return rows[i].Count > rows[j].Count
		}
		if rows[i].Kind != rows[j].Kind {
			return rows[i].Kind < rows[j].Kind
		}
		return rows[i].Name < rows[j].Name
	})
	return rows
}
