package casebook

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/CharlesMod/DBee/doctor"
)

var _ doctor.Casebook = (*FileStore)(nil)

const defaultMaxCases = 200

// DefaultPath returns the default per-user casebook path.
func DefaultPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(".dbee", "cases.jsonl")
	}
	return filepath.Join(home, ".local", "share", "dbee", "cases.jsonl")
}

// FileStore persists bounded troubleshooting cases as newline-delimited JSON
// written atomically (CreateTemp + Chmod 0600 + Sync + Rename).
type FileStore struct {
	Path     string
	MaxCases int

	mu sync.Mutex
}

// NewFileStore constructs a FileStore at path (or DefaultPath if empty).
func NewFileStore(path string) *FileStore {
	if path == "" {
		path = DefaultPath()
	}
	return &FileStore{
		Path:     path,
		MaxCases: defaultMaxCases,
	}
}

func (s *FileStore) path() string {
	if s.Path != "" {
		return s.Path
	}
	return DefaultPath()
}

func (s *FileStore) maxCases() int {
	if s.MaxCases > 0 {
		return s.MaxCases
	}
	return defaultMaxCases
}

// Save upserts c by Case.ID, bounds total history, and writes atomically with mode 0600.
func (s *FileStore) Save(c doctor.Case) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	cases, err := s.loadLocked()
	if err != nil {
		return err
	}

	replaced := false
	for i := range cases {
		if cases[i].ID == c.ID {
			cases[i] = c
			replaced = true
			break
		}
	}
	if !replaced {
		cases = append(cases, c)
	}

	limit := s.maxCases()
	if len(cases) > limit {
		cases = cases[len(cases)-limit:]
	}

	return s.writeAtomicLocked(cases)
}

// Prior returns recent remedy attempts for (target, faultKey), newest first,
// so the doctor avoids repeating failed cures or masking recurring symptoms.
func (s *FileStore) Prior(target, faultKey string, limit int) ([]doctor.PriorAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if limit <= 0 {
		limit = 5
	}
	cases, err := s.loadLocked()
	if err != nil {
		return nil, err
	}

	var out []doctor.PriorAttempt
	for i := len(cases) - 1; i >= 0 && len(out) < limit; i-- {
		c := cases[i]
		if c.Signal.Target != target || c.Signal.FaultKey != faultKey {
			continue
		}
		if len(c.Receipts) == 0 {
			summary := c.FinalHealth.Summary
			if c.Diagnosis != nil {
				summary = c.Diagnosis.Summary
			}
			out = append(out, doctor.PriorAttempt{
				CaseID:       c.ID,
				Outcome:      c.Outcome,
				CauseRemoved: c.CauseRemoved,
				Summary:      summary,
				At:           c.EndedAt,
			})
			continue
		}
		for j := len(c.Receipts) - 1; j >= 0 && len(out) < limit; j-- {
			r := c.Receipts[j]
			if !r.Executed {
				continue
			}
			summary := r.Output
			if r.RolledBack {
				summary = "rolled back: " + r.UndoSummary
			} else if r.VerifiedAfter != nil {
				summary = r.VerifiedAfter.Summary
			}
			out = append(out, doctor.PriorAttempt{
				CaseID:       c.ID,
				ActID:        r.ActID,
				Args:         r.Args,
				Outcome:      c.Outcome,
				CauseRemoved: c.CauseRemoved,
				Summary:      summary,
				At:           r.At,
			})
		}
	}
	return out, nil
}

// Recent returns up to limit most recent cases, newest first.
func (s *FileStore) Recent(limit int) ([]doctor.Case, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if limit <= 0 {
		limit = 20
	}
	cases, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	if len(cases) == 0 {
		return nil, nil
	}
	n := len(cases)
	if limit > n {
		limit = n
	}
	out := make([]doctor.Case, 0, limit)
	for i := n - 1; i >= n-limit; i-- {
		out = append(out, cases[i])
	}
	return out, nil
}

func (s *FileStore) loadLocked() ([]doctor.Case, error) {
	data, err := os.ReadFile(s.path())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, nil
	}

	// Support a JSON array as well as newline-delimited JSON objects.
	if trimmed[0] == '[' {
		var arr []doctor.Case
		if err := json.Unmarshal(trimmed, &arr); err != nil {
			return nil, err
		}
		return arr, nil
	}

	var cases []doctor.Case
	scanner := bufio.NewScanner(bytes.NewReader(trimmed))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var c doctor.Case
		if err := json.Unmarshal(line, &c); err != nil {
			return nil, err
		}
		cases = append(cases, c)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return cases, nil
}

func (s *FileStore) writeAtomicLocked(cases []doctor.Case) error {
	target := s.path()
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	var buf bytes.Buffer
	for _, c := range cases {
		line, err := json.Marshal(c)
		if err != nil {
			return err
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}

	tmp, err := os.CreateTemp(dir, ".dbee-cases-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
