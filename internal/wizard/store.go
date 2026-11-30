package wizard

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const maxSavedAnswersBytes = 64 << 10

type Store struct {
	Path string
}

type savedAnswersFile struct {
	Version   int       `json:"version"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
	Answers   Answers   `json:"answers"`
}

// DefaultStore keeps questionnaire data in the project-local private data
// directory so runtime files stay beside the PENTA workspace.
func DefaultStore() Store {
	return Store{Path: filepath.Join(projectRoot(), ".local", "share", "penta", "answers.json")}
}

func (s Store) Load() (Answers, error) {
	if strings.TrimSpace(s.Path) == "" {
		return nil, errors.New("answer store path is empty")
	}
	if err := rejectSymlinkComponents(s.Path); err != nil {
		return nil, err
	}
	info, err := os.Lstat(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return Answers{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect saved answers: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("saved answers must not be a symlink")
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("saved answers must be a regular file")
	}
	if info.Size() > maxSavedAnswersBytes {
		return nil, fmt.Errorf("saved answers exceed the %d byte limit", maxSavedAnswersBytes)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("saved answer file permissions must be private (0600 or stricter)")
	}
	file, err := os.Open(s.Path)
	if err != nil {
		return nil, fmt.Errorf("open saved answers: %w", err)
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect opened answers: %w", err)
	}
	if !os.SameFile(info, openedInfo) {
		return nil, errors.New("saved answers changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxSavedAnswersBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read saved answers: %w", err)
	}
	if len(data) > maxSavedAnswersBytes {
		return nil, fmt.Errorf("saved answers exceed the %d byte limit", maxSavedAnswersBytes)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var saved savedAnswersFile
	if err := decoder.Decode(&saved); err != nil {
		return nil, fmt.Errorf("decode saved answers: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, errors.New("saved answers must contain one JSON document")
		}
		return nil, fmt.Errorf("decode saved answers trailing data: %w", err)
	}
	if saved.Version != 1 {
		return nil, fmt.Errorf("unsupported saved answer version %d", saved.Version)
	}
	if saved.Answers == nil {
		return nil, errors.New("saved answers object is missing")
	}
	answers, err := normalizeAnswers(saved.Answers)
	if err != nil {
		return nil, fmt.Errorf("validate saved answers: %w", err)
	}
	return answers, nil
}

func (s Store) Save(answers Answers) error {
	if strings.TrimSpace(s.Path) == "" {
		return errors.New("answer store path is empty")
	}
	if answers == nil {
		answers = Answers{}
	}
	normalizedAnswers, err := normalizeAnswers(answers)
	if err != nil {
		return fmt.Errorf("validate saved answers: %w", err)
	}
	answers = normalizedAnswers
	data, err := json.Marshal(savedAnswersFile{Version: 1, UpdatedAt: time.Now().UTC(), Answers: answers})
	if err != nil {
		return fmt.Errorf("encode saved answers: %w", err)
	}
	if len(data) > maxSavedAnswersBytes {
		return fmt.Errorf("saved answers exceed the %d byte limit", maxSavedAnswersBytes)
	}
	directory := filepath.Dir(s.Path)
	if err := rejectSymlinkComponents(directory); err != nil {
		return err
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("create answer directory: %w", err)
	}
	if err := rejectSymlinkComponents(directory); err != nil {
		return err
	}
	if err := rejectSymlink(directory); err != nil {
		return err
	}
	if err := rejectExistingUnsafeFile(s.Path); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(directory, ".answers-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary answer file: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		temporary.Close()
		return fmt.Errorf("set answer file permissions: %w", err)
	}
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return fmt.Errorf("write saved answers: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return fmt.Errorf("sync saved answers: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close saved answers: %w", err)
	}
	if err := rejectExistingUnsafeFile(s.Path); err != nil {
		return err
	}
	if err := os.Rename(temporaryPath, s.Path); err != nil {
		return fmt.Errorf("install saved answers: %w", err)
	}
	return nil
}

func rejectSymlink(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect answer directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("answer directory must not be a symlink")
	}
	if !info.IsDir() {
		return errors.New("answer directory is not a directory")
	}
	return nil
}

func rejectExistingUnsafeFile(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect saved answer path: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("saved answers must not be a symlink")
	}
	if !info.Mode().IsRegular() {
		return errors.New("saved answer path must be a regular file")
	}
	return nil
}

func rejectSymlinkComponents(path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve answer path: %w", err)
	}
	volume := filepath.VolumeName(absolute)
	current := volume + string(os.PathSeparator)
	rest := strings.TrimPrefix(absolute, current)
	for _, component := range strings.Split(rest, string(os.PathSeparator)) {
		if component == "" {
			continue
		}
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect answer path component: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("answer path component %q must not be a symlink", current)
		}
	}
	return nil
}

func cloneAnswers(answers Answers) Answers {
	result := make(Answers, len(answers))
	for field, answer := range answers {
		result[field] = cloneAnswer(answer)
	}
	return result
}

func projectRoot() string {
	if root := os.Getenv("PENTA_ROOT"); root != "" {
		if absolute, err := filepath.Abs(root); err == nil {
			return absolute
		}
		return filepath.Clean(root)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "."
	}
	for directory := cwd; ; directory = filepath.Dir(directory) {
		if _, err := os.Stat(filepath.Join(directory, "go.mod")); err == nil {
			return directory
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			return cwd
		}
	}
}
